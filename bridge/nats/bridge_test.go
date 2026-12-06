package nats

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"ruff.io/tio/config"
	"ruff.io/tio/connector"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestBridgeEmbeddedForward(t *testing.T) {
	cfg := testBridgeConfig(t)
	b, err := New(cfg, nil)
	require.NoError(t, err)
	require.NoError(t, b.Start(context.Background()))
	defer b.Shutdown()

	require.NotNil(t, b.Server())
	require.NotEmpty(t, b.ClientURL())

	nc, err := nats.Connect(b.ClientURL(),
		nats.UserInfo(cfg.AppClient.User, cfg.AppClient.Password),
		nats.Timeout(2*time.Second))
	require.NoError(t, err)
	defer nc.Close()

	sub, err := nc.SubscribeSync("tio.>")
	require.NoError(t, err)
	require.NoError(t, nc.Flush())

	b.Forward("tio/dev1/data", []byte("up-data"), 1)
	b.ForwardPresence(connector.PresenceEvent{ThingId: "dev1", EventType: connector.EventConnected}, []byte("presence-payload"))

	got := make(map[string][]byte, 2)
	deadline := time.After(3 * time.Second)
	for len(got) < 2 {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for messages, got %v", got)
		default:
		}
		msg, err := sub.NextMsg(100 * time.Millisecond)
		if err != nil {
			continue
		}
		got[msg.Subject] = msg.Data
	}

	require.Equal(t, []byte("up-data"), got["tio.dev1.data"])
	require.Equal(t, []byte("presence-payload"), got["tio.dev1.presence"])
}

func TestBridgeShutdownConcurrentForward(t *testing.T) {
	cfg := testBridgeConfig(t)
	b, err := New(cfg, nil)
	require.NoError(t, err)
	require.NoError(t, b.Start(context.Background()))

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					b.Forward("tio/dev1/data", []byte("x"), 1)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					b.ForwardPresence(connector.PresenceEvent{ThingId: "dev1"}, []byte("p"))
				}
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, b.Shutdown())
	close(stop)
	wg.Wait()
}

func TestBridgeDisabled(t *testing.T) {
	b, err := New(Config{Enabled: false}, nil)
	require.NoError(t, err)
	require.False(t, b.Enabled())

	require.NoError(t, b.Start(context.Background()))
	require.Nil(t, b.Server())
	require.Empty(t, b.ClientURL())
	require.Nil(t, b.AppConn())
	require.Nil(t, b.JetStream())

	// Forward/ForwardPresence must be no-ops, not panics.
	b.Forward("tio/dev1/data", []byte("x"), 1)
	b.ForwardPresence(connector.PresenceEvent{ThingId: "dev1"}, []byte("y"))

	require.NoError(t, b.Shutdown())
}

func TestBridgeWarnsWhenJetStreamDisabled(t *testing.T) {
	cfg := testBridgeConfig(t)
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	b, err := New(cfg, nil)
	require.NoError(t, err)
	require.NoError(t, b.Start(context.Background()))
	defer b.Shutdown()

	require.Contains(t, buf.String(), "JetStream disabled")
}

func TestBridgeEmbeddedJetStreamForwardsQoS1(t *testing.T) {
	cfg := testBridgeConfig(t)
	cfg.JetStream = JetStreamOptions{Enabled: true, StoreDir: t.TempDir()}
	b, err := New(cfg, nil)
	require.NoError(t, err)
	require.NoError(t, b.Start(context.Background()))
	defer b.Shutdown()

	nc, err := nats.Connect(b.ClientURL(),
		nats.UserInfo(cfg.AppClient.User, cfg.AppClient.Password),
		nats.Timeout(2*time.Second))
	require.NoError(t, err)
	defer nc.Close()

	sub, err := nc.SubscribeSync("tio.>")
	require.NoError(t, err)
	require.NoError(t, nc.Flush())

	b.Forward("tio/dev1/up/ota_status", []byte("reliable"), 1)
	msg, err := sub.NextMsg(3 * time.Second)
	require.NoError(t, err)
	require.Equal(t, "tio.dev1.up.ota_status", msg.Subject)
	require.Equal(t, []byte("reliable"), msg.Data)
}

