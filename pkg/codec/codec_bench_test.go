package codec

import (
	jsonv1 "encoding/json"
	"testing"
)

const benchmarkShadowPayload = `{"state":{"reported":{"app":{"appVersion":"V1002_4.1.0","name":"slc","sn":"860761074278439"},"chnNo_1":{"bri":100,"onoff":1,"srcType":"Manual","time":1775007823646},"chnNo_2":{"bri":100,"onoff":1,"srcType":"Manual","time":1775007823646},"config":{"ctlChn":-1,"ctlType":2,"location":"113.18716,22.221087","reportPeriodOfSec":300,"sunrise":"","sunriseSunset":"","sunset":""},"hardVer":"3.1","lightSense":[{"at":0,"bri":100,"chnNo":1,"onoff":1},{"at":0,"bri":100,"chnNo":2,"onoff":1}],"model":"RLCG6210","modelExtension":{"ctlType":2,"supAngle":false,"supElec":true,"supGps":false,"supGround":false,"supLc":false,"supLuxCtrl":true,"supPlan":true,"supTemp":true},"netBase":{"ICCID":"898604F0112380582621","IMEI":"860761074278439","IMSI":"460087040902621"},"softVer":"V1002_4.1.0","sunrise":"06:49:00","sunset":"17:43:00","vendor":"Xdata"}}}`

func BenchmarkJSONUnmarshalShadow(b *testing.B) {
	c, err := New("json")
	if err != nil {
		b.Fatal(err)
	}
	data := []byte(benchmarkShadowPayload)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var v map[string]any
		if err := c.Unmarshal(data, &v); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkJSONV1UnmarshalShadow(b *testing.B) {
	data := []byte(benchmarkShadowPayload)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var v map[string]any
		if err := jsonv1.Unmarshal(data, &v); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCBORUnmarshalShadow(b *testing.B) {
	c, err := New("cbor")
	if err != nil {
		b.Fatal(err)
	}
	jc, err := New("json")
	if err != nil {
		b.Fatal(err)
	}
	var payload map[string]any
	if err := jc.Unmarshal([]byte(benchmarkShadowPayload), &payload); err != nil {
		b.Fatal(err)
	}
	data, err := c.Marshal(payload)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var v map[string]any
		if err := c.Unmarshal(data, &v); err != nil {
			b.Fatal(err)
		}
	}
}
