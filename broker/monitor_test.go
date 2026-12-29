package broker

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeServer struct {
	varz     *server.Varz
	varzErr  error
	conns    []*server.ConnInfo
	connzErr error
	lastOpts *server.ConnzOptions
}

func (f *fakeServer) Varz(*server.VarzOptions) (*server.Varz, error) {
	if f.varzErr != nil {
		return nil, f.varzErr
	}
	return f.varz, nil
}

func (f *fakeServer) Connz(o *server.ConnzOptions) (*server.Connz, error) {
	if f.connzErr != nil {
		return nil, f.connzErr
	}
	f.lastOpts = o
	conns := make([]*server.ConnInfo, 0, len(f.conns))
	for _, c := range f.conns {
		if o.CID != 0 && c.Cid != o.CID {
			continue
		}
		if o.MQTTClient != "" && c.MQTTClient != o.MQTTClient {
			continue
		}
		conns = append(conns, c)
	}
	total := len(conns)
	offset := min(o.Offset, total)
	limit := o.Limit
	if limit <= 0 {
		limit = total
	}
	end := min(offset+limit, total)
	return &server.Connz{Conns: conns[offset:end], Total: total, Offset: offset, Limit: limit}, nil
}

type fakeStreams struct {
	info *nats.StreamInfo
	err  error
}

func (f *fakeStreams) StreamInfo(string, ...nats.JSOpt) (*nats.StreamInfo, error) {
	return f.info, f.err
}

func mqttConn(cid uint64, clientID string, subs uint32) *server.ConnInfo {
	return &server.ConnInfo{
		Cid:        cid,
		Type:       "mqtt",
		MQTTClient: clientID,
		NumSubs:    subs,
		Start:      time.Unix(1000, 0),
		InMsgs:     10,
	}
}

func TestSampleAndOverview(t *testing.T) {
	srv := &fakeServer{
		varz: &server.Varz{Name: "node-1", Version: "2.15.3", Connections: 2},
	}
	m := New(srv, nil, Options{Interval: 15 * time.Second, History: time.Hour})
	m.sample()
	require.Len(t, m.samples, 1)

	srv.varz.InClientMsgs, srv.varz.OutClientMsgs = 100, 50
	srv.varz.InClientBytes, srv.varz.OutClientBytes = 1000, 500
	m.mu.Lock()
	m.samples[0].Time = time.Now().Add(-15 * time.Second)
	m.mu.Unlock()
	m.sample()

	ov := m.Overview("")
	assert.Equal(t, "node-1", ov.Node)
	assert.Equal(t, "2.15.3", ov.Version)
	assert.Equal(t, 2, ov.Connections)
	require.Len(t, ov.Series, 1)
	require.NotNil(t, ov.Series[0].MsgRate)
	require.NotNil(t, ov.Series[0].ByteRate)
	assert.InDelta(t, 10.0, *ov.Series[0].MsgRate, 0.5)   // (100+50)/15
	assert.InDelta(t, 100.0, *ov.Series[0].ByteRate, 0.5) // (1000+500)/15
}

func TestBuildSeriesLeavesGaps(t *testing.T) {
	base := time.Unix(1000, 0)
	samples := []sample{
		{Time: base, InMsgs: 0, OutMsgs: 0, InBytes: 0, OutBytes: 0},
		{Time: base.Add(15 * time.Second), InMsgs: 30, OutMsgs: 30, InBytes: 300, OutBytes: 300},
		{Time: base.Add(45 * time.Second), InMsgs: 90, OutMsgs: 90, InBytes: 900, OutBytes: 900}, // missing sample
		{Time: base.Add(60 * time.Second), InMsgs: 1, OutMsgs: 1, InBytes: 1, OutBytes: 1},       // counter reset
		{Time: base.Add(75 * time.Second), InMsgs: 16, OutMsgs: 16, InBytes: 16, OutBytes: 16},
	}

	series := buildSeries(samples, 15*time.Second, "")
	require.Len(t, series, 4)
	assert.NotNil(t, series[0].MsgRate)
	assert.InDelta(t, 4.0, *series[0].MsgRate, 0.001)
	assert.Nil(t, series[1].MsgRate, "missing sample must be a gap")
	assert.Nil(t, series[2].MsgRate, "counter reset must be a gap")
	require.NotNil(t, series[3].MsgRate)
	assert.InDelta(t, 2.0, *series[3].MsgRate, 0.001)
}

