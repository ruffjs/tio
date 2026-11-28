package main

// lamp profile: reproduce the normal street-light interaction observed in
// prod/lamp-tio: connect, online /indicators, get shadow, update shadow,
// periodic devStatRpt, delta -> update, and direct method calls.

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

var (
	profile        = flag.String("profile", "basic", "basic or lamp")
	getTimeout     = flag.Duration("get-timeout", 5*time.Second, "lamp get/update accepted timeout")
	reportInterval = flag.Duration("report-interval", 300*time.Second, "lamp devStatRpt interval")
	reportRatio    = flag.Float64("report-ratio", 1.0, "fraction of devices running the periodic report timer")
	deltaRatio     = flag.Float64("delta-ratio", 0.20, "fraction of devices receiving a desired change")
	methodSample   = flag.Int("method-sample", 100, "devices invoked by REST method")
	methodConc     = flag.Int("method-concurrency", 32, "parallel REST method invokes")
	desiredConc    = flag.Int("desired-concurrency", 64, "parallel desired updates")
	desiredRate    = flag.Int("desired-rate", 0, "desired updates per second per process; 0 = unlimited")
	hold           = flag.Duration("hold", 6*time.Minute, "steady-state hold after connect")
)

type lampResp struct {
	topic   string
	payload []byte
	err     error
}

type lampStats struct {
	mu sync.Mutex

	onlineSent, onlineAck, onlineFail   int
	getSent, getOK, getTimeout          int
	getRejected, getSendFail            int
	updateSent, updateOK, updateTimeout int
	updateRejected, updateSendFail      int
	deltaRecv, deltaUpdateOK            int
	deltaUpdateFail                     int
	methodRecv, methodResp              int
	periodicSent, periodicAck           int
	periodicFail                        int

	getLat, updateLat, deltaLat, periodicLat []time.Duration
}

var lamp = &lampStats{}

func (s *lampStats) report(label string) {
	s.mu.Lock()
	onlineSent, onlineAck, onlineFail := s.onlineSent, s.onlineAck, s.onlineFail
	getSent, getOK, getTimeout := s.getSent, s.getOK, s.getTimeout
	getRejected, getSendFail := s.getRejected, s.getSendFail
	updateSent, updateOK, updateTimeout := s.updateSent, s.updateOK, s.updateTimeout
	updateRejected, updateSendFail := s.updateRejected, s.updateSendFail
	deltaRecv, deltaUpdateOK, deltaUpdateFail := s.deltaRecv, s.deltaUpdateOK, s.deltaUpdateFail
	methodRecv, methodResp := s.methodRecv, s.methodResp
	periodicSent, periodicAck, periodicFail := s.periodicSent, s.periodicAck, s.periodicFail
	getLat := append([]time.Duration(nil), s.getLat...)
	updateLat := append([]time.Duration(nil), s.updateLat...)
	deltaLat := append([]time.Duration(nil), s.deltaLat...)
	periodicLat := append([]time.Duration(nil), s.periodicLat...)
	s.mu.Unlock()

	gp50, gp95, gp99, gmax := percentiles(getLat)
	up50, up95, up99, umax := percentiles(updateLat)
	dp50, dp95, dp99, dmax := percentiles(deltaLat)
	pp50, pp95, pp99, pmax := percentiles(periodicLat)
	fmt.Printf("%s lamp online=%d/%d fail=%d get sent=%d ok=%d timeout=%d rejected=%d send_fail=%d p99=%s max=%s\n",
		label, onlineAck, onlineSent, onlineFail, getSent, getOK, getTimeout, getRejected, getSendFail, gp99, gmax)
	fmt.Printf("%s lamp update sent=%d ok=%d timeout=%d rejected=%d send_fail=%d p50=%s p95=%s p99=%s max=%s\n",
		label, updateSent, updateOK, updateTimeout, updateRejected, updateSendFail, up50, up95, up99, umax)
	fmt.Printf("%s lamp delta recv=%d update_ok=%d update_fail=%d p50=%s p95=%s p99=%s max=%s\n",
		label, deltaRecv, deltaUpdateOK, deltaUpdateFail, dp50, dp95, dp99, dmax)
	fmt.Printf("%s lamp method recv=%d resp=%d periodic sent=%d ack=%d fail=%d p99=%s max=%s\n",
		label, methodRecv, methodResp, periodicSent, periodicAck, periodicFail, pp99, pmax)
	_ = gp50
	_ = gp95
	_ = up95
	_ = dp50
	_ = dp95
	_ = pp50
	_ = pp95
}

