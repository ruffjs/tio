package broker

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"ruff.io/tio/metrics"
)

const (
	mqttSessionStreamName  = "$MQTT_sess"
	mqttSessionSubjectPref = "$MQTT.sess."
	mqttSessionHashDigits  = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	mqttSessionHashLen     = 8
)

// lastMsgGetter is implemented by nats.JetStreamContext; it is optional so tests and
// minimal StreamInfoer implementations keep working.
type lastMsgGetter interface {
	GetLastMsg(stream, subject string, opts ...nats.JSOpt) (*nats.RawStreamMsg, error)
}

// mqttSessionHash mirrors nats-server's getHash used for $MQTT.sess.<hash> subjects.
func mqttSessionHash(clientID string) string {
	sum := sha256.Sum256([]byte(clientID))
	out := make([]byte, mqttSessionHashLen)
	for i := range mqttSessionHashLen {
		out[i] = mqttSessionHashDigits[int(sum[i])%len(mqttSessionHashDigits)]
	}
	return string(out)
}

// lookupMQTTSubQoS reads the per-subscription QoS recorded in the NATS $MQTT_sess stream.
// It is best-effort: any failure returns nil so the detail view still works.
func (m *Monitor) lookupMQTTSubQoS(clientID string, subs []string) map[string]int {
	if clientID == "" || len(subs) == 0 || m.streams == nil {
		return nil
	}
	getter, ok := m.streams.(lastMsgGetter)
	if !ok {
		return nil
	}
	msg, err := getter.GetLastMsg(mqttSessionStreamName, mqttSessionSubjectPref+mqttSessionHash(clientID), nats.MaxWait(500*time.Millisecond))
	if err != nil || msg == nil {
		return nil
	}
	var sess struct {
		ID   string         `json:"id"`
		Subs map[string]int `json:"subs"`
	}
	if json.Unmarshal(msg.Data, &sess) != nil || sess.ID != clientID || len(sess.Subs) == 0 {
		return nil
	}
	out := make(map[string]int, len(subs))
	for _, s := range subs {
		if q, ok := sess.Subs[s]; ok && q >= 0 && q <= 2 {
			out[s] = q
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

const (
	// StreamName is the JetStream stream the embedded MQTT broker uses.
	StreamName = "$MQTT_msgs"

	DefaultInterval = 15 * time.Second
	DefaultHistory  = time.Hour

	DefaultPageSize = 20
	MaxPageSize     = 200
)

var ErrConnectionNotFound = errors.New("connection not found")

// sortable lists the NATS connection sorts for open connections. ByStop and ByReason
// are excluded because they apply to closed connections and would dereference nil.
var sortable = map[server.SortOpt]struct{}{
	server.ByCid:      {},
	server.ByStart:    {},
	server.BySubs:     {},
	server.ByPending:  {},
	server.ByOutMsgs:  {},
	server.ByInMsgs:   {},
	server.ByOutBytes: {},
	server.ByInBytes:  {},
	server.ByLast:     {},
	server.ByIdle:     {},
	server.ByUptime:   {},
	server.ByRTT:      {},
}

// ValidSort reports whether field is a supported NATS Connz sort for open connections.
func ValidSort(field string) bool {
	_, ok := sortable[server.SortOpt(field)]
	return ok
}

func connzSort(field string) server.SortOpt {
	if ValidSort(field) {
		return server.SortOpt(field)
	}
	return server.BySubs
}

// Server is the subset of the embedded NATS server used for sampling.
type Server interface {
	Varz(opts *server.VarzOptions) (*server.Varz, error)
	Connz(opts *server.ConnzOptions) (*server.Connz, error)
}

// StreamInfoer reads JetStream stream state, usually the connector's JetStream context.
type StreamInfoer interface {
	StreamInfo(stream string, opts ...nats.JSOpt) (*nats.StreamInfo, error)
}

// ClusterVarzReader returns Varz snapshots from all reachable cluster nodes.
type ClusterVarzReader interface {
	ClusterVarz(ctx context.Context) ([]*server.Varz, error)
}

// Mode describes how the monitored NATS broker is deployed.
type Mode string

const (
	ModeStandalone      Mode = "standalone"
	ModeEmbeddedCluster Mode = "embedded_cluster"
	ModeExternalCluster Mode = "external_cluster"
)

// ValidConnType reports whether typ is an allowed connection type filter.
func ValidConnType(typ string) bool {
	return typ == "" || typ == "mqtt" || typ == "nats"
}

// NodeConnInfo pairs a NATS connection snapshot with the server node that owns it.
type NodeConnInfo struct {
	Node     string
	ServerID string
	Conn     *server.ConnInfo
}

// NodeConnzResult holds a page of cluster-aware connection snapshots.
type NodeConnzResult struct {
	Conns []NodeConnInfo
	Total int
}

// ClusterConnzQuery specifies filters, sort and pagination for ClusterConnz.
type ClusterConnzQuery struct {
	Node          string
	Type          string
	CID           uint64
	ClientID      string
	Sort          server.SortOpt
	Offset        int
	Limit         int
	Subscriptions bool
}

// ClusterConnzReader returns connection snapshots across cluster nodes with node attribution.
type ClusterConnzReader interface {
	ClusterConnz(ctx context.Context, q ClusterConnzQuery) (NodeConnzResult, error)
}

type Options struct {
	Interval time.Duration
	History  time.Duration
	// ServerDefaultMaxConsumers is the effective server-level consumer limit (<=0 means unlimited).
	ServerDefaultMaxConsumers int
	// ClusterVarz optionally aggregates node connection counts across the cluster.
	ClusterVarz ClusterVarzReader
	// ClusterConnz optionally queries connections across cluster nodes with node attribution.
	ClusterConnz ClusterConnzReader
	// External reports whether the broker is an external standalone NATS cluster.
	External bool
}

type nodeCounters struct {
	Name     string
	InMsgs   int64
	OutMsgs  int64
	InBytes  int64
	OutBytes int64
}

type sample struct {
	Time        time.Time
	InMsgs      int64
	OutMsgs     int64
	InBytes     int64
	OutBytes    int64
	Connections int
	Nodes       map[string]nodeCounters
}

type Monitor struct {
	srv     Server
	streams StreamInfoer
	opt     Options

	mu               sync.RWMutex
	samples          []sample
	node             string
	version          string
	cluster          *ClusterSummary
	knownMetricNodes map[string]struct{}
}

func New(srv Server, streams StreamInfoer, opt Options) *Monitor {
	if opt.Interval <= 0 {
		opt.Interval = DefaultInterval
	}
	if opt.History <= 0 {
		opt.History = DefaultHistory
	}
	return &Monitor{srv: srv, streams: streams, opt: opt}
}

// Start samples immediately and then on every interval until ctx is done.
func (m *Monitor) Start(ctx context.Context) {
	m.sampleCtx(ctx)
	go func() {
		ticker := time.NewTicker(m.opt.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.sampleCtx(ctx)
			}
		}
	}()
}

func (m *Monitor) maxSamples() int {
	return int(m.opt.History/m.opt.Interval) + 1
}

func (m *Monitor) sample() {
	m.sampleCtx(context.Background())
}

func (m *Monitor) sampleCtx(ctx context.Context) {
	v, err := m.srv.Varz(nil)
	if err != nil {
		return
	}
	s := sample{
		Time:        time.Now(),
		InMsgs:      v.InClientMsgs,
		OutMsgs:     v.OutClientMsgs,
		InBytes:     v.InClientBytes,
		OutBytes:    v.OutClientBytes,
		Connections: v.Connections,
	}

	cluster, nodeMap, allVarz := m.sampleCluster(ctx, v)
	s.Nodes = nodeMap
	s.Connections = cluster.Connections
	consumer := m.consumerUsage()
	metrics.MQTTClusterNodes.Set(float64(cluster.NodeCount))
	metrics.MQTTClusterConnections.Set(float64(cluster.Connections))

	seenNodes := make(map[string]struct{}, len(allVarz))
	for _, nv := range allVarz {
		if nv == nil {
			continue
		}
		label := cmp.Or(nv.Name, nv.ID)
		if label == "" {
			continue
		}
		seenNodes[label] = struct{}{}
		metrics.NATSNodeConnections.WithLabelValues(label).Set(float64(nv.Connections))
		metrics.NATSNodeSubscriptions.WithLabelValues(label).Set(float64(nv.Subscriptions))
		metrics.NATSNodeMemBytes.WithLabelValues(label).Set(float64(nv.Mem))
		metrics.NATSNodeCPUPercent.WithLabelValues(label).Set(nv.CPU)
		metrics.NATSNodeSlowConsumers.WithLabelValues(label).Set(float64(nv.SlowConsumers))
		metrics.NATSNodeInMsgs.WithLabelValues(label).Set(float64(nv.InClientMsgs))
		metrics.NATSNodeOutMsgs.WithLabelValues(label).Set(float64(nv.OutClientMsgs))
		metrics.NATSNodeInBytes.WithLabelValues(label).Set(float64(nv.InClientBytes))
		metrics.NATSNodeOutBytes.WithLabelValues(label).Set(float64(nv.OutClientBytes))
	}

	switch consumer.State {
	case "ok":
		metrics.MQTTJetStreamConsumers.Set(float64(consumer.Usage))
		metrics.MQTTJetStreamConsumerLimit.Set(float64(consumer.Limit))
	case "not_created":
		metrics.MQTTJetStreamConsumers.Set(0)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for oldNode := range m.knownMetricNodes {
		if _, ok := seenNodes[oldNode]; !ok {
			metrics.DeleteNATSNodeMetrics(oldNode)
		}
	}
	m.knownMetricNodes = seenNodes
	m.node = v.Name
	m.version = v.Version
	m.cluster = cluster
	m.samples = append(m.samples, s)
	if over := len(m.samples) - m.maxSamples(); over > 0 {
		m.samples = m.samples[over:]
	}
}

func (m *Monitor) sampleCluster(parent context.Context, local *server.Varz) (*ClusterSummary, map[string]nodeCounters, []*server.Varz) {
	var all []*server.Varz
	if m.opt.ClusterVarz != nil {
		ctx, cancel := context.WithTimeout(parent, time.Second)
		res, err := m.opt.ClusterVarz.ClusterVarz(ctx)
		cancel()
		if err == nil && len(res) > 0 {
			all = res
		}
	}
	if len(all) == 0 {
		all = []*server.Varz{local}
	}

	nodes := make([]NodeSummary, 0, len(all))
	nodeMap := make(map[string]nodeCounters, len(all))
	totalConns := 0
	for _, v := range all {
		if v == nil {
			continue
		}
		isLocal := !m.opt.External && (
			(local.ID != "" && v.ID != "" && v.ID == local.ID) ||
				((local.ID == "" || v.ID == "") && v.Name == local.Name))
		totalConns += v.Connections
		if key := cmp.Or(v.ID, v.Name); key != "" {
			nodeMap[key] = nodeCounters{
				Name:     v.Name,
				InMsgs:   v.InClientMsgs,
				OutMsgs:  v.OutClientMsgs,
				InBytes:  v.InClientBytes,
				OutBytes: v.OutClientBytes,
			}
		}
		var jsMem, jsStore uint64
		if v.JetStream.Stats != nil {
			jsMem = v.JetStream.Stats.Memory
			jsStore = v.JetStream.Stats.Store
		}
		nodes = append(nodes, NodeSummary{
			Node:          v.Name,
			ServerID:      v.ID,
			Version:       v.Version,
			Connections:   v.Connections,
			Subscriptions: v.Subscriptions,
			Mem:           v.Mem,
			CPU:           v.CPU,
			Cores:         v.Cores,
			Uptime:        v.Uptime,
			SlowConsumers: v.SlowConsumers,
			JSMem:         jsMem,
			JSStore:       jsStore,
			InMsgs:        v.InClientMsgs,
			OutMsgs:       v.OutClientMsgs,
			Local:         isLocal,
		})
	}
	slices.SortFunc(nodes, func(a, b NodeSummary) int {
		return cmp.Compare(a.Node, b.Node)
	})
	return &ClusterSummary{
		NodeCount:   len(nodes),
		Connections: totalConns,
		Nodes:       nodes,
	}, nodeMap, all
}

type SeriesPoint struct {
	Time     time.Time `json:"time"`
	MsgRate  *float64  `json:"msgRate"`
	ByteRate *float64  `json:"byteRate"`
}

type ConsumerUsage struct {
	Stream string `json:"stream"`
	// State is "ok", "not_created" or "unknown".
	State string `json:"state"`
	Usage int    `json:"usage"`
	// Limit is -1 when there is no effective limit.
	Limit int `json:"limit"`
	// LimitState is "limited", "unlimited" or "unknown".
	LimitState string `json:"limitState"`
}

type NodeSummary struct {
	Node          string  `json:"node"`
	ServerID      string  `json:"serverId,omitempty"`
	Version       string  `json:"version"`
	Connections   int     `json:"connections"`
	Subscriptions uint32  `json:"subscriptions,omitzero"`
	Mem           int64   `json:"mem,omitzero"`
	CPU           float64 `json:"cpu,omitzero"`
	Cores         int     `json:"cores,omitzero"`
	Uptime        string  `json:"uptime,omitempty"`
	SlowConsumers int64   `json:"slowConsumers,omitzero"`
	JSMem         uint64  `json:"jsMem,omitzero"`
	JSStore       uint64  `json:"jsStore,omitzero"`
	InMsgs        int64   `json:"inMsgs,omitzero"`
	OutMsgs       int64   `json:"outMsgs,omitzero"`
	Local         bool    `json:"local,omitzero"`
}

type ResourceSummary struct {
	Mem           int64   `json:"mem,omitzero"`
	CPU           float64 `json:"cpu,omitzero"`
	Cores         int     `json:"cores,omitzero"`
	Uptime        string  `json:"uptime,omitempty"`
	Subscriptions uint32  `json:"subscriptions,omitzero"`
	SlowConsumers int64   `json:"slowConsumers,omitzero"`
	JSMem         uint64  `json:"jsMem,omitzero"`
	JSStore       uint64  `json:"jsStore,omitzero"`
}

type ClusterSummary struct {
	NodeCount   int           `json:"nodeCount"`
	Connections int           `json:"connections"`
	Nodes       []NodeSummary `json:"nodes"`
}

type Overview struct {
	Mode         Mode             `json:"mode"`
	Scope        string           `json:"scope"`
	SelectedNode string           `json:"selectedNode,omitempty"`
	Node         string           `json:"node"`
	Version      string           `json:"version"`
	SampledAt    time.Time        `json:"sampledAt"`
	Connections  int              `json:"connections"`
	Resources    *ResourceSummary `json:"resources,omitzero"`
	Cluster      *ClusterSummary  `json:"cluster,omitzero"`
	Consumer     ConsumerUsage    `json:"consumer"`
	Series       []SeriesPoint    `json:"series"`
}

func summarizeResources(cluster *ClusterSummary, nodeFilter string) *ResourceSummary {
	if cluster == nil || len(cluster.Nodes) == 0 {
		return nil
	}
	res := &ResourceSummary{}
	matched := 0
	var lastUptime string
	for _, n := range cluster.Nodes {
		if nodeFilter != "" && n.Node != nodeFilter && n.ServerID != nodeFilter {
			continue
		}
		matched++
		res.Mem += n.Mem
		res.CPU += n.CPU
		res.Cores += n.Cores
		res.Subscriptions += n.Subscriptions
		res.SlowConsumers += n.SlowConsumers
		res.JSMem += n.JSMem
		res.JSStore += n.JSStore
		lastUptime = n.Uptime
	}
	if matched == 0 {
		return nil
	}
	if matched == 1 {
		res.Uptime = lastUptime
	}
	return res
}

func (m *Monitor) Overview(nodeFilter string) Overview {
	m.mu.RLock()
	samples := append([]sample(nil), m.samples...)
	node, version := m.node, m.version
	var cluster *ClusterSummary
	if m.cluster != nil {
		cp := *m.cluster
		cp.Nodes = slices.Clone(m.cluster.Nodes)
		cluster = &cp
	}
	m.mu.RUnlock()

	mode := ModeStandalone
	scope := "node"
	if m.opt.External {
		mode = ModeExternalCluster
		scope = "cluster"
	} else if cluster != nil && cluster.NodeCount > 1 {
		mode = ModeEmbeddedCluster
		scope = "cluster"
	}
	if nodeFilter != "" {
		scope = "node"
	}

	ov := Overview{
		Mode:         mode,
		Scope:        scope,
		SelectedNode: nodeFilter,
		Node:         node,
		Version:      version,
		Resources:    summarizeResources(cluster, nodeFilter),
		Cluster:      cluster,
		Consumer:     m.consumerUsage(),
		Series:       buildSeries(samples, m.opt.Interval, nodeFilter),
	}
	if n := len(samples); n > 0 {
		ov.SampledAt = samples[n-1].Time
		ov.Connections = samples[n-1].Connections
	}
	return ov
}

func findNodeCounters(nodes map[string]nodeCounters, target string) (nodeCounters, bool) {
	if nc, ok := nodes[target]; ok {
		return nc, true
	}
	for _, nc := range nodes {
		if nc.Name == target {
			return nc, true
		}
	}
	return nodeCounters{}, false
}

// buildSeries converts cumulative samples to per-second rates.
// When targetNode is non-empty, only that node's counters are used.
// Otherwise, when per-node snapshots are available, deltas are summed across monotonic
// nodes so a single-node restart or transient timeout does not blank out the cluster series.
func buildSeries(samples []sample, interval time.Duration, targetNode string) []SeriesPoint {
	maxGap := interval*7/4 + time.Second
	out := make([]SeriesPoint, 0, len(samples))
	for i := 1; i < len(samples); i++ {
		prev, cur := samples[i-1], samples[i]
		dt := cur.Time.Sub(prev.Time).Seconds()
		p := SeriesPoint{Time: cur.Time}
		if dt > 0 && cur.Time.Sub(prev.Time) <= maxGap {
			if targetNode != "" {
				pn, okPrev := findNodeCounters(prev.Nodes, targetNode)
				cn, okCur := findNodeCounters(cur.Nodes, targetNode)
				if okPrev && okCur {
					inMsgs, outMsgs := cn.InMsgs-pn.InMsgs, cn.OutMsgs-pn.OutMsgs
					inBytes, outBytes := cn.InBytes-pn.InBytes, cn.OutBytes-pn.OutBytes
					if inMsgs >= 0 && outMsgs >= 0 && inBytes >= 0 && outBytes >= 0 {
						msgRate := float64(inMsgs+outMsgs) / dt
						byteRate := float64(inBytes+outBytes) / dt
						p.MsgRate, p.ByteRate = &msgRate, &byteRate
					}
				}
			} else if len(prev.Nodes) > 0 && len(cur.Nodes) > 0 {
				var sumMsgs, sumBytes int64
				matched := 0
				for id, cn := range cur.Nodes {
					pn, ok := prev.Nodes[id]
					if !ok {
						continue
					}
					inMsgs, outMsgs := cn.InMsgs-pn.InMsgs, cn.OutMsgs-pn.OutMsgs
					inBytes, outBytes := cn.InBytes-pn.InBytes, cn.OutBytes-pn.OutBytes
					if inMsgs < 0 || outMsgs < 0 || inBytes < 0 || outBytes < 0 {
						continue
					}
					sumMsgs += inMsgs + outMsgs
					sumBytes += inBytes + outBytes
					matched++
				}
				if matched > 0 {
					msgRate := float64(sumMsgs) / dt
					byteRate := float64(sumBytes) / dt
					p.MsgRate, p.ByteRate = &msgRate, &byteRate
				}
			} else {
				inMsgs, outMsgs := cur.InMsgs-prev.InMsgs, cur.OutMsgs-prev.OutMsgs
				inBytes, outBytes := cur.InBytes-prev.InBytes, cur.OutBytes-prev.OutBytes
				if inMsgs >= 0 && outMsgs >= 0 && inBytes >= 0 && outBytes >= 0 {
					msgRate := float64(inMsgs+outMsgs) / dt
					byteRate := float64(inBytes+outBytes) / dt
					p.MsgRate, p.ByteRate = &msgRate, &byteRate
				}
			}
		}
		out = append(out, p)
	}
	return out
}

func (m *Monitor) consumerUsage() ConsumerUsage {
	u := ConsumerUsage{Stream: StreamName}
	if m.streams == nil {
		u.State, u.LimitState = "unknown", "unknown"
		return u
	}
	info, err := m.streams.StreamInfo(StreamName)
	if errors.Is(err, nats.ErrStreamNotFound) {
		u.State, u.LimitState = "not_created", "unknown"
		return u
	}
	if err != nil {
		u.State, u.LimitState = "unknown", "unknown"
		return u
	}

	u.State = "ok"
	u.Usage = info.State.Consumers
	u.Limit = info.Config.MaxConsumers
	if u.Limit <= 0 {
		u.Limit = m.opt.ServerDefaultMaxConsumers
	}
	if u.Limit <= 0 {
		u.Limit, u.LimitState = -1, "unlimited"
	} else {
		u.LimitState = "limited"
	}
	return u
}

type ConnQuery struct {
	// Node filters connections to a single NATS node name or ID.
	Node string
	// Type filters connections by protocol type ("mqtt" or "nats").
	Type string
	// ClientID is an exact MQTT client ID, filtered by NATS Connz.
	ClientID string
	// Sort is one of the NATS Connz sort options; see ValidSort.
	Sort     string
	Page     int
	PageSize int
}

type ConnItem struct {
	CID           uint64    `json:"cid"`
	Node          string    `json:"node,omitempty"`
	ServerID      string    `json:"serverId,omitempty"`
	Account       string    `json:"account,omitempty"`
	ClientID      string    `json:"clientId"`
	Name          string    `json:"name"`
	Type          string    `json:"type"`
	IP            string    `json:"ip"`
	Port          int       `json:"port"`
	Start         time.Time `json:"start"`
	LastActivity  time.Time `json:"lastActivity"`
	InMsgs        int64     `json:"inMsgs"`
	OutMsgs       int64     `json:"outMsgs"`
	InBytes       int64     `json:"inBytes"`
	OutBytes      int64     `json:"outBytes"`
	Subscriptions uint32    `json:"subscriptions"`
}

type ConnPage struct {
	Page     int        `json:"page"`
	PageSize int        `json:"pageSize"`
	Total    int        `json:"total"`
	Items    []ConnItem `json:"items"`
}

type ConnDetail struct {
	CID          uint64    `json:"cid"`
	Node         string    `json:"node,omitempty"`
	ServerID     string    `json:"serverId,omitempty"`
	Account      string    `json:"account,omitempty"`
	ClientID     string    `json:"clientId"`
	Name         string    `json:"name"`
	Type         string    `json:"type"`
	IP           string    `json:"ip"`
	Port         int       `json:"port"`
	Start        time.Time `json:"start"`
	LastActivity time.Time `json:"lastActivity"`
	InMsgs       int64     `json:"inMsgs"`
	OutMsgs      int64     `json:"outMsgs"`
	InBytes      int64     `json:"inBytes"`
	OutBytes     int64     `json:"outBytes"`
	Pending      int       `json:"pending"`
	Idle         string    `json:"idle"`
	Uptime       string    `json:"uptime"`
	RTT          string    `json:"rtt"`
	// SubscriptionCount is the total reported by NATS, including internal subscriptions.
	SubscriptionCount     uint32   `json:"subscriptionCount"`
	Subscriptions         []string `json:"subscriptions"`
	InternalSubscriptions []string `json:"internalSubscriptions"`
	// SubscriptionQoS maps MQTT subscription subjects to their QoS (best-effort, may be absent).
	SubscriptionQoS map[string]int `json:"subscriptionQos,omitempty"`
}

// Connections returns one page of online connections. When ClusterConnz is configured,
// connections are queried cluster-wide with node attribution.
func (m *Monitor) Connections(q ConnQuery) (ConnPage, error) {
	page, pageSize := q.Page, q.PageSize
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = DefaultPageSize
	}
	if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}

	offset := math.MaxInt
	if page-1 <= math.MaxInt/pageSize {
		offset = (page - 1) * pageSize
	}

	if m.opt.ClusterConnz != nil {
		res, err := m.opt.ClusterConnz.ClusterConnz(context.Background(), ClusterConnzQuery{
			Node:     q.Node,
			Type:     q.Type,
			ClientID: q.ClientID,
			Sort:     connzSort(q.Sort),
			Offset:   offset,
			Limit:    pageSize,
		})
		if err != nil {
			return ConnPage{}, err
		}
		items := make([]ConnItem, 0, len(res.Conns))
		for _, nc := range res.Conns {
			if nc.Conn == nil {
				continue
			}
			items = append(items, connItem(nc.Conn, nc.Node, nc.ServerID))
		}
		return ConnPage{Page: page, PageSize: pageSize, Total: res.Total, Items: items}, nil
	}

	m.mu.RLock()
	nodeName := m.node
	m.mu.RUnlock()
	if q.Node != "" && nodeName != "" && q.Node != nodeName {
		return ConnPage{Page: page, PageSize: pageSize, Total: 0, Items: []ConnItem{}}, nil
	}

	if q.Type == "" {
		connz, err := m.srv.Connz(&server.ConnzOptions{
			MQTTClient: q.ClientID,
			Sort:       connzSort(q.Sort),
			Offset:     offset,
			Limit:      pageSize,
		})
		if err != nil {
			return ConnPage{}, err
		}
		items := make([]ConnItem, 0, len(connz.Conns))
		for _, c := range connz.Conns {
			items = append(items, connItem(c, nodeName, ""))
		}
		return ConnPage{Page: page, PageSize: pageSize, Total: connz.Total, Items: items}, nil
	}

	const scanBatch = 5000
	var filtered []*server.ConnInfo
	scanOffset := 0
	for {
		connz, err := m.srv.Connz(&server.ConnzOptions{
			MQTTClient: q.ClientID,
			Sort:       connzSort(q.Sort),
			Offset:     scanOffset,
			Limit:      scanBatch,
		})
		if err != nil {
			return ConnPage{}, err
		}
		for _, c := range connz.Conns {
			if c.Type == q.Type {
				filtered = append(filtered, c)
			}
		}
		scanOffset += len(connz.Conns)
		if len(connz.Conns) == 0 || len(connz.Conns) < scanBatch || (connz.Total > 0 && scanOffset >= connz.Total) {
			break
		}
	}
	total := len(filtered)
	if offset >= total {
		return ConnPage{Page: page, PageSize: pageSize, Total: total, Items: []ConnItem{}}, nil
	}
	end := min(offset+pageSize, total)
	items := make([]ConnItem, 0, end-offset)
	for _, c := range filtered[offset:end] {
		items = append(items, connItem(c, nodeName, ""))
	}
	return ConnPage{Page: page, PageSize: pageSize, Total: total, Items: items}, nil
}

func connItem(c *server.ConnInfo, node, serverID string) ConnItem {
	return ConnItem{
		CID:           c.Cid,
		Node:          node,
		ServerID:      serverID,
		Account:       c.Account,
		ClientID:      c.MQTTClient,
		Name:          c.Name,
		Type:          c.Type,
		IP:            c.IP,
		Port:          c.Port,
		Start:         c.Start,
		LastActivity:  c.LastActivity,
		InMsgs:        c.InMsgs,
		OutMsgs:       c.OutMsgs,
		InBytes:       c.InBytes,
		OutBytes:      c.OutBytes,
		Subscriptions: c.NumSubs,
	}
}

func (m *Monitor) Connection(cid uint64, node string) (ConnDetail, error) {
	if m.opt.ClusterConnz != nil {
		res, err := m.opt.ClusterConnz.ClusterConnz(context.Background(), ClusterConnzQuery{
			Node:          node,
			CID:           cid,
			Subscriptions: true,
			Limit:         1,
		})
		if err != nil {
			return ConnDetail{}, err
		}
		for _, nc := range res.Conns {
			if nc.Conn == nil || nc.Conn.Cid != cid {
				continue
			}
			d := connDetail(nc.Conn, nc.Node, nc.ServerID)
			if d.Type == "mqtt" {
				d.SubscriptionQoS = m.lookupMQTTSubQoS(d.ClientID, d.Subscriptions)
			}
			return d, nil
		}
		return ConnDetail{}, ErrConnectionNotFound
	}

	m.mu.RLock()
	nodeName := m.node
	m.mu.RUnlock()
	if node != "" && nodeName != "" && node != nodeName {
		return ConnDetail{}, ErrConnectionNotFound
	}

	connz, err := m.srv.Connz(&server.ConnzOptions{CID: cid, Subscriptions: true})
	if err != nil {
		return ConnDetail{}, err
	}
	for _, c := range connz.Conns {
		if c.Cid != cid {
			continue
		}
		d := connDetail(c, nodeName, "")
		if d.Type == "mqtt" {
			d.SubscriptionQoS = m.lookupMQTTSubQoS(d.ClientID, d.Subscriptions)
		}
		return d, nil
	}
	return ConnDetail{}, ErrConnectionNotFound
}

func connDetail(c *server.ConnInfo, node, serverID string) ConnDetail {
	visible, internal := splitSubscriptions(c.Subs)
	return ConnDetail{
		CID:                   c.Cid,
		Node:                  node,
		ServerID:              serverID,
		Account:               c.Account,
		ClientID:              c.MQTTClient,
		Name:                  c.Name,
		Type:                  c.Type,
		IP:                    c.IP,
		Port:                  c.Port,
		Start:                 c.Start,
		LastActivity:          c.LastActivity,
		InMsgs:                c.InMsgs,
		OutMsgs:               c.OutMsgs,
		InBytes:               c.InBytes,
		OutBytes:              c.OutBytes,
		Pending:               c.Pending,
		Idle:                  c.Idle,
		Uptime:                c.Uptime,
		RTT:                   c.RTT,
		SubscriptionCount:     c.NumSubs,
		Subscriptions:         visible,
		InternalSubscriptions: internal,
	}
}

func splitSubscriptions(subs []string) (visible, internal []string) {
	visible = make([]string, 0, len(subs))
	internal = make([]string, 0)
	for _, s := range subs {
		if strings.HasPrefix(s, "$MQTT.") {
			internal = append(internal, s)
			continue
		}
		visible = append(visible, s)
	}
	return visible, internal
}
