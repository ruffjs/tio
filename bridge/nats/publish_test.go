package nats

import (
	"context"
	"testing"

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
	b.Forward("tio/dev1/#", []byte("x"))
	require.Equal(t, before+1, bridgeDropped(t, "invalid_topic"))

	require.NoError(t, b.Shutdown())
	before = bridgeDropped(t, "publish")
	b.Forward("tio/dev1/data", []byte("x"))
	require.Equal(t, before+1, bridgeDropped(t, "publish"))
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