func TestBridgeEmbeddedJetStream(t *testing.T) {
	cfg := testBridgeConfig(t)
	cfg.JetStream = JetStreamOptions{
		Enabled:       true,
		StoreDir:      t.TempDir(),
		MaxAgeSeconds: 60,
		MaxMsgs:       100,
		MaxBytes:      1024,
		Replicas:      1,
	}

	b, err := New(cfg, nil)
	require.NoError(t, err)
	require.NoError(t, b.Start(context.Background()))
	defer b.Shutdown()

	require.NotNil(t, b.JetStream())

	info, err := b.JetStream().StreamInfo(streamName)
	require.NoError(t, err)
	require.Equal(t, []string{"$iothub.>", "tio.>"}, info.Config.Subjects)
	require.Equal(t, 60*time.Second, info.Config.MaxAge)
	require.Equal(t, int64(100), info.Config.MaxMsgs)
	require.Equal(t, int64(1024), info.Config.MaxBytes)
	require.Equal(t, 1, info.Config.Replicas)
}

func TestBridgeJetStreamDurableConsumerCatchUp(t *testing.T) {
	cfg := testBridgeConfig(t)
	cfg.Queue = QueueOptions{MaxMessages: 4096, MaxBytes: 16 << 20, MaxInflight: 256}
	cfg.JetStream = JetStreamOptions{Enabled: true, StoreDir: t.TempDir()}
	superUsers := []config.UserPassword{{Name: "$biz", Password: "public"}}
	b, err := New(cfg, superUsers)
	require.NoError(t, err)
	require.NoError(t, b.Start(context.Background()))
	defer b.Shutdown()

	nc, err := nats.Connect(b.ClientURL(),
		nats.UserInfo("$biz", "public"),
		nats.Timeout(2*time.Second))
	require.NoError(t, err)
	defer nc.Close()

	js, err := nc.JetStream()
	require.NoError(t, err)
	sub, err := js.PullSubscribe("tio.>", "catchup-durable",
		nats.BindStream(streamName),
		nats.AckExplicit(),
		nats.ManualAck())
	require.NoError(t, err)

	// Publish 2000 QoS 1 uplinks while the durable consumer is paused/idle.
	const backlogCount = 2000
	for i := range backlogCount {
		b.Forward("tio/dev-catchup/data", []byte("backlog"), 1)
		_ = i
	}
	require.Eventually(t, func() bool {
		st := b.BridgeStats()
		return st.Sent >= backlogCount && st.QueueMessages == 0 && st.Inflight == 0
	}, 10*time.Second, 20*time.Millisecond)
	require.Zero(t, b.BridgeStats().Dropped)

	// Resume pulling while simultaneously publishing 500 live messages.
	const liveCount = 500
	const totalCount = backlogCount + liveCount
	pubDone := make(chan struct{})
	go func() {
		defer close(pubDone)
		for range liveCount {
			b.Forward("tio/dev-catchup/data", []byte("live"), 1)
		}
	}()

	received := 0
	deadline := time.Now().Add(15 * time.Second)
	for received < totalCount && time.Now().Before(deadline) {
		msgs, err := sub.Fetch(256, nats.MaxWait(500*time.Millisecond))
		if err != nil && err != nats.ErrTimeout {
			require.NoError(t, err)
		}
		for _, m := range msgs {
			require.NoError(t, m.AckSync())
			received++
		}
	}
	<-pubDone

	require.Equal(t, totalCount, received)
	require.Eventually(t, func() bool {
		st := b.BridgeStats()
		return st.Sent == uint64(totalCount) && st.QueueMessages == 0 && st.Inflight == 0
	}, 5*time.Second, 20*time.Millisecond)
	require.Zero(t, b.BridgeStats().Dropped)
}

func TestBridgeWarnsWhenJetStreamRetentionUnlimited(t *testing.T) {
	t.Run("warns when all retention limits are zero", func(t *testing.T) {
		var buf bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })

		cfg := testBridgeConfig(t)
		cfg.JetStream = JetStreamOptions{Enabled: true, StoreDir: t.TempDir()}
		b, err := New(cfg, nil)
		require.NoError(t, err)
		require.NoError(t, b.Start(context.Background()))
		defer b.Shutdown()

		require.Contains(t, buf.String(), "no retention limit")
	})

	t.Run("does not warn when maxBytes is set", func(t *testing.T) {
		var buf bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })

		cfg := testBridgeConfig(t)
		cfg.JetStream = JetStreamOptions{Enabled: true, StoreDir: t.TempDir(), MaxBytes: 1024}
		b, err := New(cfg, nil)
		require.NoError(t, err)
		require.NoError(t, b.Start(context.Background()))
		defer b.Shutdown()

		require.NotContains(t, buf.String(), "no retention limit")
	})
}

func testBridgeConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		Enabled: true,
		Mode:    "embedded",
		Server: config.NatsServerConfig{
			ServerName:  "test-" + t.Name(),
			ClusterName: "test-cluster",
			Port:        -1,
			MonitorPort: 0,
		},
		AppClient:    config.NatsClientConfig{User: "app-user", Password: "app-pass"},
		SystemClient: config.NatsClientConfig{User: "sys-user", Password: "sys-pass"},
	}
}

func TestParseRoutes_InjectsClusterCredentials(t *testing.T) {
	urls, err := parseRoutes([]string{
		"nats://127.0.0.1:6222",
		"nats://explicit:override@127.0.0.1:6223",
	}, "$tio-route", "secret")
	require.NoError(t, err)
	require.Len(t, urls, 2)

	require.NotNil(t, urls[0].User)
	require.Equal(t, "$tio-route", urls[0].User.Username())
	pw0, ok := urls[0].User.Password()
	require.True(t, ok)
	require.Equal(t, "secret", pw0)

	require.NotNil(t, urls[1].User)
	require.Equal(t, "explicit", urls[1].User.Username())
	pw1, ok := urls[1].User.Password()
	require.True(t, ok)
	require.Equal(t, "override", pw1)
}

func TestStreamConfigMatchesAndEnsureStreamLimits(t *testing.T) {
	const streamName = "TIO_MQTT"
	base := nats.StreamConfig{
		Name:     streamName,
		Subjects: []string{"tio.>", "biz.>"},
		Replicas: 1,
		MaxMsgs:  -1,
		MaxBytes: -1,
		MaxAge:   0,
	}

	// Default unlimited config (0) matches server-normalized (-1).
	require.True(t, streamConfigMatches(base, nats.StreamConfig{
		Name:     streamName,
		Subjects: []string{"tio.>", "biz.>"},
		Replicas: 0,
		MaxMsgs:  0,
		MaxBytes: 0,
		MaxAge:   0,
	}))
	// Explicit -1 also matches -1.
	require.True(t, streamConfigMatches(base, base))
	// Setting an actual limit or changing it must NOT match (triggers UpdateStream).
	require.False(t, streamConfigMatches(base, nats.StreamConfig{
		Name:     streamName,
		Subjects: []string{"tio.>", "biz.>"},
		Replicas: 1,
		MaxMsgs:  500,
		MaxBytes: 0,
	}))
	require.False(t, streamConfigMatches(nats.StreamConfig{
		Name:     streamName,
		Subjects: []string{"tio.>", "biz.>"},
		Replicas: 1,
		MaxMsgs:  500,
		MaxBytes: -1,
	}, nats.StreamConfig{
		Name:     streamName,
		Subjects: []string{"tio.>", "biz.>"},
		Replicas: 1,
		MaxMsgs:  0,
		MaxBytes: 0,
	}))

	// End-to-end check against embedded JetStream.
	cfg := testBridgeConfig(t)
	cfg.JetStream = JetStreamOptions{
		Enabled:  true,
		StoreDir: t.TempDir(),
	}
	b, err := New(cfg, nil)
	require.NoError(t, err)
	require.NoError(t, b.Start(context.Background()))
	defer b.Shutdown()

	info1, err := b.js.StreamInfo(streamName)
	require.NoError(t, err)
	require.Equal(t, int64(-1), info1.Config.MaxMsgs)
	require.Equal(t, int64(-1), info1.Config.MaxBytes)

	// Re-running tryEnsureStream with identical default config must skip UpdateStream.
	wantDefault := &nats.StreamConfig{
		Name:     streamName,
		Subjects: info1.Config.Subjects,
		Storage:  nats.FileStorage,
		Replicas: 1,
	}
	require.True(t, streamConfigMatches(info1.Config, *wantDefault))
	require.NoError(t, b.tryEnsureStream(context.Background(), wantDefault))

	// Real limit change must update the stream config.
	wantLimited := &nats.StreamConfig{
		Name:     streamName,
		Subjects: info1.Config.Subjects,
		Storage:  nats.FileStorage,
		Replicas: 1,
		MaxMsgs:  500,
		MaxBytes: 1024 * 1024,
	}
	require.False(t, streamConfigMatches(info1.Config, *wantLimited))
	require.NoError(t, b.tryEnsureStream(context.Background(), wantLimited))

	info2, err := b.js.StreamInfo(streamName)
	require.NoError(t, err)
	require.Equal(t, int64(500), info2.Config.MaxMsgs)
	require.Equal(t, int64(1024*1024), info2.Config.MaxBytes)
}
