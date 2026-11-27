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
}

func main() {
	n := flag.Int("n", 5000, "number of devices")
	broker := flag.String("broker", "tcp://127.0.0.1:1883", "MQTT broker")
	prefix := flag.String("prefix", "dev", "thing ID prefix")
	password := flag.String("password", "pw123", "device password")
	concurrency := flag.Int("concurrency", 0, "initial connect concurrency (0 = all at once)")
	rounds := flag.Int("rounds", 1, "reconnect rounds")
	hold := flag.Duration("hold", 5*time.Second, "wait before each disconnect")
	gap := flag.Duration("gap", 0, "wait after disconnect, before reconnecting")
	topics := flag.Int("topics", 6, "subscriptions per device (0 = connect only)")
	qos := flag.Int("qos", 1, "subscription QoS")
	clean := flag.Bool("clean", true, "CleanSession")
	short := flag.Bool("short", false, "use short three-level topic filters")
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
		d.client = mqtt.NewClient(mqtt.NewClientOptions().
			AddBroker(*broker).
			SetClientID(id).
			SetUsername(id).
			SetPassword(*password).
			SetCleanSession(*clean).
			SetAutoReconnect(false).
			SetConnectTimeout(30 * time.Second).
			SetKeepAlive(60 * time.Second).
			SetDefaultPublishHandler(func(_ mqtt.Client, m mqtt.Message) { d.received.Add(1) }))
		devices[i] = d
	}

	fmt.Printf("devices=%d topics=%d clean=%v broker=%s\n", *n, *topics, *clean, *broker)
	res := connectAll(devices, *concurrency, *topics, byte(*qos), *short)
	res.print("round 0")

	for r := 1; r <= *rounds; r++ {
		time.Sleep(*hold)
		disconnectAll(devices)
		if *gap > 0 {
			time.Sleep(*gap)
		}
		res := connectAll(devices, 0, *topics, byte(*qos), *short)
		res.print(fmt.Sprintf("round %d", r))
	}

	if *downlink > 0 {
		checkDownlink(devices, *downlink, *broker, *pubUser, *pubPass)
	}

	time.Sleep(*hold)
	disconnectAll(devices)
	fmt.Println("done")
}

func shortTopicsOf(id string, n int) []string {
	if n <= 0 {
		return nil
	}
	if n > 6 {
		n = 6
	}
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("t/%s/%d", id, i+1)
	}
	return out
}

func topicsOf(id string, n int) []string {
	p := "$iothub/things/" + id
	all := []string{
		p + "/shadows/name/default/update/accepted",
		p + "/shadows/name/default/update/delta",
		p + "/shadows/name/default/update/documents",
		p + "/shadows/name/default/get/accepted",
		p + "/methods/reboot",
		p + "/methods/config",
	}
	if n <= 0 {
		return nil
	}
	if n > len(all) {
		n = len(all)
	}
	return all[:n]
}

type result struct {
	ok, failed int
	wall       time.Duration
	connDurs   []time.Duration
	subDurs    []time.Duration
}

func (r result) print(label string) {
	fmt.Printf("%s connect+subscribe: ok=%d failed=%d total=%s\n", label, r.ok, r.failed, r.wall.Round(time.Millisecond))
	fmt.Printf("  CONNACK p50=%s p95=%s p99=%s max=%s\n", pct(r.connDurs, 50), pct(r.connDurs, 95), pct(r.connDurs, 99), pct(r.connDurs, 100))
	if len(r.subDurs) > 0 {
		fmt.Printf("  SUBACK  p50=%s p95=%s p99=%s max=%s\n", pct(r.subDurs, 50), pct(r.subDurs, 95), pct(r.subDurs, 99), pct(r.subDurs, 100))
	}
}

type outcome struct {
	conn, sub time.Duration
	ok        bool
	subbed    bool
}

func connectAll(devices []*device, concurrency, topics int, qos byte, short bool) result {
	ch := make(chan outcome, len(devices))
	sem := make(chan struct{}, concurrencyFor(concurrency, len(devices)))
	var failures atomic.Int32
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
			o := outcome{ok: true, conn: time.Since(t0)}
			if topics > 0 {
				filters := map[string]byte{}
				src := topicsOf(d.id, topics)
				if short {
					src = shortTopicsOf(d.id, topics)
				}
				for _, t := range src {
					filters[t] = qos
				}
				st := time.Now()
				sub := d.client.SubscribeMultiple(filters, nil)
				if !sub.WaitTimeout(60*time.Second) || sub.Error() != nil {
					ch <- outcome{}
					return
				}
				o.sub, o.subbed = time.Since(st), true
			}
			ch <- o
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
		res.connDurs = append(res.connDurs, o.conn)
		if o.subbed {
			res.subDurs = append(res.subDurs, o.sub)
		}
	}
	sortDurations(res.connDurs)
	sortDurations(res.subDurs)
	return res
}

func sortDurations(ds []time.Duration) {
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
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