func TestConnectionsUsesNATSPagination(t *testing.T) {
	conns := make([]*server.ConnInfo, 100)
	for i := range conns {
		conns[i] = mqttConn(uint64(i+1), "dev", 0)
	}
	srv := &fakeServer{conns: conns}
	m := New(srv, nil, Options{})

	page, err := m.Connections(ConnQuery{Page: 3, PageSize: 10})
	require.NoError(t, err)
	assert.Equal(t, 100, page.Total)
	assert.Equal(t, 3, page.Page)
	assert.Equal(t, 10, page.PageSize)
	require.Len(t, page.Items, 10)
	assert.Equal(t, uint64(21), page.Items[0].CID)
	assert.Equal(t, uint64(30), page.Items[9].CID)

	require.NotNil(t, srv.lastOpts)
	assert.Equal(t, 20, srv.lastOpts.Offset)
	assert.Equal(t, 10, srv.lastOpts.Limit)
	assert.Equal(t, server.BySubs, srv.lastOpts.Sort)
}

func TestConnectionsGuardsOffsetOverflow(t *testing.T) {
	srv := &fakeServer{conns: []*server.ConnInfo{mqttConn(1, "dev", 0)}}
	m := New(srv, nil, Options{})

	cases := []struct {
		name       string
		page       int
		wantOffset int
	}{
		{name: "max safe page", page: math.MaxInt/20 + 1, wantOffset: (math.MaxInt / 20) * 20},
		{name: "first overflowing page", page: math.MaxInt/20 + 2, wantOffset: math.MaxInt},
		{name: "max int page", page: math.MaxInt, wantOffset: math.MaxInt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page, err := m.Connections(ConnQuery{Page: tc.page, PageSize: 20})
			require.NoError(t, err)
			assert.Equal(t, 1, page.Total)
			assert.Empty(t, page.Items)
			require.NotNil(t, srv.lastOpts)
			assert.Equal(t, tc.wantOffset, srv.lastOpts.Offset)
			assert.Equal(t, 20, srv.lastOpts.Limit)
		})
	}
}

func TestConnectionsSortPassthrough(t *testing.T) {
	for _, field := range []string{"cid", "start", "subs", "pending", "msgs_to", "msgs_from", "bytes_to", "bytes_from", "last", "idle", "uptime", "rtt"} {
		t.Run(field, func(t *testing.T) {
			srv := &fakeServer{}
			m := New(srv, nil, Options{})
			_, err := m.Connections(ConnQuery{Sort: field})
			require.NoError(t, err)
			require.NotNil(t, srv.lastOpts)
			assert.Equal(t, server.SortOpt(field), srv.lastOpts.Sort)
		})
	}

	for _, field := range []string{"", "bogus", "stop", "reason"} {
		t.Run("fallback_"+field, func(t *testing.T) {
			srv := &fakeServer{}
			m := New(srv, nil, Options{})
			_, err := m.Connections(ConnQuery{Sort: field})
			require.NoError(t, err)
			assert.Equal(t, server.BySubs, srv.lastOpts.Sort)
		})
	}
}

func TestConnectionsIncludesAllConnectionTypes(t *testing.T) {
	srv := &fakeServer{conns: []*server.ConnInfo{
		mqttConn(1, "dev-1", 0),
		{Cid: 2, Type: "nats", Name: "tio-app-internal", NumSubs: 3, IP: "10.0.0.5", Port: 5000, InBytes: 100, OutBytes: 200},
	}}
	m := New(srv, nil, Options{})

	page, err := m.Connections(ConnQuery{PageSize: 10})
	require.NoError(t, err)
	assert.Equal(t, 2, page.Total)
	require.Len(t, page.Items, 2)
	assert.Equal(t, "mqtt", page.Items[0].Type)
	assert.Equal(t, "dev-1", page.Items[0].ClientID)
	assert.Equal(t, "nats", page.Items[1].Type)
	assert.Equal(t, "tio-app-internal", page.Items[1].Name)
	assert.Equal(t, "10.0.0.5", page.Items[1].IP)
	assert.Equal(t, 5000, page.Items[1].Port)
	assert.Equal(t, int64(100), page.Items[1].InBytes)
	assert.Equal(t, int64(200), page.Items[1].OutBytes)
}

