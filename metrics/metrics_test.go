package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMetricsEndpointExposesInternalQueueAndRuleSinkMetrics(t *testing.T) {
	queues := []string{
		"presence_event", "presence_mqtt", "presence_db",
		"shadow_get", "shadow_update", "method_resp",
		"ntp", "simple_ntp", "simple_shadow",
	}
	for _, queue := range queues {
		InternalQueueDropped.WithLabelValues(queue).Inc()
	}
	RuleSinkMessages.WithLabelValues("test-sink", "published").Inc()
	RuleSinkMessages.WithLabelValues("test-sink", "retried").Inc()
	RuleSinkMessages.WithLabelValues("test-sink", "failed").Inc()
	RuleSinkMessages.WithLabelValues("test-sink", "dropped").Inc()
	RuleSinkQueueLength.WithLabelValues("test-sink").Set(3)

	rec := httptest.NewRecorder()
	metricsHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	body := rec.Body.String()
	for _, queue := range queues {
		require.Contains(t, body, `tio_internal_queue_dropped_total{queue="`+queue+`"}`)
	}
	require.Contains(t, body, "tio_rule_sink_messages_total")
	for _, result := range []string{"published", "retried", "failed", "dropped"} {
		require.Contains(t, body, `result="`+result+`"`)
	}
	require.Contains(t, body, `tio_rule_sink_queue_length{sink="test-sink"} 3`)
}
