// Command perf drives a simulated MQTT fleet against a running tio instance.
//
// It seeds devices through the REST API and measures connect, subscribe,
// downlink, shadow uplink and reconnect-storm behavior. See README.md.
package main

import (
	"bytes"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	natsgo "github.com/nats-io/nats.go"
)

var (
	scenario  = flag.String("scenario", "all", "seed|all")
	n         = flag.Int("n", 5000, "number of devices in this process")
	offset    = flag.Int("offset", 0, "first device index for this process")
	prefix    = flag.String("prefix", "lamp", "device id prefix")
	password  = flag.String("password", "perf-pass", "device password")
	addr      = flag.String("addr", "tcp://127.0.0.1:11883", "MQTT endpoint")
	api       = flag.String("api", "http://127.0.0.1:19000", "HTTP API base")
	monitor   = flag.String("monitor", "http://127.0.0.1:18222", "embedded NATS monitoring URL (/varz)")
	apiUser   = flag.String("api-user", "admin", "HTTP API user")
	apiPass   = flag.String("api-pass", "public", "HTTP API password")
	superUser = flag.String("super-user", "$biz", "superuser for downlink publish")
	superPass = flag.String("super-pass", "perf-biz", "superuser password")
	wave      = flag.Int("wave", 2000, "devices per connect wave")
	conc      = flag.Int("concurrency", 512, "parallel connect/subscribe")
	dlSample  = flag.Int("downlink-sample", 256, "devices sampled for downlink")
	ulSample  = flag.Int("uplink-sample", 2000, "devices sampled for shadow uplink")
	ulConc    = flag.Int("uplink-concurrency", 128, "parallel shadow uplinks")
	pid       = flag.Int("pid", 0, "tio process pid for resource samples")
	csvPath   = flag.String("csv", "", "resource sample CSV path")
	skipDL    = flag.Bool("skip-downlink", false, "skip downlink check")
	skipUL    = flag.Bool("skip-uplink", false, "skip shadow uplink check")
	skipStorm = flag.Bool("skip-storm", false, "skip reconnect storm")
	stormMode = flag.String("storm-mode", "kick", "kick (server closes) or client (client disconnects)")
	stormWait = flag.Duration("storm-wait", 0, "wait after disconnect before reconnect")
	natsURL   = flag.String("nats-url", "", "NATS URL for the egress consumer (empty disables)")
	natsUser  = flag.String("nats-user", "$biz", "NATS consumer user")
	natsPass  = flag.String("nats-pass", "perf-biz", "NATS consumer password")
	dataN     = flag.Int("data-sample", 0, "devices publishing forwardable data")
	dataMode  = flag.String("data-mode", "simple", "data topic mode: simple or legacy")
	dataQos   = flag.Int("data-qos", 1, "QoS for -data-sample publishes (0, 1, or 2)")
	subQos    = flag.Int("sub-qos", 1, "QoS for device subscriptions (0, 1, or 2)")
)

type device struct {
	id      string
	client  mqtt.Client
	recv    chan string
	connErr error
	subErr  error
	connDur time.Duration
	subDur  time.Duration

	seq            atomic.Int32
	pending        sync.Map // lamp request clientToken -> chan lampResp
	stopMu         sync.Mutex
	stopCh         chan struct{}
	reportPeriodic bool
}

func thingBase(id string) string { return "$iothub/things/" + id }

func filters(id string) map[string]byte {
	b := thingBase(id)
	q := byte(*subQos)
	return map[string]byte{
		b + "/methods/+/req":                        q,
		b + "/shadows/name/default/update/delta":    q,
		b + "/shadows/name/default/update/accepted": q,
		b + "/shadows/name/default/update/rejected": q,
		b + "/shadows/name/default/get/+":           q,
		b + "/ota/task":                             q,
	}
}

func newDevice(i int) *device {
	return &device{
		id:             fmt.Sprintf("%s-%05d", *prefix, i),
		recv:           make(chan string, 32),
		stopCh:         make(chan struct{}),
		reportPeriodic: reportDevice(i),
	}
}

