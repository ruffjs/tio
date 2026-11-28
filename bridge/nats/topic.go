package nats

import (
	"errors"
	"strings"
	"unicode"
)

// MqttPublishTopicToNatsSubject maps a concrete MQTT publish topic to a NATS
// subject. MQTT levels become NATS tokens; topics that cannot be represented
// are rejected instead of rewritten.
func MqttPublishTopicToNatsSubject(topic string) (string, error) {
	if topic == "" {
		return "", errors.New("empty topic")
	}
	if strings.HasPrefix(topic, "/") {
		return "", errors.New("leading slash")
	}
	if strings.HasSuffix(topic, "/") {
		return "", errors.New("trailing slash")
	}

	levels := strings.Split(topic, "/")
	for _, level := range levels {
		if level == "" {
			return "", errors.New("empty level")
		}
		if strings.ContainsAny(level, "+#*>") {
			return "", errors.New("wildcard in mqtt level")
		}
		if strings.Contains(level, ".") {
			return "", errors.New("dot in level")
		}
		for _, r := range level {
			if unicode.IsSpace(r) {
				return "", errors.New("whitespace in level")
			}
		}
	}

	return strings.Join(levels, "."), nil
}
