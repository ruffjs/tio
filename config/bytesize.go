package config

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ByteSize is a byte count that accepts plain numbers or human-readable
// suffixes (k, m, g; 1024-based) in YAML.
type ByteSize int64

// ParseByteSize parses "3m", "69k", "3MiB", or a plain byte count.
func ParseByteSize(s string) (ByteSize, error) {
	text := strings.TrimSpace(s)
	if text == "" {
		return 0, errors.New("empty byte size")
	}
	if strings.HasPrefix(text, "-") {
		return 0, fmt.Errorf("byte size must not be negative: %q", s)
	}

	i := 0
	for i < len(text) && text[i] >= '0' && text[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid byte size %q", s)
	}

	n, err := strconv.ParseInt(text[:i], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid byte size %q: %w", s, err)
	}

	var multiplier int64 = 1
	switch strings.ToLower(strings.TrimSpace(text[i:])) {
	case "", "b":
	case "k", "kb", "kib":
		multiplier = 1 << 10
	case "m", "mb", "mib":
		multiplier = 1 << 20
	case "g", "gb", "gib":
		multiplier = 1 << 30
	default:
		return 0, fmt.Errorf("invalid byte size suffix in %q", s)
	}

	if n > math.MaxInt64/multiplier {
		return 0, fmt.Errorf("byte size overflow: %q", s)
	}
	return ByteSize(n * multiplier), nil
}

// UnmarshalText implements encoding.TextUnmarshaler for YAML/viper decoding.
func (b *ByteSize) UnmarshalText(text []byte) error {
	size, err := ParseByteSize(string(text))
	if err != nil {
		return err
	}
	*b = size
	return nil
}

// UnmarshalJSON accepts both a JSON number and a quoted size such as "3m".
func (b *ByteSize) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"' {
		text = text[1 : len(text)-1]
	}
	size, err := ParseByteSize(text)
	if err != nil {
		return err
	}
	*b = size
	return nil
}