func (d *device) connect() {
	o := mqtt.NewClientOptions().
		AddBroker(*addr).
		SetClientID(d.id).
		SetUsername(d.id).
		SetPassword(*password).
		SetCleanSession(true).
		SetProtocolVersion(4).
		SetAutoReconnect(false).
		SetConnectTimeout(35 * time.Second).
		SetWriteTimeout(15 * time.Second).
		SetKeepAlive(60 * time.Second).
		SetPingTimeout(15 * time.Second)
	o.SetDefaultPublishHandler(func(_ mqtt.Client, m mqtt.Message) {
		if *profile == "lamp" {
			d.lampHandle(m.Topic(), m.Payload())
			return
		}
		select {
		case d.recv <- m.Topic():
		default:
		}
	})

	start := time.Now()
	c := mqtt.NewClient(o)
	tok := c.Connect()
	if !tok.WaitTimeout(36 * time.Second) {
		d.connErr = fmt.Errorf("connect timeout")
		return
	}
	if err := tok.Error(); err != nil {
		d.connErr = err
		return
	}
	d.connDur = time.Since(start)
	d.client = c

	start = time.Now()
	stok := c.SubscribeMultiple(filters(d.id), nil).(*mqtt.SubscribeToken)
	if !stok.WaitTimeout(40 * time.Second) {
		d.subErr = fmt.Errorf("subscribe timeout")
		return
	}
	if err := stok.Error(); err != nil {
		d.subErr = err
		return
	}
	for topic := range filters(d.id) {
		if qos, ok := stok.Result()[topic]; !ok || qos != byte(*subQos) {
			d.subErr = fmt.Errorf("SUBACK %q granted=%d present=%t", topic, qos, ok)
			return
		}
	}
	d.subDur = time.Since(start)
	if *profile == "lamp" {
		d.lampOnConnect()
	}
}

func (d *device) drain() {
	for {
		select {
		case <-d.recv:
		default:
			return
		}
	}
}

func runWaves(devices []*device, waveSize, concurrency int, label string) time.Duration {
	total := time.Now()
	for offset := 0; offset < len(devices); offset += waveSize {
		end := min(offset+waveSize, len(devices))
		start := time.Now()
		sem := make(chan struct{}, concurrency)
		var wg sync.WaitGroup
		for _, d := range devices[offset:end] {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				d.connect()
			})
		}
		wg.Wait()
		ok, cf, sf := 0, 0, 0
		for _, d := range devices[offset:end] {
			if d.connErr != nil {
				cf++
				if cf <= 2 {
					fmt.Printf("  %s connect_error=%v\n", d.id, d.connErr)
				}
			}
			if d.subErr != nil {
				sf++
				if sf <= 2 {
					fmt.Printf("  %s subscribe_error=%v\n", d.id, d.subErr)
				}
			}
			if d.connErr == nil && d.subErr == nil {
				ok++
			}
		}
		fmt.Printf("%s wave=%d-%d attempted=%d ok=%d conn_fail=%d sub_fail=%d elapsed=%s\n",
			label, offset, end-1, end-offset, ok, cf, sf, time.Since(start).Round(time.Millisecond))
	}
	return time.Since(total)
}

type brokerStats struct {
	ClientsConnected int64 `json:"clients_connected"`
	ClientsTotal     int64 `json:"clients_total"`
	ClientsMaximum   int64 `json:"clients_maximum"`
	Subscriptions    int64 `json:"subscriptions"`
	MessagesReceived int64 `json:"messages_received"`
	MessagesSent     int64 `json:"messages_sent"`
	MessagesDropped  int64 `json:"messages_dropped"`
	Inflight         int64 `json:"inflight"`
	InflightDropped  int64 `json:"inflight_dropped"`
	Retained         int64 `json:"retained"`
	Threads          int64 `json:"threads"`
	MemoryAlloc      int64 `json:"memory_alloc"`
}

func getStats() (brokerStats, error) {
	var v struct {
		Connections   int64  `json:"connections"`
		TotalConns    uint64 `json:"total_connections"`
		Subscriptions uint32 `json:"subscriptions"`
		InClientMsgs  int64  `json:"in_client_msgs"`
		OutClientMsgs int64  `json:"out_client_msgs"`
		SlowConsumers int64  `json:"slow_consumers"`
		Mem           int64  `json:"mem"`
	}
	req, _ := http.NewRequest(http.MethodGet, *monitor+"/varz", nil)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return brokerStats{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return brokerStats{}, fmt.Errorf("varz HTTP %d", resp.StatusCode)
	}
	if err := json.UnmarshalRead(resp.Body, &v); err != nil {
		return brokerStats{}, err
	}
	return brokerStats{
		ClientsConnected: v.Connections,
		ClientsTotal:     int64(v.TotalConns),
		Subscriptions:    int64(v.Subscriptions),
		MessagesReceived: v.InClientMsgs,
		MessagesSent:     v.OutClientMsgs,
		MessagesDropped:  v.SlowConsumers,
		MemoryAlloc:      v.Mem,
	}, nil
}