func (d *device) resetLamp() {
	d.stopMu.Lock()
	d.stopCh = make(chan struct{})
	d.stopMu.Unlock()
}

func (d *device) stopLamp() {
	d.stopMu.Lock()
	defer d.stopMu.Unlock()
	if d.stopCh != nil {
		select {
		case <-d.stopCh:
		default:
			close(d.stopCh)
		}
		d.stopCh = nil
	}
}

func (d *device) currentStopCh() chan struct{} {
	d.stopMu.Lock()
	defer d.stopMu.Unlock()
	return d.stopCh
}

func (d *device) nextToken() string {
	return fmt.Sprintf("%s-%d", d.id, d.seq.Add(1))
}

func (d *device) registerLamp(token string) chan lampResp {
	ch := make(chan lampResp, 1)
	d.pending.Store(token, ch)
	return ch
}

func (d *device) resolveLamp(token string, r lampResp) {
	if token == "" {
		return
	}
	if v, ok := d.pending.Load(token); ok {
		select {
		case v.(chan lampResp) <- r:
		default:
		}
	}
}

func (d *device) waitLamp(token string, ch chan lampResp, timeout time.Duration) (lampResp, bool) {
	select {
	case r := <-ch:
		d.pending.Delete(token)
		return r, true
	case <-time.After(timeout):
		d.pending.Delete(token)
		return lampResp{}, false
	}
}

// lampOnConnect runs the sequence a real street-light does after CONNECT:
// online report, shadow get, shadow reported update, then the periodic timer.
func (d *device) lampOnConnect() {
	d.resetLamp()
	d.publishOnline()
	d.getShadow()
	if d.reportPeriodic {
		go d.reportLoop(d.currentStopCh())
	}
}

// reportDevice keeps the fleet-wide periodic report rate equal to the full
// fleet at 300s: ratio = interval / 300s.
func reportDevice(i int) bool {
	r := *reportRatio
	if r >= 1 {
		return true
	}
	if r <= 0 {
		return false
	}
	step := int(1/r + 0.5)
	if step < 1 {
		step = 1
	}
	return i%step == 0
}

func (d *device) publishOnline() {
	if d.client == nil {
		return
	}
	tok := d.client.Publish("$iothub/user/things/"+d.id+"/indicators", 1, false, d.onlinePayload())
	lamp.mu.Lock()
	lamp.onlineSent++
	lamp.mu.Unlock()
	if !tok.WaitTimeout(10*time.Second) || tok.Error() != nil {
		lamp.mu.Lock()
		lamp.onlineFail++
		lamp.mu.Unlock()
		return
	}
	lamp.mu.Lock()
	lamp.onlineAck++
	lamp.mu.Unlock()
}

func (d *device) getShadow() {
	if d.client == nil {
		return
	}
	token := d.nextToken()
	ch := d.registerLamp(token)
	payload := fmt.Sprintf(`{"clientToken":%q,"timestamp":%d}`, token, time.Now().UnixMilli())
	lamp.mu.Lock()
	lamp.getSent++
	lamp.mu.Unlock()
	t0 := time.Now()
	tok := d.client.Publish(thingBase(d.id)+"/shadows/name/default/get", 0, false, []byte(payload))
	if !tok.WaitTimeout(10*time.Second) || tok.Error() != nil {
		d.pending.Delete(token)
		lamp.mu.Lock()
		lamp.getSendFail++
		lamp.mu.Unlock()
		d.sendUpdate(false)
		return
	}
	r, ok := d.waitLamp(token, ch, *getTimeout)
	lamp.mu.Lock()
	switch {
	case !ok:
		lamp.getTimeout++
	case r.err != nil:
		lamp.getRejected++
	default:
		lamp.getOK++
		lamp.getLat = append(lamp.getLat, time.Since(t0))
	}
	lamp.mu.Unlock()
	// The real device sends its reported state even when get timed out.
	d.sendUpdate(false)
}