func TestConnectionsExactClientID(t *testing.T) {
	srv := &fakeServer{conns: []*server.ConnInfo{
		mqttConn(1, "alpha", 0),
		mqttConn(2, "bravo", 5),
	}}
	m := New(srv, nil, Options{})

	page, err := m.Connections(ConnQuery{ClientID: "bravo"})
	require.NoError(t, err)
	assert.Equal(t, 1, page.Total)
	assert.Equal(t, "bravo", page.Items[0].ClientID)
	require.NotNil(t, srv.lastOpts)
	assert.Equal(t, "bravo", srv.lastOpts.MQTTClient)
}

type fakeSessStreams struct {
	fakeStreams
	data []byte
	err  error
}

func (f *fakeSessStreams) GetLastMsg(stream, subject string, _ ...nats.JSOpt) (*nats.RawStreamMsg, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &nats.RawStreamMsg{Subject: subject, Data: f.data}, nil
}

func TestMQTTConnectionDetailSubscriptionQoS(t *testing.T) {
	assert.Equal(t, "xUcsxQGs", mqttSessionHash("demo-dev-06"))

	srv := &fakeServer{conns: []*server.ConnInfo{{
		Cid:        3,
		Type:       "mqtt",
		MQTTClient: "demo-dev-06",
		Subs: []string{
			"$iothub.things.demo-dev-06.methods.*.req",
			"$iothub.things.demo-dev-06.shadows.name.default.update.delta",
			"$MQTT.sub.abc",
		},
	}}}

	sess := []byte(`{"id":"demo-dev-06","clean":true,"subs":{"$iothub.things.demo-dev-06.methods.*.req":1,"$iothub.things.demo-dev-06.shadows.name.default.update.delta":0}}`)
	m := New(srv, &fakeSessStreams{data: sess}, Options{})
	detail, err := m.Connection(3, "")
	require.NoError(t, err)
	assert.Equal(t, map[string]int{
		"$iothub.things.demo-dev-06.methods.*.req":                     1,
		"$iothub.things.demo-dev-06.shadows.name.default.update.delta": 0,
	}, detail.SubscriptionQoS)

	// Mismatched session ID degrades silently.
	m = New(srv, &fakeSessStreams{data: []byte(`{"id":"other","subs":{"a":1}}`)}, Options{})
	detail, err = m.Connection(3, "")
	require.NoError(t, err)
	assert.Nil(t, detail.SubscriptionQoS)

	// Lookup error degrades silently.
	m = New(srv, &fakeSessStreams{err: assert.AnError}, Options{})
	detail, err = m.Connection(3, "")
	require.NoError(t, err)
	assert.Nil(t, detail.SubscriptionQoS)
}

func TestConnectionDetail(t *testing.T) {
	srv := &fakeServer{conns: []*server.ConnInfo{{
		Cid:        9,
		Type:       "mqtt",
		MQTTClient: "dev-9",
		NumSubs:    3,
		IP:         "39.144.1.2",
		Port:       4567,
		Subs: []string{
			"$iothub.things.dev-9.methods.*.req",
			"$iothub.things.dev-9.shadows.name.default.update.delta",
			"$MQTT.sub.abc",
		},
		InBytes:  100,
		OutBytes: 200,
		Pending:  5,
		Idle:     "1s",
		Uptime:   "2s",
		RTT:      "3ms",
	}}}
	m := New(srv, nil, Options{})

	detail, err := m.Connection(9, "")
	require.NoError(t, err)
	assert.Equal(t, "dev-9", detail.ClientID)
	assert.Equal(t, uint32(3), detail.SubscriptionCount)
	assert.Equal(t, "39.144.1.2", detail.IP)
	assert.Equal(t, 4567, detail.Port)
	assert.Equal(t, int64(100), detail.InBytes)
	assert.Equal(t, int64(200), detail.OutBytes)
	assert.Equal(t, 5, detail.Pending)
	assert.Equal(t, "3ms", detail.RTT)
	assert.ElementsMatch(t, []string{
		"$iothub.things.dev-9.methods.*.req",
		"$iothub.things.dev-9.shadows.name.default.update.delta",
	}, detail.Subscriptions)
	assert.Equal(t, []string{"$MQTT.sub.abc"}, detail.InternalSubscriptions)

	_, err = m.Connection(10, "")
	assert.ErrorIs(t, err, ErrConnectionNotFound)
}

