package rabbitmq

import (
	"errors"
	"strings"
	"unicode"
)

// RabbitMQ MQTT maps "/" to "." in routing keys. Topics containing dots are
// ambiguous after the round trip, so both directions reject them.

func validateMqttLevels(levels []string, allowWildcards bool) error {
	for i, level := range levels {
		if level == "" {
			return errors.New("empty level")
		}
		for _, r := range level {
			if unicode.IsSpace(r) {
				return errors.New("whitespace in level")
			}
		}
		if strings.ContainsAny(level, ".*>") {
			return errors.New("dot or nats wildcard in mqtt level")
		}
		if strings.Contains(level, "#") {
			if !allowWildcards || level != "#" || i != len(levels)-1 {
				return errors.New("# must be the last complete level")
			}
		}
		if strings.Contains(level, "+") && (!allowWildcards || level != "+") {
			return errors.New("+ must occupy a complete level")
		}
	}
	return nil
}

func parseMqttTopic(topic string, allowWildcards bool) ([]string, error) {
	if topic == "" {
		return nil, errors.New("empty topic")
	}
	if strings.HasPrefix(topic, "/") {
		return nil, errors.New("leading slash")
	}
	if strings.HasSuffix(topic, "/") {
		return nil, errors.New("trailing slash")
	}
	levels := strings.Split(topic, "/")
	if err := validateMqttLevels(levels, allowWildcards); err != nil {
		return nil, err
	}
	return levels, nil
}

func MqttPublishTopicToRoutingKey(topic string) (string, error) {
	levels, err := parseMqttTopic(topic, false)
	if err != nil {
		return "", err
	}
	return strings.Join(levels, "."), nil
}

func MqttFilterToRoutingKey(filter string) (string, error) {
	levels, err := parseMqttTopic(filter, true)
	if err != nil {
		return "", err
	}
	for i, l := range levels {
		if l == "+" {
			levels[i] = "*"
		}
	}
	return strings.Join(levels, "."), nil
}

// RoutingKeyToMqttTopic turns an AMQP topic-exchange routing key back into an
// MQTT topic or filter. AMQP "*" becomes MQTT "+".
func RoutingKeyToMqttTopic(key string) (string, error) {
	if key == "" {
		return "", errors.New("empty routing key")
	}
	if strings.HasPrefix(key, ".") || strings.HasSuffix(key, ".") {
		return "", errors.New("leading or trailing dot")
	}
	levels := strings.Split(key, ".")
	for i, l := range levels {
		if l == "" {
			return "", errors.New("empty level")
		}
		if strings.ContainsAny(l, "/") {
			return "", errors.New("slash in routing key level")
		}
		for _, r := range l {
			if unicode.IsSpace(r) {
				return "", errors.New("whitespace in routing key")
			}
		}
		switch l {
		case "*":
			levels[i] = "+"
		case "#":
		default:
			if strings.ContainsAny(l, "*#") {
				return "", errors.New("wildcard inside level")
			}
		}
	}
	return strings.Join(levels, "/"), nil
}