func (d *device) sendUpdate(partial bool) bool {
	if d.client == nil {
		return false
	}
	token := d.nextToken()
	ch := d.registerLamp(token)
	var payload []byte
	if partial {
		payload = d.deltaPayload(token)
	} else {
		payload = d.reportedPayload(token)
	}
	t0 := time.Now()
	lamp.mu.Lock()
	lamp.updateSent++
	lamp.mu.Unlock()
	tok := d.client.Publish(thingBase(d.id)+"/shadows/name/default/update", 0, false, payload)
	if !tok.WaitTimeout(10*time.Second) || tok.Error() != nil {
		d.pending.Delete(token)
		lamp.mu.Lock()
		lamp.updateSendFail++
		lamp.mu.Unlock()
		return false
	}
	r, ok := d.waitLamp(token, ch, *getTimeout)
	lamp.mu.Lock()
	defer lamp.mu.Unlock()
	switch {
	case !ok:
		lamp.updateTimeout++
		return false
	case r.err != nil:
		lamp.updateRejected++
		return false
	default:
		lamp.updateOK++
		lamp.updateLat = append(lamp.updateLat, time.Since(t0))
		return true
	}
}

func (d *device) onDelta(payload []byte) {
	lamp.mu.Lock()
	lamp.deltaRecv++
	lamp.mu.Unlock()
	t0 := time.Now()
	if d.sendUpdate(true) {
		lamp.mu.Lock()
		lamp.deltaUpdateOK++
		lamp.deltaLat = append(lamp.deltaLat, time.Since(t0))
		lamp.mu.Unlock()
	} else {
		lamp.mu.Lock()
		lamp.deltaUpdateFail++
		lamp.mu.Unlock()
	}
}

func (d *device) onMethod(topic string, payload []byte) {
	lamp.mu.Lock()
	lamp.methodRecv++
	lamp.mu.Unlock()
	prefix := thingBase(d.id) + "/methods/"
	name := strings.TrimSuffix(strings.TrimPrefix(topic, prefix), "/req")
	var req struct {
		ClientToken string `json:"clientToken"`
		Data        any    `json:"data"`
	}
	_ = json.Unmarshal(payload, &req)
	if d.client == nil {
		return
	}
	resp := fmt.Sprintf(`{"clientToken":%q,"code":200,"message":"OK","timestamp":%d,"data":{"sn":%q,"model":"RLCG6210"}}`,
		req.ClientToken, time.Now().UnixMilli(), d.id)
	tok := d.client.Publish(prefix+name+"/resp", 0, false, []byte(resp))
	if tok.WaitTimeout(5*time.Second) && tok.Error() == nil {
		lamp.mu.Lock()
		lamp.methodResp++
		lamp.mu.Unlock()
	}
}

func (d *device) reportLoop(stop chan struct{}) {
	if stop == nil {
		return
	}
	t := time.NewTicker(*reportInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			d.publishDevStat()
		}
	}
}

func (d *device) publishDevStat() {
	if d.client == nil {
		return
	}
	t0 := time.Now()
	tok := d.client.Publish("$iothub/user/things/"+d.id+"/indicators", 1, false, d.devStatPayload())
	lamp.mu.Lock()
	lamp.periodicSent++
	lamp.mu.Unlock()
	if !tok.WaitTimeout(10*time.Second) || tok.Error() != nil {
		lamp.mu.Lock()
		lamp.periodicFail++
		lamp.mu.Unlock()
		return
	}
	lamp.mu.Lock()
	lamp.periodicAck++
	lamp.periodicLat = append(lamp.periodicLat, time.Since(t0))
	lamp.mu.Unlock()
}