func TestConsumerUsage(t *testing.T) {
	ok := New(&fakeServer{}, &fakeStreams{info: &nats.StreamInfo{
		Config: nats.StreamConfig{MaxConsumers: 100},
		State:  nats.StreamState{Consumers: 7},
	}}, Options{}).consumerUsage()
	assert.Equal(t, ConsumerUsage{Stream: StreamName, State: "ok", Usage: 7, Limit: 100, LimitState: "limited"}, ok)

	inherited := New(&fakeServer{}, &fakeStreams{info: &nats.StreamInfo{
		Config: nats.StreamConfig{MaxConsumers: -1},
	}}, Options{ServerDefaultMaxConsumers: 80000}).consumerUsage()
	assert.Equal(t, 80000, inherited.Limit)
	assert.Equal(t, "limited", inherited.LimitState)

	unlimited := New(&fakeServer{}, &fakeStreams{info: &nats.StreamInfo{}}, Options{}).consumerUsage()
	assert.Equal(t, -1, unlimited.Limit)
	assert.Equal(t, "unlimited", unlimited.LimitState)

	missing := New(&fakeServer{}, &fakeStreams{err: nats.ErrStreamNotFound}, Options{}).consumerUsage()
	assert.Equal(t, "not_created", missing.State)

	unknown := New(&fakeServer{}, &fakeStreams{err: assert.AnError}, Options{}).consumerUsage()
	assert.Equal(t, "unknown", unknown.State)
	assert.Equal(t, "unknown", unknown.LimitState)
}

type fakeClusterVarz struct {
	varz []*server.Varz
	err  error
}

func (f *fakeClusterVarz) ClusterVarz(context.Context) ([]*server.Varz, error) {
	return f.varz, f.err
}

