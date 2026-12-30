package codec

import (
	jsonv1 "encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCodec(t *testing.T) {
	t.Run("json", func(t *testing.T) {
		c, err := New("json")
		require.NoError(t, err)
		assert.NotNil(t, c)
	})

	t.Run("cbor", func(t *testing.T) {
		c, err := New("cbor")
		require.NoError(t, err)
		assert.NotNil(t, c)
	})

	t.Run("unknown", func(t *testing.T) {
		_, err := New("xml")
		require.Error(t, err)
	})

	t.Run("empty", func(t *testing.T) {
		_, err := New("")
		require.Error(t, err)
	})
}

func TestCodecRoundTrip(t *testing.T) {
	encodings := []string{"json", "cbor"}

	tests := []struct {
		name  string
		value any
	}{
		{"string", "hello"},
		{"int", 42},
		{"negative_int", -7},
		{"uint", uint64(99)},
		{"float", 3.14},
		{"bool_true", true},
		{"bool_false", false},
		{"null", nil},
		{"string_array", []any{"a", "b", "c"}},
		{"mixed_array", []any{1, "two", true, nil}},
		{"nested_map", map[string]any{
			"a": 1,
			"b": map[string]any{
				"c": "deep",
				"d": []any{1, 2, 3},
			},
		}},
		{"empty_map", map[string]any{}},
		{"empty_array", []any{}},
	}

	for _, enc := range encodings {
		t.Run(enc, func(t *testing.T) {
			c, err := New(enc)
			require.NoError(t, err)

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					data, err := c.Marshal(tt.value)
					require.NoError(t, err)

					var got any
					err = c.Unmarshal(data, &got)
					require.NoError(t, err)

					assert.Equal(t, normalize(tt.value), normalize(got))
				})
			}
		})
	}
}

func TestCBORMapDecodesToStringKeyMap(t *testing.T) {
	c, err := New("cbor")
	require.NoError(t, err)

	original := map[string]any{
		"level1": map[string]any{
			"level2": map[string]any{
				"key": "value",
			},
		},
	}

	data, err := c.Marshal(original)
	require.NoError(t, err)

	var got map[string]any
	err = c.Unmarshal(data, &got)
	require.NoError(t, err)

	l1, ok := got["level1"].(map[string]any)
	require.True(t, ok, "level1 should be map[string]any, got %T", got["level1"])

	l2, ok := l1["level2"].(map[string]any)
	require.True(t, ok, "level2 should be map[string]any, got %T", l1["level2"])

	assert.Equal(t, "value", l2["key"])
}

func TestCBORNestedMapViaAny(t *testing.T) {
	c, err := New("cbor")
	require.NoError(t, err)

	original := map[string]any{
		"outer": map[string]any{
			"inner": map[string]any{
				"deep": true,
			},
		},
	}

	data, err := c.Marshal(original)
	require.NoError(t, err)

	var got any
	err = c.Unmarshal(data, &got)
	require.NoError(t, err)

	m, ok := got.(map[string]any)
	require.True(t, ok)

	outer, ok := m["outer"].(map[string]any)
	require.True(t, ok, "outer should be map[string]any, got %T", m["outer"])

	inner, ok := outer["inner"].(map[string]any)
	require.True(t, ok, "inner should be map[string]any, got %T", outer["inner"])

	assert.Equal(t, true, inner["deep"])
}

