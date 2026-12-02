package nats

import (
	"context"
	"errors"
	"testing"
	"time"

	"ruff.io/tio/connector"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestForwardSubjects(t *testing.T) {
	tests := []struct {
		name    string
		topic   string
		want    string
		wantErr bool
	}{
		{name: "simple topic", topic: "tio/dev1/data", want: "tio.dev1.data"},
		{name: "legacy user topic", topic: "$iothub/user/things/dev1/x", want: "$iothub.user.things.dev1.x"},
		{name: "iothub things topic", topic: "$iothub/things/dev1/ota/status", want: "$iothub.things.dev1.ota.status"},
		{name: "empty", topic: "", wantErr: true},
		{name: "wildcard plus", topic: "tio/+/data", wantErr: true},
		{name: "wildcard hash", topic: "tio/dev1/#", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := subjectOf(tt.topic)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestPresenceSubject(t *testing.T) {
	require.Equal(t, "tio.dev1.presence", presenceSubject("dev1"))
}

func TestForwardCountsDrops(t *testing.T) {
	cfg := testBridgeConfig(t)
	b, err := New(cfg, nil)
	require.NoError(t, err)
	require.NoError(t, b.Start(context.Background()))

	before := bridgeDropped(t, "invalid_topic")
	b.Forward("tio/dev1/#", []byte("x"), 1)
	require.Equal(t, before+1, bridgeDropped(t, "invalid_topic"))

	require.NoError(t, b.Shutdown())
	before = bridgeDropped(t, "stopped")
	b.Forward("tio/dev1/data", []byte("x"), 1)
	require.Equal(t, before+1, bridgeDropped(t, "stopped"))
}

func TestForwardCountsPublishFailure(t *testing.T) {
	core := &fakePublisher{fn: func(context.Context, int, string, []byte) error {
		return errors.New("boom")
	}}
	q, _ := newTestQueue(8, 1<<20)
	b := &Bridge{core: core, queue: q}

	before := bridgeDropped(t, "publish")
	b.Forward("tio/dev1/data", []byte("x"), 0)
	require.Equal(t, before+1, bridgeDropped(t, "publish"))
}

func TestForwardQoS0BypassesQueue(t *testing.T) {
	core := &fakePublisher{}
	q, _ := newTestQueue(8, 1<<20)
	b := &Bridge{core: core, reliable: &fakePublisher{}, queue: q}

	b.Forward("tio/dev1/data", []byte("x"), 0)
	require.Equal(t, 1, core.callCount())
	require.Zero(t, q.len())
}

func TestForwardQoS1WithoutJetStreamUsesCore(t *testing.T) {
	core := &fakePublisher{}
	q, _ := newTestQueue(8, 1<<20)
	b := &Bridge{core: core, queue: q}

	b.Forward("tio/dev1/up/ota_status", []byte("x"), 1)
	require.Equal(t, 1, core.callCount())
	require.Zero(t, q.len())
}

func TestForwardQoS1Queues(t *testing.T) {
	core := &fakePublisher{}
	reliable := &fakePublisher{}
	q, _ := newTestQueue(8, 1<<20)
	b := &Bridge{core: core, reliable: reliable, queue: q}
	b.startWorker(reliable)
	defer b.Shutdown()

	sentBefore := bridgeMetricValue(t, "bridge_sent_total", bridgeName)
	b.Forward("tio/dev1/up/ota_status", []byte("x"), 1)
	require.Eventually(t, func() bool { return reliable.callCount() == 1 },
		time.Second, 5*time.Millisecond)
	require.Zero(t, q.len())
	require.Equal(t, sentBefore+1, bridgeMetricValue(t, "bridge_sent_total", bridgeName))
}

func TestForwardAfterShutdownCountsStopped(t *testing.T) {
	core := &fakePublisher{}
	q, _ := newTestQueue(8, 1<<20)
	b := &Bridge{core: core, queue: q}
	b.stopping.Store(true)

	before := bridgeDropped(t, "stopped")
	b.Forward("tio/dev1/data", []byte("x"), 0)
	require.Zero(t, core.callCount())
	require.Equal(t, before+1, bridgeDropped(t, "stopped"))
}

func TestForwardPresenceAfterShutdownCountsStopped(t *testing.T) {
	core := &fakePublisher{}
	q, _ := newTestQueue(8, 1<<20)
	b := &Bridge{core: core, queue: q}
	b.stopping.Store(true)

	before := bridgeDropped(t, "stopped")
	b.ForwardPresence(connector.PresenceEvent{ThingId: "dev1"}, []byte("p"))
	require.Zero(t, core.callCount())
	require.Equal(t, before+1, bridgeDropped(t, "stopped"))
}

func TestForwardQoS0AndPresenceNonBlockingWhenCoreStalls(t *testing.T) {
	started := make(chan struct{}, 2)
	stalled := &fakePublisher{fn: func(ctx context.Context, attempt int, subject string, payload []byte) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	cq := newMemQueue(8, 1<<20, func(string, string) {}, func(int) {})
	q, _ := newTestQueue(8, 1<<20)
	b := &Bridge{core: stalled, coreQueue: cq, queue: q, drainTimeout: 200 * time.Millisecond}
	b.startCoreWorker(stalled)

	start := time.Now()
	b.Forward("tio/dev1/data", []byte("x"), 0)
	b.ForwardPresence(connector.PresenceEvent{ThingId: "dev1", EventType: connector.EventConnected}, []byte("p"))
	require.Less(t, time.Since(start), 50*time.Millisecond)

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("core worker did not pick up queued message")
	}

	shutStart := time.Now()
	require.NoError(t, b.Shutdown())
	require.Less(t, time.Since(shutStart), 4*time.Second)
	select {
	case <-b.coreWorkerDone:
	default:
		t.Fatal("core worker still running after Shutdown")
	}
}

func TestBridgeFlusherTimeout(t *testing.T) {
	cfg := testBridgeConfig(t)
	b, err := New(cfg, nil)
	require.NoError(t, err)
	require.NoError(t, b.Start(context.Background()))
	defer b.Shutdown()
	require.Equal(t, 5*time.Second, b.AppConn().Opts.FlusherTimeout)
}

func TestBridgeShutdownStopsWorker(t *testing.T) {
	q, _ := newTestQueue(8, 1<<20)
	reliable := &fakePublisher{fn: func(ctx context.Context, attempt int, subject string, payload []byte) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	b := &Bridge{core: &fakePublisher{}, reliable: reliable, queue: q, drainTimeout: 200 * time.Millisecond}
	b.startWorker(reliable)
	require.True(t, q.push(qmsg("slow", "x")))

	start := time.Now()
	require.NoError(t, b.Shutdown())
	require.Less(t, time.Since(start), 4*time.Second)
	select {
	case <-b.workerDone:
	default:
		t.Fatal("worker still running after Shutdown")
	}
}

func TestBridgeDefaultDrainTimeout(t *testing.T) {
	b, err := New(Config{Enabled: true}, nil)
	require.NoError(t, err)
	require.Equal(t, 10*time.Second, b.shutdownDrainTimeout())
}

func bridgeDropped(t *testing.T, reason string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "bridge_dropped_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			bridge, reasonLabel := "", ""
			for _, label := range metric.GetLabel() {
				switch label.GetName() {
				case "bridge":
					bridge = label.GetValue()
				case "reason":
					reasonLabel = label.GetValue()
				}
			}
			if bridge == bridgeName && reasonLabel == reason {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}