func (d *device) lampHandle(topic string, payload []byte) {
	base := thingBase(d.id)
	switch {
	case strings.HasPrefix(topic, base+"/shadows/name/default/get/"):
		var p struct {
			ClientToken string `json:"clientToken"`
		}
		_ = json.Unmarshal(payload, &p)
		var err error
		if strings.HasSuffix(topic, "/rejected") {
			err = fmt.Errorf("rejected")
		}
		d.resolveLamp(p.ClientToken, lampResp{topic: topic, payload: payload, err: err})
	case strings.HasPrefix(topic, base+"/shadows/name/default/update/accepted"),
		strings.HasPrefix(topic, base+"/shadows/name/default/update/rejected"):
		var p struct {
			ClientToken string `json:"clientToken"`
		}
		_ = json.Unmarshal(payload, &p)
		var err error
		if strings.HasSuffix(topic, "/rejected") {
			err = fmt.Errorf("rejected")
		}
		d.resolveLamp(p.ClientToken, lampResp{topic: topic, payload: payload, err: err})
	case strings.HasSuffix(topic, "/update/delta"):
		go d.onDelta(payload)
	case strings.HasPrefix(topic, base+"/methods/") && strings.HasSuffix(topic, "/req"):
		go d.onMethod(topic, payload)
	}
}

func (d *device) onlinePayload() []byte {
	return []byte(fmt.Sprintf(`{"msgType":"Online","timestamp":%d,"cmdData":{"runLong":%d,"netStat":{"signal":25,"rsrp":-85},"lc":0,"ground":0,"temperature":25,"chnList":[{"chnNo":1,"onoff":1,"bri":100},{"chnNo":2,"onoff":1,"bri":100}]}}`,
		time.Now().UnixMilli(), d.seq.Load()*1000))
}

func (d *device) devStatPayload() []byte {
	return []byte(fmt.Sprintf(`{"msgType":"devStatRpt","timestamp":%d,"cmdData":{"chnList":[{"chnNo":1,"onoff":1,"bri":100},{"chnNo":2,"onoff":1,"bri":100}],"netStat":{"signal":25,"rsrp":-85},"lc":0,"ground":0,"temperature":25,"runLong":%d}}`,
		time.Now().UnixMilli(), d.seq.Load()*1000))
}

func (d *device) reportedPayload(token string) []byte {
	now := time.Now().UnixMilli()
	return []byte(fmt.Sprintf(`{"state":{"reported":{"app":{"appVersion":"V1002_4.1.0","name":"slc","sn":"%[1]s"},"chnNo_1":{"bri":100,"onoff":1,"srcType":"Manual","time":%[2]d},"chnNo_2":{"bri":100,"onoff":1,"srcType":"Manual","time":%[2]d},"config":{"ctlChn":-1,"ctlType":2,"location":"113.18716,22.221087","reportPeriodOfSec":300,"sunrise":"","sunriseSunset":"","sunset":""},"hardVer":"3.1","lightSense":[{"at":0,"bri":100,"chnNo":1,"onoff":1},{"at":0,"bri":100,"chnNo":2,"onoff":1}],"model":"RLCG6210","modelExtension":{"ctlType":2,"supAngle":false,"supElec":true,"supGps":false,"supGround":false,"supLc":false,"supLuxCtrl":true,"supPlan":true,"supTemp":true},"netBase":{"ICCID":"898604F0112380582621","IMEI":"%[1]s","IMSI":"460087040902621"},"softVer":"V1002_4.1.0","sunrise":"06:49:00","sunset":"17:43:00","vendor":"Xdata"}},"clientToken":%[3]q,"timestamp":%[2]d}`,
		d.id, now, token))
}

func (d *device) deltaPayload(token string) []byte {
	now := time.Now().UnixMilli()
	return []byte(fmt.Sprintf(`{"state":{"reported":{"config":{"ctlChn":1,"ctlType":2,"location":"113.18716,22.221087","reportPeriodOfSec":300,"sunrise":"","sunriseSunset":"","sunset":""},"chnNo_1":{"bri":50,"onoff":0,"srcType":"Manual","time":%[1]d},"chnNo_2":{"bri":50,"onoff":0,"srcType":"Manual","time":%[1]d}}},"clientToken":%[2]q,"timestamp":%[1]d}`,
		now, token))
}

