//go:build integration

package integration_tests

import (
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	natsbridge "ruff.io/tio/bridge/nats"
)

func startJetStreamServer(t *testing.T) string {
	t.Helper()
	opts := &server.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
		NoLog:     true,
		NoSigs:    true,
	}
	s, err := server.NewServer(opts)
	require.NoError(t, err)
	go s.Start()
	require.True(t, s.ReadyForConnections(5*time.Second), "nats server not ready")
	t.Cleanup(func() {
		s.Shutdown()
		s.WaitForShutdown()
	})
	return s.ClientURL()
}

type tcpProxy struct {
	listener net.Listener
	upstream string

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	paused bool
	closed bool
	wg     sync.WaitGroup
}

func newTCPProxy(t *testing.T, upstream string) *tcpProxy {
	t.Helper()
	upstream = strings.TrimPrefix(upstream, "nats://")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &tcpProxy{listener: ln, upstream: upstream, conns: make(map[net.Conn]struct{})}
	p.wg.Add(1)
	go p.acceptLoop()
	t.Cleanup(p.close)
	return p
}

func (p *tcpProxy) addr() string { return p.listener.Addr().String() }

func (p *tcpProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.paused || p.closed {
			p.mu.Unlock()
			client.Close()
			continue
		}
		upstream, err := net.Dial("tcp", p.upstream)
		if err != nil {
			p.mu.Unlock()
			client.Close()
			continue
		}
		p.conns[client] = struct{}{}
		p.conns[upstream] = struct{}{}
		p.mu.Unlock()

		p.wg.Add(2)
		go p.copy(client, upstream)
		go p.copy(upstream, client)
	}
}

func (p *tcpProxy) copy(dst, src net.Conn) {
	defer p.wg.Done()
	defer dst.Close()
	defer src.Close()
	_, _ = io.Copy(dst, src)
	p.mu.Lock()
	delete(p.conns, dst)
	delete(p.conns, src)
	p.mu.Unlock()
}

func (p *tcpProxy) pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paused = true
	for conn := range p.conns {
		conn.Close()
	}
	p.conns = make(map[net.Conn]struct{})
}

func (p *tcpProxy) resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paused = false
}

func (p *tcpProxy) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.listener.Close()
	for conn := range p.conns {
		conn.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func newReliableBridge(t *testing.T, proxyAddr string, maxMessages int) *natsbridge.Bridge {
	t.Helper()
	b, err := natsbridge.New(natsbridge.Config{
		Enabled: true,
		Mode:    "external",
		URL:     "nats://" + proxyAddr,
		JetStream: natsbridge.JetStreamOptions{
			Enabled:  true,
			StoreDir: t.TempDir(),
		},
		Queue: natsbridge.QueueOptions{MaxMessages: maxMessages, MaxBytes: 1 << 20},
	}, nil)
	require.NoError(t, err)
	require.NoError(t, b.Start(t.Context()))
	t.Cleanup(func() { _ = b.Shutdown() })
	return b
}

type messageLog struct {
	mu   sync.Mutex
	msgs map[string]int
}

func subscribeTio(t *testing.T, serverURL string) *messageLog {
	t.Helper()
	nc, err := nats.Connect(serverURL, nats.Timeout(2*time.Second))
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	log := &messageLog{msgs: make(map[string]int)}
	_, err = nc.Subscribe("tio.>", func(msg *nats.Msg) {
		log.mu.Lock()
		log.msgs[string(msg.Data)]++
		log.mu.Unlock()
	})
	require.NoError(t, err)
	require.NoError(t, nc.Flush())
	return log
}

func (l *messageLog) count(payload string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.msgs[payload]
}

func (l *messageLog) unique(prefix string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for payload := range l.msgs {
		if strings.HasPrefix(payload, prefix) {
			n++
		}
	}
	return n
}

func waitReconnecting(t *testing.T, b *natsbridge.Bridge) {
	t.Helper()
	require.Eventually(t, func() bool {
		return b.AppConn() != nil && b.AppConn().IsReconnecting()
	}, 3*time.Second, 10*time.Millisecond, "bridge did not notice the outage")
}

func forwardedDropped(t *testing.T, reason string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() != "bridge_dropped_total" {
			continue
		}
		for _, metric := range mf.GetMetric() {
			bridge, reasonLabel := "", ""
			for _, label := range metric.GetLabel() {
				switch label.GetName() {
				case "bridge":
					bridge = label.GetValue()
				case "reason":
					reasonLabel = label.GetValue()
				}
			}
			if bridge == "nats" && reasonLabel == reason {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func TestNatsBridgeReliableAcrossOutage(t *testing.T) {
	serverURL := startJetStreamServer(t)
	proxy := newTCPProxy(t, serverURL)
	b := newReliableBridge(t, proxy.addr(), 8)
	log := subscribeTio(t, serverURL)

	b.Forward("tio/dev1/up/ota_status", []byte("before"), 1)
	require.Eventually(t, func() bool { return log.count("before") > 0 }, 5*time.Second, 20*time.Millisecond)

	proxy.pause()
	waitReconnecting(t, b)
	for i := 0; i < 3; i++ {
		b.Forward("tio/dev1/up/ota_status", []byte(fmt.Sprintf("during-%d", i)), 1)
	}
	proxy.resume()

	require.Eventually(t, func() bool {
		return log.count("during-0") > 0 &&
			log.count("during-1") > 0 &&
			log.count("during-2") > 0
	}, 15*time.Second, 50*time.Millisecond)
}

func TestNatsBridgeQueueOverflow(t *testing.T) {
	serverURL := startJetStreamServer(t)
	proxy := newTCPProxy(t, serverURL)
	b := newReliableBridge(t, proxy.addr(), 3)
	log := subscribeTio(t, serverURL)

	proxy.pause()
	waitReconnecting(t, b)

	before := forwardedDropped(t, "queue_full")
	for i := 0; i < 10; i++ {
		b.Forward("tio/dev1/up/ota_status", []byte(fmt.Sprintf("m-%d", i)), 1)
	}
	proxy.resume()

	require.Eventually(t, func() bool {
		return forwardedDropped(t, "queue_full") > before
	}, 10*time.Second, 20*time.Millisecond, "queue_full was not counted")

	require.Eventually(t, func() bool { return log.unique("m-") >= 3 }, 10*time.Second, 50*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	require.LessOrEqual(t, log.unique("m-"), 4)
}

func TestNatsBridgeQoS0ReconnectBuffer(t *testing.T) {
	serverURL := startJetStreamServer(t)
	proxy := newTCPProxy(t, serverURL)
	b := newReliableBridge(t, proxy.addr(), 8)
	log := subscribeTio(t, serverURL)

	proxy.pause()
	waitReconnecting(t, b)
	b.Forward("tio/dev1/data", []byte("qos0-buffered"), 0)
	proxy.resume()

	require.Eventually(t, func() bool {
		return log.count("qos0-buffered") > 0
	}, 10*time.Second, 50*time.Millisecond)
}
