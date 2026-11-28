package codec

import "testing"

func FuzzJSONUnmarshal(f *testing.F) {
	f.Add([]byte(`{"state":{"reported":{"onoff":1}}}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`{"a":`))

	c, err := New("json")
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var v any
		_ = c.Unmarshal(data, &v)
	})
}

func FuzzCBORUnmarshal(f *testing.F) {
	f.Add([]byte{0xa1, 0x61, 0x61, 0x01})
	f.Add([]byte{0xf6})
	f.Add([]byte{})

	c, err := New("cbor")
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var v any
		_ = c.Unmarshal(data, &v)
	})
}
