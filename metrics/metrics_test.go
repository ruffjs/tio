package metrics

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func scrapeMetricValue(t *testing.T, body, name string) (float64, bool) {
	t.Helper()
	prefix := name + " "
	for line := range strings.SplitSeq(body, "\n") {
		if val, ok := strings.CutPrefix(line, prefix); ok {
			fields := strings.Fields(val)
			require.NotEmpty(t, fields)
			f, err := strconv.ParseFloat(fields[0], 64)
			require.NoError(t, err)
			return f, true
		}
	}
	return 0, false
}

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
	ShadowDeltaRetryPending.Set(2)
	for _, result := range []string{"sent", "converged", "offline", "deleted", "skipped", "exhausted", "error"} {
		ShadowDeltaRetryAttempts.WithLabelValues(result).Inc()
	}
	beforeRec := httptest.NewRecorder()
	metricsHandler.ServeHTTP(beforeRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, beforeRec.Code)
	beforeDropped, _ := scrapeMetricValue(t, beforeRec.Body.String(), "tio_shadow_delta_retry_dropped_total")
	ShadowDeltaRetryDropped.Inc()

	MQTTClusterNodes.Set(3)
	MQTTClusterConnections.Set(500)
	MQTTJetStreamConsumers.Set(12)
	MQTTJetStreamConsumerLimit.Set(80000)
	beforeConsumerErrs, _ := scrapeMetricValue(t, beforeRec.Body.String(), "tio_mqtt_consumer_create_errors_total")
	MQTTConsumerCreateErrors.Inc()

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
	require.Contains(t, body, `tio_shadow_delta_retry_pending 2`)
	for _, result := range []string{"sent", "converged", "offline", "deleted", "skipped", "exhausted", "error"} {
		require.Contains(t, body, `tio_shadow_delta_retry_attempts_total{result="`+result+`"}`)
	}
	afterDropped, ok := scrapeMetricValue(t, body, "tio_shadow_delta_retry_dropped_total")
	require.True(t, ok)
	require.Equal(t, beforeDropped+1, afterDropped)

	require.Contains(t, body, "tio_mqtt_cluster_nodes 3")
	require.Contains(t, body, "tio_mqtt_cluster_connections 500")
	require.Contains(t, body, "tio_mqtt_jetstream_consumers 12")
	require.Contains(t, body, "tio_mqtt_jetstream_consumer_limit 80000")
	afterConsumerErrs, ok := scrapeMetricValue(t, body, "tio_mqtt_consumer_create_errors_total")
	require.True(t, ok)
	require.Equal(t, beforeConsumerErrs+1, afterConsumerErrs)
}
