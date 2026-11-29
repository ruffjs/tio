package config

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseByteSize(t *testing.T) {
	tests := []struct {
		in   string
		want ByteSize
		err  bool
	}{
		{"3m", 3 << 20, false},
		{"3mb", 3 << 20, false},
		{"3MiB", 3 << 20, false},
		{"69k", 69 << 10, false},
		{"69KiB", 69 << 10, false},
		{"1g", 1 << 30, false},
		{"3b", 3, false},
		{"16777216", 16777216, false},
		{" 3 m ", 3 << 20, false},
		{"0", 0, false},
		{"3x", 0, true},
		{"-1m", 0, true},
		{"1.5m", 0, true},
		{"", 0, true},
		{"9999999999999999999g", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseByteSize(tt.in)
			if tt.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestByteSizeJSON(t *testing.T) {
	var b ByteSize
	require.NoError(t, json.Unmarshal([]byte(`3145728`), &b))
	require.EqualValues(t, 3<<20, b)
	require.NoError(t, json.Unmarshal([]byte(`"3m"`), &b))
	require.EqualValues(t, 3<<20, b)
	require.Error(t, json.Unmarshal([]byte(`"3x"`), &b))
}