func lookupGaugeVecValue(t *testing.T, name, node string) (float64, bool) {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "node" && lp.GetValue() == node {
					return m.GetGauge().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

func gaugeVecValue(t *testing.T, name, node string) float64 {
	t.Helper()
	v, ok := lookupGaugeVecValue(t, name, node)
	require.True(t, ok, "metric %s{node=%q} not found", name, node)
	return v
}

func gaugeValue(t *testing.T, name string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == name && len(mf.GetMetric()) > 0 {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	return 0
}

func TestClusterOverviewAndFallback(t *testing.T) {
	local := &server.Varz{
		ID:            "srv-1",
		Name:          "tio-1",
		Version:       "2.15.3",
		Connections:   12,
		Subscriptions: 20,
		Mem:           1024,
		CPU:           1.5,
		Uptime:        "2h",
		SlowConsumers: 1,
		InClientMsgs:  100,
		OutClientMsgs: 200,
	}
	srv := &fakeServer{varz: local}
	cluster := &fakeClusterVarz{varz: []*server.Varz{
		{ID: "srv-2", Name: "tio-2", Version: "2.15.3", Connections: 15},
		local,
		{ID: "srv-0", Name: "tio-0", Version: "2.15.3", Connections: 10},
		// Same name as local, different ID: must NOT be marked Local.
		{ID: "srv-1-dup", Name: "tio-1", Version: "2.15.3", Connections: 3},
	}}
	streams := &fakeStreams{info: &nats.StreamInfo{
		Config: nats.StreamConfig{MaxConsumers: 80000},
		State:  nats.StreamState{Consumers: 5},
	}}
	m := New(srv, streams, Options{ClusterVarz: cluster})
	m.sampleCtx(t.Context())

	ov := m.Overview("")
	assert.Equal(t, ModeEmbeddedCluster, ov.Mode)
	assert.Equal(t, "cluster", ov.Scope)
	assert.Equal(t, 40, ov.Connections)
	require.NotNil(t, ov.Cluster)
	assert.Equal(t, 4, ov.Cluster.NodeCount)
	assert.Equal(t, 40, ov.Cluster.Connections)
	require.Len(t, ov.Cluster.Nodes, 4)
	assert.Equal(t, []NodeSummary{
		{Node: "tio-0", ServerID: "srv-0", Version: "2.15.3", Connections: 10},
		{
			Node:          "tio-1",
			ServerID:      "srv-1",
			Version:       "2.15.3",
			Connections:   12,
			Subscriptions: 20,
			Mem:           1024,
			CPU:           1.5,
			Uptime:        "2h",
			SlowConsumers: 1,
			InMsgs:        100,
			OutMsgs:       200,
			Local:         true,
		},
		{Node: "tio-1", ServerID: "srv-1-dup", Version: "2.15.3", Connections: 3, Local: false},
		{Node: "tio-2", ServerID: "srv-2", Version: "2.15.3", Connections: 15},
	}, ov.Cluster.Nodes)
	assert.Equal(t, float64(5), gaugeValue(t, "tio_mqtt_jetstream_consumers"))
	assert.Equal(t, float64(80000), gaugeValue(t, "tio_mqtt_jetstream_consumer_limit"))

	// Per-node Prometheus metrics must be exported for observed nodes.
	assert.Equal(t, float64(10), gaugeVecValue(t, "tio_nats_node_connections", "tio-0"))
	assert.Equal(t, float64(15), gaugeVecValue(t, "tio_nats_node_connections", "tio-2"))

	// Error falls back cleanly to local node summary; not_created resets consumer gauge to 0
	// and vanished node labels are cleaned up.
	cluster.err = assert.AnError
	streams.info = nil
	streams.err = nats.ErrStreamNotFound
	m.sampleCtx(t.Context())
	ov = m.Overview("")
	assert.Equal(t, ModeStandalone, ov.Mode)
	assert.Equal(t, "node", ov.Scope)
	assert.Equal(t, 12, ov.Connections)
	require.NotNil(t, ov.Cluster)
	assert.Equal(t, 1, ov.Cluster.NodeCount)
	assert.Equal(t, 12, ov.Cluster.Connections)
	assert.True(t, ov.Cluster.Nodes[0].Local)
	assert.Equal(t, float64(0), gaugeValue(t, "tio_mqtt_jetstream_consumers"))
	assert.Equal(t, float64(12), gaugeVecValue(t, "tio_nats_node_connections", "tio-1"))
	_, foundStale := lookupGaugeVecValue(t, "tio_nats_node_connections", "tio-2")
	assert.False(t, foundStale, "stale node label must be deleted from Prometheus metrics")
}

type fakeClusterConnz struct {
	conns     []NodeConnInfo
	lastQuery ClusterConnzQuery
}

func (f *fakeClusterConnz) ClusterConnz(_ context.Context, q ClusterConnzQuery) (NodeConnzResult, error) {
	f.lastQuery = q
	var out []NodeConnInfo
	for _, nc := range f.conns {
		if q.Node != "" && nc.Node != q.Node && nc.ServerID != q.Node {
			continue
		}
		if q.Type != "" && nc.Conn.Type != q.Type {
			continue
		}
		if q.CID != 0 && nc.Conn.Cid != q.CID {
			continue
		}
		if q.ClientID != "" && nc.Conn.MQTTClient != q.ClientID {
			continue
		}
		out = append(out, nc)
	}
	total := len(out)
	if q.Offset >= total {
		return NodeConnzResult{Total: total}, nil
	}
	end := total
	if q.Limit > 0 {
		end = min(q.Offset+q.Limit, total)
	}
	return NodeConnzResult{Conns: out[q.Offset:end], Total: total}, nil
}

func TestExternalModeAndClusterConnzDisambiguation(t *testing.T) {
	srv := &fakeServer{varz: &server.Varz{ID: "cluster", Name: "cluster", Version: "2.15.4", Connections: 3}}
	clusterVarz := &fakeClusterVarz{varz: []*server.Varz{
		{ID: "id-0", Name: "nats-0", Version: "2.15.4", Connections: 2},
		{ID: "id-1", Name: "nats-1", Version: "2.15.4", Connections: 1},
	}}
	clusterConnz := &fakeClusterConnz{conns: []NodeConnInfo{
		{
			Node: "nats-0", ServerID: "id-0",
			Conn: &server.ConnInfo{Cid: 7, Type: "mqtt", Account: "TIO_APP", MQTTClient: "dev-a"},
		},
		{
			Node: "nats-0", ServerID: "id-0",
			Conn: &server.ConnInfo{Cid: 8, Type: "nats", Account: "TIO_SYS", Name: "sys"},
		},
		{
			Node: "nats-1", ServerID: "id-1",
			Conn: &server.ConnInfo{Cid: 7, Type: "mqtt", Account: "TIO_APP", MQTTClient: "dev-b"},
		},
	}}

	m := New(srv, nil, Options{
		ClusterVarz:  clusterVarz,
		ClusterConnz: clusterConnz,
		External:     true,
	})
	m.sampleCtx(t.Context())

	ov := m.Overview("")
	assert.Equal(t, ModeExternalCluster, ov.Mode)
	assert.Equal(t, "cluster", ov.Scope)
	require.NotNil(t, ov.Cluster)
	for _, n := range ov.Cluster.Nodes {
		assert.False(t, n.Local, "external cluster nodes must never be marked local")
	}

	// Filter by node and type.
	page, err := m.Connections(ConnQuery{Node: "nats-0", Type: "mqtt"})
	require.NoError(t, err)
	assert.Equal(t, 1, page.Total)
	assert.Equal(t, "nats-0", page.Items[0].Node)
	assert.Equal(t, "TIO_APP", page.Items[0].Account)
	assert.Equal(t, "dev-a", page.Items[0].ClientID)

	// Disambiguate colliding CID=7 across nats-0 and nats-1.
	d0, err := m.Connection(7, "nats-0")
	require.NoError(t, err)
	assert.Equal(t, "nats-0", d0.Node)
	assert.Equal(t, "dev-a", d0.ClientID)

	d1, err := m.Connection(7, "nats-1")
	require.NoError(t, err)
	assert.Equal(t, "nats-1", d1.Node)
	assert.Equal(t, "dev-b", d1.ClientID)
	assert.Equal(t, "TIO_APP", d1.Account)

	_, err = m.Connection(7, "nats-2")
	assert.ErrorIs(t, err, ErrConnectionNotFound)
}

func TestBuildSeriesClusterPerNodeDeltas(t *testing.T) {
	base := time.Unix(2000, 0)
	samples := []sample{
		{
			Time: base,
			Nodes: map[string]nodeCounters{
				"n1": {InMsgs: 100, OutMsgs: 50, InBytes: 1000, OutBytes: 500},
				"n2": {InMsgs: 200, OutMsgs: 100, InBytes: 2000, OutBytes: 1000},
				"n3": {InMsgs: 300, OutMsgs: 150, InBytes: 3000, OutBytes: 1500},
			},
		},
		// Normal interval: n1 +15, n2 +30, n3 +45 msgs -> 90 / 15s = 6 msg/s; bytes -> 900 / 15s = 60 B/s
		{
			Time: base.Add(15 * time.Second),
			Nodes: map[string]nodeCounters{
				"n1": {InMsgs: 110, OutMsgs: 55, InBytes: 1100, OutBytes: 550},
				"n2": {InMsgs: 220, OutMsgs: 110, InBytes: 2200, OutBytes: 1100},
				"n3": {InMsgs: 330, OutMsgs: 165, InBytes: 3300, OutBytes: 1650},
			},
		},
		// n2 restarted (counters reset) and n3 timed out transiently; n1 still produces +30 msgs / 300 bytes -> 2 msg/s, 20 B/s
		{
			Time: base.Add(30 * time.Second),
			Nodes: map[string]nodeCounters{
				"n1": {InMsgs: 130, OutMsgs: 65, InBytes: 1300, OutBytes: 650},
				"n2": {InMsgs: 1, OutMsgs: 1, InBytes: 10, OutBytes: 10},
			},
		},
		// All reachable nodes reset -> gap (nil)
		{
			Time: base.Add(45 * time.Second),
			Nodes: map[string]nodeCounters{
				"n1": {InMsgs: 1, OutMsgs: 1, InBytes: 10, OutBytes: 10},
				"n2": {InMsgs: 0, OutMsgs: 0, InBytes: 0, OutBytes: 0},
			},
		},
	}

	series := buildSeries(samples, 15*time.Second, "")
	require.Len(t, series, 3)

	require.NotNil(t, series[0].MsgRate)
	assert.InDelta(t, 6.0, *series[0].MsgRate, 0.001)
	assert.InDelta(t, 60.0, *series[0].ByteRate, 0.001)

	require.NotNil(t, series[1].MsgRate, "single node restart/timeout must not blank out cluster series")
	assert.InDelta(t, 2.0, *series[1].MsgRate, 0.001)
	assert.InDelta(t, 20.0, *series[1].ByteRate, 0.001)

	assert.Nil(t, series[2].MsgRate, "all nodes resetting must leave a gap")
	assert.Nil(t, series[2].ByteRate)
}

func TestOverviewSelectedNodeSeries(t *testing.T) {
	srv := &fakeServer{varz: &server.Varz{ID: "id-1", Name: "tio-1", Version: "2.15.4"}}
	cluster := &fakeClusterVarz{varz: []*server.Varz{
		{ID: "id-1", Name: "tio-1", Version: "2.15.4", InClientMsgs: 10, OutClientMsgs: 5, InClientBytes: 100, OutClientBytes: 50},
		{ID: "id-2", Name: "tio-2", Version: "2.15.4", InClientMsgs: 20, OutClientMsgs: 10, InClientBytes: 200, OutClientBytes: 100},
	}}
	m := New(srv, nil, Options{ClusterVarz: cluster, Interval: 15 * time.Second})
	m.sampleCtx(t.Context())
	m.mu.Lock()
	m.samples[0].Time = time.Now().Add(-15 * time.Second)
	m.mu.Unlock()
	cluster.varz = []*server.Varz{
		{ID: "id-1", Name: "tio-1", Version: "2.15.4", InClientMsgs: 25, OutClientMsgs: 20, InClientBytes: 250, OutClientBytes: 200},
		{ID: "id-2", Name: "tio-2", Version: "2.15.4", InClientMsgs: 80, OutClientMsgs: 40, InClientBytes: 800, OutClientBytes: 400},
	}
	m.sampleCtx(t.Context())

	// Cluster-wide: (15+15) + (60+30) = 120 msgs / 15s = 8 msg/s
	allOv := m.Overview("")
	assert.Equal(t, "cluster", allOv.Scope)
	assert.Empty(t, allOv.SelectedNode)
	require.Len(t, allOv.Series, 1)
	require.NotNil(t, allOv.Series[0].MsgRate)
	assert.InDelta(t, 8.0, *allOv.Series[0].MsgRate, 0.2)

	// Selected node tio-1 only: (15+15) = 30 msgs / 15s = 2 msg/s
	node1Ov := m.Overview("tio-1")
	assert.Equal(t, "node", node1Ov.Scope)
	assert.Equal(t, "tio-1", node1Ov.SelectedNode)
	require.Len(t, node1Ov.Series, 1)
	require.NotNil(t, node1Ov.Series[0].MsgRate)
	assert.InDelta(t, 2.0, *node1Ov.Series[0].MsgRate, 0.1)

	// Unknown node returns gap (nil)
	unknownOv := m.Overview("missing-node")
	assert.Equal(t, "node", unknownOv.Scope)
	assert.Equal(t, "missing-node", unknownOv.SelectedNode)
	require.Len(t, unknownOv.Series, 1)
	assert.Nil(t, unknownOv.Series[0].MsgRate)

	// Per-node Prometheus metrics reflect the latest sample for unique node names.
	assert.Equal(t, float64(25), gaugeVecValue(t, "tio_nats_node_in_msgs", "tio-1"))
	assert.Equal(t, float64(80), gaugeVecValue(t, "tio_nats_node_in_msgs", "tio-2"))
	assert.Equal(t, float64(800), gaugeVecValue(t, "tio_nats_node_in_bytes", "tio-2"))
}

func TestOverviewResourcesStandaloneAndCluster(t *testing.T) {
	// Standalone single node
	standaloneSrv := &fakeServer{
		varz: &server.Varz{
			ID:            "s1",
			Name:          "solo",
			Version:       "2.15.4",
			Mem:           64 << 20,
			CPU:           12.5,
			Cores:         4,
			Uptime:        "3h2m",
			Subscriptions: 42,
			SlowConsumers: 1,
			JetStream: server.JetStreamVarz{
				Stats: &server.JetStreamStats{Memory: 4 << 20, Store: 16 << 20},
			},
		},
	}
	sm := New(standaloneSrv, nil, Options{Interval: 15 * time.Second})
	sm.sampleCtx(t.Context())
	sov := sm.Overview("")
	require.NotNil(t, sov.Resources)
	assert.Equal(t, int64(64<<20), sov.Resources.Mem)
	assert.InDelta(t, 12.5, sov.Resources.CPU, 0.001)
	assert.Equal(t, 4, sov.Resources.Cores)
	assert.Equal(t, "3h2m", sov.Resources.Uptime)
	assert.Equal(t, uint32(42), sov.Resources.Subscriptions)
	assert.Equal(t, int64(1), sov.Resources.SlowConsumers)
	assert.Equal(t, uint64(4<<20), sov.Resources.JSMem)
	assert.Equal(t, uint64(16<<20), sov.Resources.JSStore)

	// Cluster aggregation and per-node scoping
	cluster := &fakeClusterVarz{varz: []*server.Varz{
		{
			ID: "n1", Name: "node-1", Version: "2.15.4", Mem: 50 << 20, CPU: 10.0, Cores: 2,
			Uptime: "1d", Subscriptions: 20, SlowConsumers: 0,
			JetStream: server.JetStreamVarz{Stats: &server.JetStreamStats{Memory: 2 << 20, Store: 10 << 20}},
		},
		{
			ID: "n2", Name: "node-2", Version: "2.15.4", Mem: 70 << 20, CPU: 15.5, Cores: 4,
			Uptime: "2d", Subscriptions: 35, SlowConsumers: 2,
			JetStream: server.JetStreamVarz{Stats: &server.JetStreamStats{Memory: 3 << 20, Store: 20 << 20}},
		},
	}}
	cm := New(standaloneSrv, nil, Options{ClusterVarz: cluster, Interval: 15 * time.Second})
	cm.sampleCtx(t.Context())

	allOv := cm.Overview("")
	require.NotNil(t, allOv.Resources)
	assert.Equal(t, int64(120<<20), allOv.Resources.Mem)
	assert.InDelta(t, 25.5, allOv.Resources.CPU, 0.001)
	assert.Equal(t, 6, allOv.Resources.Cores)
	assert.Empty(t, allOv.Resources.Uptime)
	assert.Equal(t, uint32(55), allOv.Resources.Subscriptions)
	assert.Equal(t, int64(2), allOv.Resources.SlowConsumers)
	assert.Equal(t, uint64(5<<20), allOv.Resources.JSMem)
	assert.Equal(t, uint64(30<<20), allOv.Resources.JSStore)

	n2Ov := cm.Overview("node-2")
	require.NotNil(t, n2Ov.Resources)
	assert.Equal(t, int64(70<<20), n2Ov.Resources.Mem)
	assert.InDelta(t, 15.5, n2Ov.Resources.CPU, 0.001)
	assert.Equal(t, 4, n2Ov.Resources.Cores)
	assert.Equal(t, "2d", n2Ov.Resources.Uptime)
	assert.Equal(t, uint32(35), n2Ov.Resources.Subscriptions)
	assert.Equal(t, int64(2), n2Ov.Resources.SlowConsumers)
	assert.Equal(t, uint64(3<<20), n2Ov.Resources.JSMem)
	assert.Equal(t, uint64(20<<20), n2Ov.Resources.JSStore)
}