func selectedOnline(devices []*device, count int) []*device {
	if count <= 0 {
		return nil
	}
	step := max(1, len(devices)/count)
	out := make([]*device, 0, count)
	for i := 0; i < len(devices) && len(out) < count; i += step {
		d := devices[i]
		if d.client != nil && d.subErr == nil {
			out = append(out, d)
		}
	}
	return out
}

func injectDesired(devices []*device, ratio float64) {
	count := int(float64(len(devices)) * ratio)
	selected := selectedOnline(devices, count)
	if len(selected) == 0 {
		return
	}
	tr := &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: 256}
	client := &http.Client{Timeout: 30 * time.Second, Transport: tr}
	var wg sync.WaitGroup
	sem := make(chan struct{}, *desiredConc)
	var ticker *time.Ticker
	if *desiredRate > 0 {
		ticker = time.NewTicker(time.Second / time.Duration(*desiredRate))
		defer ticker.Stop()
	}
	var ok, fail int
	var mu sync.Mutex
	var lat []time.Duration
	start := time.Now()
	for _, d := range selected {
		if ticker != nil {
			<-ticker.C
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			body := fmt.Sprintf(`{"clientToken":"desired-%s-%d","state":{"desired":{"config":{"ctlChn":1,"ctlType":2,"location":"113.18716,22.221087"},"chnNo_1":{"bri":50,"onoff":0,"srcType":"Manual"},"chnNo_2":{"bri":50,"onoff":0,"srcType":"Manual"}}}}`, d.id, time.Now().UnixNano())
			req, _ := http.NewRequest(http.MethodPut, *api+"/api/v1/things/"+d.id+"/shadows/default/state/desired", bytes.NewReader([]byte(body)))
			req.Header.Set("Content-Type", "application/json")
			req.SetBasicAuth(*apiUser, *apiPass)
			t0 := time.Now()
			resp, err := client.Do(req)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				fail++
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				fail++
				return
			}
			ok++
			lat = append(lat, time.Since(t0))
		})
	}
	wg.Wait()
	p50, p95, p99, mx := percentiles(lat)
	fmt.Printf("desired sent=%d ok=%d fail=%d elapsed=%s p50=%s p95=%s p99=%s max=%s\n",
		ok+fail, ok, fail, time.Since(start).Round(time.Millisecond), p50, p95, p99, mx)
}

func injectMethods(devices []*device, count int) {
	selected := selectedOnline(devices, count)
	if len(selected) == 0 {
		return
	}
	tr := &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: 256}
	client := &http.Client{Timeout: 30 * time.Second, Transport: tr}
	var wg sync.WaitGroup
	sem := make(chan struct{}, *methodConc)
	var ok, fail int
	var mu sync.Mutex
	var lat []time.Duration
	start := time.Now()
	for _, d := range selected {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			body := `{"respTimeout":5,"data":{"cmd":"getSysinfo"}}`
			req, _ := http.NewRequest(http.MethodPost, *api+"/api/v1/things/"+d.id+"/methods/getSysinfo", bytes.NewReader([]byte(body)))
			req.Header.Set("Content-Type", "application/json")
			req.SetBasicAuth(*apiUser, *apiPass)
			t0 := time.Now()
			resp, err := client.Do(req)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				fail++
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				fail++
				return
			}
			ok++
			lat = append(lat, time.Since(t0))
		})
	}
	wg.Wait()
	p50, p95, p99, mx := percentiles(lat)
	fmt.Printf("method invoked=%d ok=%d fail=%d elapsed=%s p50=%s p95=%s p99=%s max=%s\n",
		ok+fail, ok, fail, time.Since(start).Round(time.Millisecond), p50, p95, p99, mx)
}

func runLampPhases(devices []*device) {
	lamp.report("after_connect")
	time.Sleep(time.Second)
	injectDesired(devices, *deltaRatio)
	time.Sleep(8 * time.Second)
	lamp.report("after_delta")
	injectMethods(devices, *methodSample)
	time.Sleep(2 * time.Second)
	lamp.report("after_method")
	if *hold > 0 {
		fmt.Printf("hold=%s report_interval=%s report_ratio=%.2f\n", *hold, *reportInterval, *reportRatio)
		time.Sleep(*hold)
	}
	lamp.report("after_hold")
}