func reportStats(label string) {
	s, err := getStats()
	if err != nil {
		fmt.Printf("%s stats_error=%v\n", label, err)
		return
	}
	fmt.Printf("%s connected=%d total=%d subs=%d msgs_in=%d msgs_out=%d dropped=%d inflight=%d retained=%d goroutines=%d heap_mib=%d\n",
		label, s.ClientsConnected, s.ClientsTotal, s.Subscriptions, s.MessagesReceived, s.MessagesSent,
		s.MessagesDropped, s.Inflight, s.Retained, s.Threads, s.MemoryAlloc>>20)
}

type natsConsumer struct {
	nc       *natsgo.Conn
	mu       sync.Mutex
	presence int
	data     int
	other    int
	bytes    int64
	lat      []time.Duration
}

func startNatsConsumer() *natsConsumer {
	if *natsURL == "" {
		return nil
	}
	nc, err := natsgo.Connect(*natsURL,
		natsgo.UserInfo(*natsUser, *natsPass),
		natsgo.Name("perf-nats-consumer"),
		natsgo.Timeout(10*time.Second))
	if err != nil {
		fmt.Printf("nats consumer connect: %v\n", err)
		os.Exit(1)
	}
	c := &natsConsumer{nc: nc}
	for _, subject := range []string{"tio.>", "$iothub.>"} {
		if _, err := nc.Subscribe(subject, c.handle); err != nil {
			fmt.Printf("nats consumer subscribe %q: %v\n", subject, err)
			os.Exit(1)
		}
	}
	if err := nc.Flush(); err != nil {
		fmt.Printf("nats consumer flush: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("nats consumer connected url=%s subjects=tio.>,$iothub.>\n", *natsURL)
	return c
}

func (c *natsConsumer) handle(m *natsgo.Msg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bytes += int64(len(m.Data))
	switch {
	case strings.HasSuffix(m.Subject, ".presence"):
		c.presence++
	case strings.HasSuffix(m.Subject, ".data"), strings.HasSuffix(m.Subject, ".event"), strings.HasSuffix(m.Subject, ".property"):
		c.data++
		var p struct {
			T int64 `json:"t"`
		}
		if json.Unmarshal(m.Data, &p) == nil && p.T > 0 {
			c.lat = append(c.lat, time.Since(time.Unix(0, p.T)))
		}
	default:
		c.other++
	}
}

func (c *natsConsumer) report(label string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	data, presence, other, bytes := c.data, c.presence, c.other, c.bytes
	lat := append([]time.Duration(nil), c.lat...)
	c.mu.Unlock()
	p50, p95, p99, mx := percentiles(lat)
	fmt.Printf("%s nats_received data=%d presence=%d other=%d bytes=%d latency p50=%s p95=%s p99=%s max=%s\n",
		label, data, presence, other, bytes, p50, p95, p99, mx)
}

func (c *natsConsumer) close() {
	if c != nil && c.nc != nil {
		c.nc.Close()
	}
}

func percentiles(ds []time.Duration) (p50, p95, p99, max time.Duration) {
	if len(ds) == 0 {
		return
	}
	slices.Sort(ds)
	at := func(p float64) time.Duration {
		i := int(float64(len(ds)-1) * p)
		return ds[i]
	}
	return at(0.50), at(0.95), at(0.99), ds[len(ds)-1]
}

func seed() {
	type reqThing struct {
		ThingID  string `json:"thingId"`
		Password string `json:"password"`
		Enabled  bool   `json:"enabled"`
	}
	client := &http.Client{Timeout: 180 * time.Second}
	const chunk = 500
	start := time.Now()
	for from := 0; from < *n; from += chunk {
		to := min(from+chunk, *n)
		body := make([]reqThing, 0, to-from)
		for i := from; i < to; i++ {
			body = append(body, reqThing{ThingID: fmt.Sprintf("%s-%05d", *prefix, *offset+i), Password: *password, Enabled: true})
		}
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, *api+"/api/v1/things/batch", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth(*apiUser, *apiPass)
		resp, err := client.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "seed %d-%d: %v\n", from, to-1, err)
			os.Exit(1)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			fmt.Fprintf(os.Stderr, "seed %d-%d: HTTP %d %s\n", from, to-1, resp.StatusCode, raw)
			os.Exit(1)
		}
		var out struct {
			Data struct {
				InvalidList []any `json:"invalidList"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			fmt.Fprintf(os.Stderr, "seed decode: %v\n", err)
			os.Exit(1)
		}
		if len(out.Data.InvalidList) > 0 {
			fmt.Fprintf(os.Stderr, "seed %d-%d: %d invalid, first=%v\n", from, to-1, len(out.Data.InvalidList), out.Data.InvalidList[0])
			os.Exit(1)
		}
		fmt.Printf("seeded %d-%d elapsed=%s\n", from, to-1, time.Since(start).Round(time.Millisecond))
	}
	fmt.Printf("seed done n=%d elapsed=%s\n", *n, time.Since(start).Round(time.Millisecond))
}

func connectSuper() mqtt.Client {
	o := mqtt.NewClientOptions().AddBroker(*addr).SetClientID("perf-publisher").
		SetUsername(*superUser).SetPassword(*superPass).SetCleanSession(true).
		SetProtocolVersion(4).SetAutoReconnect(false).SetConnectTimeout(15 * time.Second)
	c := mqtt.NewClient(o)
	tok := c.Connect()
	if !tok.WaitTimeout(16 * time.Second) {
		fmt.Println("super connect failed: timeout")
		os.Exit(1)
	}
	if err := tok.Error(); err != nil {
		fmt.Printf("super connect failed: %v\n", err)
		os.Exit(1)
	}
	return c
}

func downlink(devices []*device) {
	step := max(1, len(devices)/max(1, *dlSample))
	pub := connectSuper()
	defer pub.Disconnect(100)

	var wg sync.WaitGroup
	sem := make(chan struct{}, 64)
	var ok, fail int
	var mu sync.Mutex
	var lat []time.Duration
	start := time.Now()
	for i := 0; i < len(devices); i += step {
		d := devices[i]
		if d.client == nil || d.subErr != nil {
			continue
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			d.drain()
			topic := thingBase(d.id) + "/methods/switch/req"
			t0 := time.Now()
			tok := pub.Publish(topic, 1, false, []byte(`{"v":1}`))
			if !tok.WaitTimeout(15*time.Second) || tok.Error() != nil {
				mu.Lock()
				fail++
				mu.Unlock()
				return
			}
			select {
			case got := <-d.recv:
				if got != topic {
					mu.Lock()
					fail++
					mu.Unlock()
					return
				}
				mu.Lock()
				ok++
				lat = append(lat, time.Since(t0))
				mu.Unlock()
			case <-time.After(10 * time.Second):
				mu.Lock()
				fail++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	p50, p95, p99, mx := percentiles(lat)
	fmt.Printf("downlink sent=%d ok=%d fail=%d elapsed=%s p50=%s p95=%s p99=%s max=%s\n",
		ok+fail, ok, fail, time.Since(start).Round(time.Millisecond), p50, p95, p99, mx)
}

func uplink(devices []*device) {
	step := max(1, len(devices)/max(1, *ulSample))
	var wg sync.WaitGroup
	sem := make(chan struct{}, *ulConc)
	var ok, fail int
	var mu sync.Mutex
	var lat []time.Duration
	start := time.Now()
	for i := 0; i < len(devices); i += step {
		d := devices[i]
		if d.client == nil || d.subErr != nil {
			continue
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			d.drain()
			topic := thingBase(d.id) + "/shadows/name/default/update"
			t0 := time.Now()
			tok := d.client.Publish(topic, 1, false, []byte(`{"state":{"reported":{"v":1}}}`))
			if !tok.WaitTimeout(20*time.Second) || tok.Error() != nil {
				mu.Lock()
				fail++
				mu.Unlock()
				return
			}
			accepted := thingBase(d.id) + "/shadows/name/default/update/accepted"
			deadline := time.After(20 * time.Second)
			for {
				select {
				case got := <-d.recv:
					if got == accepted {
						mu.Lock()
						ok++
						lat = append(lat, time.Since(t0))
						mu.Unlock()
						return
					}
				case <-deadline:
					mu.Lock()
					fail++
					mu.Unlock()
					return
				}
			}
		})
	}
	wg.Wait()
	p50, p95, p99, mx := percentiles(lat)
	fmt.Printf("uplink sent=%d ok=%d fail=%d elapsed=%s p50=%s p95=%s p99=%s max=%s\n",
		ok+fail, ok, fail, time.Since(start).Round(time.Millisecond), p50, p95, p99, mx)
}

func publishData(devices []*device) int {
	if *dataN <= 0 {
		return 0
	}
	step := max(1, len(devices)/max(1, *dataN))
	var wg sync.WaitGroup
	sem := make(chan struct{}, *ulConc)
	var ok, fail int
	var mu sync.Mutex
	var lat []time.Duration
	start := time.Now()
	for i := 0; i < len(devices); i += step {
		d := devices[i]
		if d.client == nil || d.subErr != nil {
			continue
		}
		idx := i
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			topic := "tio/" + d.id + "/data"
			if *dataMode == "legacy" {
				topic = "$iothub/user/things/" + d.id + "/property"
			}
			payload := fmt.Sprintf(`{"i":%d,"t":%d}`, idx, time.Now().UnixNano())
			t0 := time.Now()
			tok := d.client.Publish(topic, byte(*dataQos), false, []byte(payload))
			if !tok.WaitTimeout(15*time.Second) || tok.Error() != nil {
				mu.Lock()
				fail++
				mu.Unlock()
				return
			}
			mu.Lock()
			ok++
			lat = append(lat, time.Since(t0))
			mu.Unlock()
		})
	}
	wg.Wait()
	p50, p95, p99, mx := percentiles(lat)
	fmt.Printf("data sent=%d ok=%d fail=%d elapsed=%s p50=%s p95=%s p99=%s max=%s\n",
		ok+fail, ok, fail, time.Since(start).Round(time.Millisecond), p50, p95, p99, mx)
	return ok
}

func disconnectAll(devices []*device) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, 512)
	for _, d := range devices {
		if d.client == nil {
			continue
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			d.stopLamp()
			d.client.Disconnect(50)
			d.client = nil
		})
	}
	wg.Wait()
}

func kickAll(devices []*device) (ok, fail int) {
	tr := &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: 256}
	client := &http.Client{Timeout: 30 * time.Second, Transport: tr}
	var wg sync.WaitGroup
	var mu sync.Mutex
	sem := make(chan struct{}, 128)
	for _, d := range devices {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			req, _ := http.NewRequest(http.MethodDelete, *api+"/api/v1/mqttBroker/clients/"+d.id, nil)
			req.SetBasicAuth(*apiUser, *apiPass)
			resp, err := client.Do(req)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				fail++
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				fail++
				return
			}
			ok++
		})
	}
	wg.Wait()
	return ok, fail
}

func storm(devices []*device, baseClients int64) {
	fmt.Printf("storm: disconnecting all mode=%s\n", *stormMode)
	for _, d := range devices {
		d.stopLamp()
	}
	start := time.Now()
	if *stormMode == "kick" {
		ok, fail := kickAll(devices)
		fmt.Printf("storm kick ok=%d fail=%d elapsed=%s\n", ok, fail, time.Since(start).Round(time.Millisecond))
	} else {
		disconnectAll(devices)
	}
	for range 60 {
		time.Sleep(500 * time.Millisecond)
		if s, err := getStats(); err == nil && s.ClientsConnected <= baseClients {
			break
		}
	}
	if *stormWait > 0 {
		time.Sleep(*stormWait)
	}
	fmt.Printf("storm disconnected elapsed=%s\n", time.Since(start).Round(time.Millisecond))
	reportStats("storm_after_disconnect")
	for _, d := range devices {
		d.client = nil
	}

	for _, d := range devices {
		d.connErr, d.subErr, d.connDur, d.subDur = nil, nil, 0, 0
		d.drain()
	}
	start = time.Now()
	runWaves(devices, *wave, *conc, "storm")
	ok, cf, sf := 0, 0, 0
	for _, d := range devices {
		if d.connErr != nil {
			cf++
		}
		if d.subErr != nil {
			sf++
		}
		if d.connErr == nil && d.subErr == nil {
			ok++
		}
	}
	fmt.Printf("storm reconnect total=%s ok=%d conn_fail=%d sub_fail=%d\n",
		time.Since(start).Round(time.Millisecond), ok, cf, sf)
	reportStats("storm_after_reconnect")
}

func psSample(pid int) (cpu string, rssKB int64, err error) {
	out, err := exec.Command("ps", "-o", "%cpu=,rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", 0, err
	}
	f := strings.Fields(string(out))
	if len(f) < 2 {
		return "", 0, fmt.Errorf("no ps output")
	}
	rss, _ := strconv.ParseInt(f[1], 10, 64)
	return f[0], rss, nil
}

func startSampler(stop <-chan struct{}) {
	if *pid == 0 && *csvPath == "" {
		return
	}
	var w io.Writer = io.Discard
	var f *os.File
	if *csvPath != "" {
		var err error
		f, err = os.Create(*csvPath)
		if err != nil {
			fmt.Printf("sample csv error: %v\n", err)
			return
		}
		w = f
		fmt.Fprintln(w, "time,cpu,rss_kb,connected,subscriptions,msgs_in,msgs_out,dropped,inflight,threads,heap_mib")
	}
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				if f != nil {
					f.Close()
				}
				return
			case <-t.C:
				cpu, rss, _ := psSample(*pid)
				s, _ := getStats()
				fmt.Fprintf(w, "%s,%s,%d,%d,%d,%d,%d,%d,%d,%d,%d\n",
					time.Now().Format("15:04:05"), cpu, rss, s.ClientsConnected, s.Subscriptions,
					s.MessagesReceived, s.MessagesSent, s.MessagesDropped, s.Inflight, s.Threads, s.MemoryAlloc>>20)
			}
		}
	}()
}

func main() {
	flag.Parse()
	if *dataQos < 0 || *dataQos > 2 {
		fmt.Fprintf(os.Stderr, "-data-qos must be 0, 1, or 2\n")
		os.Exit(2)
	}
	if *subQos < 0 || *subQos > 2 {
		fmt.Fprintf(os.Stderr, "-sub-qos must be 0, 1, or 2\n")
		os.Exit(2)
	}
	if *scenario == "seed" {
		seed()
		return
	}

	devices := make([]*device, *n)
	for i := range devices {
		devices[i] = newDevice(*offset + i)
	}

	stop := make(chan struct{})
	startSampler(stop)
	defer close(stop)

	cons := startNatsConsumer()
	defer cons.close()

	baseClients := int64(0)
	if s, err := getStats(); err == nil {
		baseClients = s.ClientsConnected
	}
	fmt.Printf("baseline_connected=%d\n", baseClients)

	fmt.Printf("connect target=%d wave=%d concurrency=%d\n", *n, *wave, *conc)
	elapsed := runWaves(devices, *wave, *conc, "connect")
	ok, cf, sf := 0, 0, 0
	var connLat, subLat []time.Duration
	for _, d := range devices {
		if d.connErr != nil {
			cf++
		}
		if d.subErr != nil {
			sf++
		}
		if d.connErr == nil && d.subErr == nil {
			ok++
			connLat = append(connLat, d.connDur)
			subLat = append(subLat, d.subDur)
		}
	}
	cp50, cp95, cp99, cmax := percentiles(connLat)
	sp50, sp95, sp99, smax := percentiles(subLat)
	fmt.Printf("connect done total=%s ok=%d conn_fail=%d sub_fail=%d\n", elapsed.Round(time.Millisecond), ok, cf, sf)
	fmt.Printf("connect latency p50=%s p95=%s p99=%s max=%s\n", cp50, cp95, cp99, cmax)
	fmt.Printf("subscribe latency p50=%s p95=%s p99=%s max=%s\n", sp50, sp95, sp99, smax)
	time.Sleep(2 * time.Second)
	reportStats("after_connect")
	if cons != nil {
		time.Sleep(time.Second)
		cons.report("after_connect")
	}

	if *profile == "lamp" {
		runLampPhases(devices)
	} else {
		if !*skipDL {
			downlink(devices)
			time.Sleep(time.Second)
			reportStats("after_downlink")
		}
		if !*skipUL {
			uplink(devices)
			time.Sleep(time.Second)
			reportStats("after_uplink")
		}
		if cons != nil && *dataN > 0 {
			sent := publishData(devices)
			time.Sleep(3 * time.Second)
			cons.report("after_data")
			fmt.Printf("data expected=%d\n", sent)
		}
	}
	if !*skipStorm {
		storm(devices, baseClients)
		if *profile == "lamp" {
			lamp.report("after_storm")
		}
		if cons != nil {
			time.Sleep(time.Second)
			cons.report("after_storm")
		}
	}
}