func normalize(v any) any {
	switch val := v.(type) {
	case int:
		return float64(val)
	case int8:
		return float64(val)
	case int16:
		return float64(val)
	case int32:
		return float64(val)
	case int64:
		return float64(val)
	case uint:
		return float64(val)
	case uint8:
		return float64(val)
	case uint16:
		return float64(val)
	case uint32:
		return float64(val)
	case uint64:
		return float64(val)
	case float32:
		return float64(val)
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, v := range val {
			out[k] = normalize(v)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, v := range val {
			out[i] = normalize(v)
		}
		return out
	default:
		return v
	}
}

func TestJSONCompatibility(t *testing.T) {
	c, err := New("json")
	require.NoError(t, err)
	data, err := c.Marshal(map[string]any{"z": []string(nil), "a": map[string]any(nil)})
	require.NoError(t, err)
	assert.Equal(t, `{"a":null,"z":null}`, string(data))

	for _, input := range [][]byte{
		[]byte(`{"a":1,"a":2}`),
		{'"', 0xff, '"'},
	} {
		var value any
		require.Error(t, c.Unmarshal(input, &value))
	}
}

func TestCBORMarshalJSONNumber(t *testing.T) {
	c, err := New("cbor")
	require.NoError(t, err)

	t.Run("direct", func(t *testing.T) {
		raw, err := c.Marshal(jsonv1.Number("42"))
		require.NoError(t, err)
		var got any
		require.NoError(t, c.Unmarshal(raw, &got))
		assert.Equal(t, uint64(42), got)
	})

	t.Run("nested_map_and_slice_no_mutation", func(t *testing.T) {
		original := map[string]any{
			"int":    jsonv1.Number("42"),
			"neg":    jsonv1.Number("-7"),
			"ts":     jsonv1.Number("1798595519123"),
			"maxU64": jsonv1.Number("18446744073709551615"),
			"float":  jsonv1.Number("1.5"),
			"sci":    jsonv1.Number("1e3"),
			"str":    "1.5",
			"arr":    []any{jsonv1.Number("0.5"), jsonv1.Number("3"), "3"},
		}
		raw, err := c.Marshal(original)
		require.NoError(t, err)

		// Original caller value must not be mutated.
		assert.Equal(t, jsonv1.Number("1.5"), original["float"])

		var got map[string]any
		require.NoError(t, c.Unmarshal(raw, &got))
		assert.Equal(t, uint64(42), got["int"])
		assert.Equal(t, int64(-7), got["neg"])
		assert.Equal(t, uint64(1798595519123), got["ts"])
		assert.Equal(t, uint64(18446744073709551615), got["maxU64"])
		assert.Equal(t, float64(1.5), got["float"])
		assert.Equal(t, float64(1000), got["sci"])
		assert.Equal(t, "1.5", got["str"])
		assert.Equal(t, []any{float64(0.5), uint64(3), "3"}, got["arr"])
	})

	t.Run("struct_and_pointer", func(t *testing.T) {
		type req struct {
			ID     string `cbor:"id"`
			Method string `cbor:"method"`
			Data   any    `cbor:"data"`
		}
		in := req{
			ID:     "abc",
			Method: "ping",
			Data: map[string]any{
				"x": jsonv1.Number("1.5"),
				"n": jsonv1.Number("42"),
				"s": "1.5",
			},
		}

		for _, tc := range []struct {
			name string
			val  any
		}{
			{"value", in},
			{"pointer", &in},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw, err := c.Marshal(tc.val)
				require.NoError(t, err)

				var got map[string]any
				require.NoError(t, c.Unmarshal(raw, &got))
				data, ok := got["data"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, float64(1.5), data["x"])
				assert.Equal(t, uint64(42), data["n"])
				assert.Equal(t, "1.5", data["s"])
			})
		}

		origData := in.Data.(map[string]any)
		assert.Equal(t, jsonv1.Number("1.5"), origData["x"])
	})

	t.Run("named_map_type", func(t *testing.T) {
		type stateMap map[string]any
		type wrapper struct {
			Desired stateMap `cbor:"desired"`
		}
		in := wrapper{
			Desired: stateMap{
				"temp": jsonv1.Number("22.5"),
				"cnt":  jsonv1.Number("3"),
				"tag":  "22.5",
			},
		}
		raw, err := c.Marshal(in)
		require.NoError(t, err)

		// Original named map must not be mutated.
		assert.Equal(t, jsonv1.Number("22.5"), in.Desired["temp"])

		var got map[string]any
		require.NoError(t, c.Unmarshal(raw, &got))
		desired, ok := got["desired"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, float64(22.5), desired["temp"])
		assert.Equal(t, uint64(3), desired["cnt"])
		assert.Equal(t, "22.5", desired["tag"])
	})
}
