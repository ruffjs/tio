// Command mqttload drives many MQTT devices against a broker and measures
// connect and subscribe behaviour under reconnect storms.
package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

type device struct {
	id       string
	client   mqtt.Client
	received atomic.Int64
	connMs   int64
	subOK    bool
	subMs    int64
}

func main() {
	n := flag.Int("n", 5000, "number of devices")
	broker := flag.String("broker", "tcp://127.0.0.1:1883", "MQTT broker")
	prefix := flag.String("prefix", "dev", "thing ID prefix")
	password := flag.String("password", "pw123", "device password")
	concurrency := flag.Int("concurrency", 0, "initial connect concurrency (0 = all at once)")
	rounds := flag.Int("rounds", 1, "reconnect rounds")
	hold := flag.Duration("hold", 5*time.Second, "wait between connect and reconnect")
	downlink := flag.Int("downlink", 0, "publish a delta to this many devices and verify delivery")
	pubUser := flag.String("pubUser", "tio", "broker user for the downlink publisher")
	pubPass := flag.String("pubPass", "tio", "broker password for the downlink publisher")
	flag.Parse()

	ids := make([]string, *n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s%04d", *prefix, i+1)
	}
	devices := make([]*device, *n)
	for i, id := range ids {
		d := &device{id: id}
		topics := map[string]byte{}
		for _, t := range topicsOf(id) {
			topics[t] = 1
		}
		d.client = mqtt.NewClient(mqtt.NewClientOptions().
			AddBroker(*broker).
			SetClientID(id).
			SetUsername(id).
			SetPassword(*password).
			SetCleanSession(true).
			SetAutoReconnect(false).
			SetConnectTimeout(30 * time.Second).
			SetKeepAlive(60 * time.Second).
			SetDefaultPublishHandler(func(_ mqtt.Client, m mqtt.Message) { d.received.Add(1) }))
		devices[i] = d
	}

	fmt.Printf("devices=%d broker=%s\n", *n, *broker)
	total := connectAll(devices, *concurrency)
	fmt.Printf("round 0 connect+subscribe: ok=%d failed=%d total=%s p50=%s p95=%s p99=%s max=%s\n",
		total.ok, total.failed, total.wall.Round(time.Millisecond),
		pct(total.durations, 50), pct(total.durations, 95), pct(total.durations, 99), pct(total.durations, 100))

	for r := 1; r <= *rounds; r++ {
		time.Sleep(*hold)
		disconnectAll(devices)
		res := connectAll(devices, 0)
		fmt.Printf("round %d reconnect: ok=%d failed=%d total=%s p50=%s p95=%s p99=%s max=%s\n",
			r, res.ok, res.failed, res.wall.Round(time.Millisecond),
			pct(res.durations, 50), pct(res.durations, 95), pct(res.durations, 99), pct(res.durations, 100))
	}

	if *downlink > 0 {
		checkDownlink(devices, *downlink, *broker, *pubUser, *pubPass)
	}

	time.Sleep(*hold)
	disconnectAll(devices)
	fmt.Println("done")
}

func topicsOf(id string) []string {
	p := "$iothub/things/" + id
	return []string{
		p + "/shadows/name/default/update/accepted",
		p + "/shadows/name/default/update/delta",
		p + "/shadows/name/default/update/documents",
		p + "/shadows/name/default/get/accepted",
		p + "/methods/reboot",
		p + "/methods/config",
	}
}

type result struct {
	ok, failed int
	wall       time.Duration
	durations  []time.Duration
}

func connectAll(devices []*device, concurrency int) result {
	type outcome struct {
		dur time.Duration
		ok  bool
	}
	ch := make(chan outcome, len(devices))
	var failures atomic.Int32
	sem := make(chan struct{}, concurrencyFor(concurrency, len(devices)))
	start := time.Now()
	var wg sync.WaitGroup
	for _, d := range devices {
		wg.Add(1)
		go func(d *device) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			t0 := time.Now()
			token := d.client.Connect()
			if !token.WaitTimeout(60*time.Second) || token.Error() != nil {
				if failures.Add(1) <= 5 {
					fmt.Printf("connect %s: %v\n", d.id, token.Error())
				}
				ch <- outcome{}
				return
			}
			d.connMs = time.Since(t0).Milliseconds()
			topics := map[string]byte{}
			for _, t := range topicsOf(d.id) {
				topics[t] = 1
			}
			st := time.Now()
			sub := d.client.SubscribeMultiple(topics, nil)
			if !sub.WaitTimeout(60*time.Second) || sub.Error() != nil {
				ch <- outcome{}
				return
			}
			d.subMs = time.Since(st).Milliseconds()
			d.subOK = true
			ch <- outcome{dur: time.Since(t0), ok: true}
		}(d)
	}
	wg.Wait()
	close(ch)
	res := result{wall: time.Since(start)}
	for o := range ch {
		if !o.ok {
			res.failed++
			continue
		}
		res.ok++
		res.durations = append(res.durations, o.dur)
	}
	sort.Slice(res.durations, func(i, j int) bool { return res.durations[i] < res.durations[j] })
	return res
}

func concurrencyFor(c, n int) int {
	if c <= 0 {
		return n
	}
	if c > n {
		return n
	}
	return c
}

func disconnectAll(devices []*device) {
	var wg sync.WaitGroup
	for _, d := range devices {
		wg.Add(1)
		go func(d *device) {
			defer wg.Done()
			d.client.Disconnect(0)
			for i := 0; i < 100 && d.client.IsConnected(); i++ {
				time.Sleep(10 * time.Millisecond)
			}
		}(d)
	}
	wg.Wait()
}

func checkDownlink(devices []*device, samples int, broker, user, pass string) {
	if samples > len(devices) {
		samples = len(devices)
	}
	pub := mqtt.NewClient(mqtt.NewClientOptions().
		AddBroker(broker).SetClientID("load-publisher").
		SetUsername(user).SetPassword(pass).SetCleanSession(true))
	if tk := pub.Connect(); !tk.WaitTimeout(10*time.Second) || tk.Error() != nil {
		fmt.Printf("downlink publisher connect failed: %v\n", tk.Error())
		return
	}
	defer pub.Disconnect(100)

	step := max(1, len(devices)/samples)
	var sent int
	for i := 0; i < len(devices) && sent < samples; i += step {
		d := devices[i]
		topic := "$iothub/things/" + d.id + "/shadows/name/default/update/delta"
		tk := pub.Publish(topic, 1, false, []byte(`{"state":{"desired":{"on":true}}}`))
		tk.WaitTimeout(5 * time.Second)
		sent++
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var got int
		for i := 0; i < len(devices); i += step {
			if devices[i].received.Load() > 0 {
				got++
			}
		}
		if got >= sent {
			fmt.Printf("downlink: %d/%d\n", got, sent)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	var got int
	for i := 0; i < len(devices); i += step {
		if devices[i].received.Load() > 0 {
			got++
		}
	}
	fmt.Printf("downlink: %d/%d (timeout)\n", got, sent)
}

func pct(ds []time.Duration, p int) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	i := (len(ds) - 1) * p / 100
	return ds[i].Round(time.Millisecond)
}

func init() {
	if os.Getenv("GOMAXPROCS") == "" {
		// Keep memory predictable with thousands of clients.
		_ = os.Setenv("GOMAXPROCS", "4")
	}
}
