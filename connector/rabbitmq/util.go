package rabbitmq

import (
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

func dialAMQP(uri string) (*amqp.Connection, error) {
	conn, err := amqp.DialConfig(uri, amqp.Config{
		Heartbeat: 10 * time.Second,
		Locale:    "en_US",
		Properties: amqp.Table{
			"connection_name": "tio",
		},
	})
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// queueName builds the durable queue shared by all Tio instances for one
// subscription. It must be stable across restarts and hosts.
func queueName(queue, topic string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(topic))
	name := fmt.Sprintf("tio.%s.%08x", sanitizeName(queue), h.Sum32())
	if len(name) > 200 {
		name = name[:200]
	}
	return name
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "queue"
	}
	return b.String()
}
