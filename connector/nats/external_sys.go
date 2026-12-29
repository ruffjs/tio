package nats

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"ruff.io/tio/broker"
	"ruff.io/tio/config"
)

const (
	sysPingVarzSubj      = "$SYS.REQ.SERVER.PING.VARZ"
	sysPingConnzSubj     = "$SYS.REQ.SERVER.PING.CONNZ"
	sysServerConnzSubFmt = "$SYS.REQ.SERVER.%s.CONNZ"
	sysKickSubjFormat    = "$SYS.REQ.SERVER.%s.KICK"
	sysConnzPageSize     = 5000
	sysGatherTimeout     = 800 * time.Millisecond
	sysGatherQuietTime   = 150 * time.Millisecond
)

type externalServerConnz struct {
	ServerID   string
	ServerName string
	Conns      []*server.ConnInfo
	Complete   bool
}

type sysVarzFullEnvelope struct {
	Server struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	} `json:"server"`
	Data struct {
		ID             string  `json:"server_id"`
		Name           string  `json:"server_name"`
		Version        string  `json:"version"`
		Connections    int     `json:"connections"`
		Subscriptions  uint32  `json:"subscriptions"`
		Mem            int64                `json:"mem"`
		CPU            float64              `json:"cpu"`
		Cores          int                  `json:"cores"`
		Uptime         string               `json:"uptime"`
		SlowConsumers  int64                `json:"slow_consumers"`
		JetStream      server.JetStreamVarz `json:"jetstream"`
		InClientMsgs   int64                `json:"in_client_msgs"`
		OutClientMsgs  int64   `json:"out_client_msgs"`
		InClientBytes  int64   `json:"in_client_bytes"`
		OutClientBytes int64   `json:"out_client_bytes"`
	} `json:"data"`
}

type sysConnzEnvelope struct {
	Server struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	} `json:"server"`
	Data struct {
		Conns  []*server.ConnInfo `json:"connections"`
		Total  int                `json:"total"`
		Offset int                `json:"offset"`
		Limit  int                `json:"limit"`
	} `json:"data"`
	Error struct {
		Code        int    `json:"code"`
		Description string `json:"description"`
	} `json:"error"`
}

func natsClientTLSOptions(tlsCfg config.NatsTLSClientConfig) (nats.Option, error) {
	if tlsCfg.CAFile == "" && tlsCfg.CertFile == "" && tlsCfg.KeyFile == "" && tlsCfg.ServerName == "" {
		return nil, nil
	}
	tc := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: tlsCfg.ServerName,
	}
	if tlsCfg.CAFile != "" {
		caPEM, err := os.ReadFile(tlsCfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file %q: %w", tlsCfg.CAFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("invalid CA PEM in %q", tlsCfg.CAFile)
		}
		tc.RootCAs = pool
	}
	if tlsCfg.CertFile != "" || tlsCfg.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(tlsCfg.CertFile, tlsCfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client key pair: %w", err)
		}
		tc.Certificates = []tls.Certificate{cert}
	}
	return nats.Secure(tc), nil
}

func sysScatterGather(ctx context.Context, sys *nats.Conn, subject string, payload []byte, onMsg func([]byte)) error {
	if sys == nil || !sys.IsConnected() {
		return errors.New("system connection not available")
	}
	inbox := nats.NewInbox()
	sub, err := sys.SubscribeSync(inbox)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Unsubscribe() }()

	if err := sys.PublishRequest(subject, inbox, payload); err != nil {
		return err
	}
	if err := sys.FlushTimeout(300 * time.Millisecond); err != nil {
		return err
	}

	overallDeadline := time.Now().Add(sysGatherTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(overallDeadline) {
		overallDeadline = d
	}

	gotAny := false
	for {
		wait := time.Until(overallDeadline)
		if wait <= 0 {
			break
		}
		if gotAny && wait > sysGatherQuietTime {
			wait = sysGatherQuietTime
		}
		msg, err := sub.NextMsg(wait)
		if err != nil {
			break
		}
		gotAny = true
		onMsg(msg.Data)
	}
	return nil
}

func sysPingVarz(ctx context.Context, sys *nats.Conn) ([]*server.Varz, error) {
	byID := make(map[string]*server.Varz)
	err := sysScatterGather(ctx, sys, sysPingVarzSubj, []byte("{}"), func(data []byte) {
		var env sysVarzFullEnvelope
		if json.Unmarshal(data, &env) != nil {
			return
		}
		id := cmp.Or(env.Data.ID, env.Server.ID)
		if id == "" {
			return
		}
		name := cmp.Or(env.Data.Name, env.Server.Name)
		byID[id] = &server.Varz{
			ID:             id,
			Name:           name,
			Version:        env.Data.Version,
			Connections:    env.Data.Connections,
			Subscriptions:  env.Data.Subscriptions,
			Mem:            env.Data.Mem,
			CPU:            env.Data.CPU,
			Cores:          env.Data.Cores,
			Uptime:         env.Data.Uptime,
			SlowConsumers:  env.Data.SlowConsumers,
			JetStream:      env.Data.JetStream,
			InClientMsgs:   env.Data.InClientMsgs,
			OutClientMsgs:  env.Data.OutClientMsgs,
			InClientBytes:  env.Data.InClientBytes,
			OutClientBytes: env.Data.OutClientBytes,
		}
	})
	if err != nil {
		return nil, err
	}
	out := make([]*server.Varz, 0, len(byID))
	for _, v := range byID {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b *server.Varz) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

func sysPingConnz(ctx context.Context, sys *nats.Conn, opts *server.ConnzOptions) ([]externalServerConnz, error) {
	targeted := opts != nil && (opts.CID != 0 || opts.MQTTClient != "" || opts.User != "")
	if targeted {
		return sysPingConnzScatter(ctx, sys, opts, sysConnzPageSize)
	}
	nodes, err := sysPingVarz(ctx, sys)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, nil
	}

	out := make([]externalServerConnz, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Go(func() {
			out[i] = sysFetchServerConnz(ctx, sys, n.ID, n.Name, opts, sysConnzPageSize)
		})
	}
	wg.Wait()
	slices.SortFunc(out, func(a, b externalServerConnz) int {
		if c := cmp.Compare(a.ServerName, b.ServerName); c != 0 {
			return c
		}
		return cmp.Compare(a.ServerID, b.ServerID)
	})
	return out, nil
}

func sysPingConnzScatter(ctx context.Context, sys *nats.Conn, opts *server.ConnzOptions, pageSize int) ([]externalServerConnz, error) {
	reqOpts := server.ConnzEventOptions{}
	if opts != nil {
		reqOpts.ConnzOptions = *opts
	}
	reqOpts.Offset = 0
	reqOpts.Limit = pageSize

	payload, err := json.Marshal(reqOpts)
	if err != nil {
		return nil, err
	}

	byServer := make(map[string]externalServerConnz)
	err = sysScatterGather(ctx, sys, sysPingConnzSubj, payload, func(data []byte) {
		var env sysConnzEnvelope
		if json.Unmarshal(data, &env) != nil || env.Server.ID == "" || env.Error.Code != 0 {
			return
		}
		complete := len(env.Data.Conns) >= env.Data.Total || len(env.Data.Conns) < pageSize
		byServer[env.Server.ID] = externalServerConnz{
			ServerID:   env.Server.ID,
			ServerName: env.Server.Name,
			Conns:      env.Data.Conns,
			Complete:   complete,
		}
	})
	if err != nil {
		return nil, err
	}

	out := make([]externalServerConnz, 0, len(byServer))
	for _, sc := range byServer {
		out = append(out, sc)
	}
	slices.SortFunc(out, func(a, b externalServerConnz) int {
		if c := cmp.Compare(a.ServerName, b.ServerName); c != 0 {
			return c
		}
		return cmp.Compare(a.ServerID, b.ServerID)
	})
	return out, nil
}

func sysRequestServerConnz(ctx context.Context, sys *nats.Conn, serverID string, opts server.ConnzEventOptions) (*sysConnzEnvelope, error) {
	if sys == nil || !sys.IsConnected() {
		return nil, errors.New("system connection not available")
	}
	payload, err := json.Marshal(opts)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	reply, err := sys.RequestWithContext(reqCtx, fmt.Sprintf(sysServerConnzSubFmt, serverID), payload)
	if err != nil {
		return nil, err
	}
	var env sysConnzEnvelope
	if err := json.Unmarshal(reply.Data, &env); err != nil {
		return nil, err
	}
	if env.Error.Code != 0 {
		return nil, fmt.Errorf("server %q connz error %d: %s", serverID, env.Error.Code, env.Error.Description)
	}
	return &env, nil
}

func sysFetchServerConnz(ctx context.Context, sys *nats.Conn, serverID, serverName string, opts *server.ConnzOptions, pageSize int) externalServerConnz {
	res := externalServerConnz{
		ServerID:   serverID,
		ServerName: serverName,
	}
	if sys == nil || !sys.IsConnected() || pageSize <= 0 {
		return res
	}
	offset := 0
	for {
		if ctx.Err() != nil {
			return res
		}
		reqOpts := server.ConnzEventOptions{}
		if opts != nil {
			reqOpts.ConnzOptions = *opts
		}
		reqOpts.Offset = offset
		reqOpts.Limit = pageSize

		env, err := sysRequestServerConnz(ctx, sys, serverID, reqOpts)
		if err != nil {
			return res
		}
		res.Conns = append(res.Conns, env.Data.Conns...)
		offset += len(env.Data.Conns)
		if len(env.Data.Conns) == 0 || (env.Data.Total > 0 && offset >= env.Data.Total) || len(env.Data.Conns) < pageSize {
			res.Complete = true
			return res
		}
	}
}

func sysKickClient(ctx context.Context, sys *nats.Conn, serverID string, cid uint64) error {
	if sys == nil || !sys.IsConnected() {
		return errors.New("system connection not available")
	}
	reqCtx, cancel := context.WithTimeout(ctx, systemRequestTimeout)
	defer cancel()

	payload, err := json.Marshal(server.KickClientReq{CID: cid})
	if err != nil {
		return err
	}
	reply, err := sys.RequestWithContext(reqCtx, fmt.Sprintf(sysKickSubjFormat, serverID), payload)
	if err != nil {
		return fmt.Errorf("kick cid %d on server %q: %w", cid, serverID, err)
	}
	var env struct {
		Error struct {
			Code        int    `json:"code"`
			Description string `json:"description"`
		} `json:"error"`
	}
	if json.Unmarshal(reply.Data, &env) == nil && env.Error.Code != 0 {
		return fmt.Errorf("kick cid %d on server %q: %s", cid, serverID, env.Error.Description)
	}
	return nil
}

// externalMonitorBackend implements broker.Server against a standalone NATS
// cluster using $SYS scatter-gather requests.
type externalMonitorBackend struct {
	connector *Connector
}

func (b *externalMonitorBackend) Varz(_ *server.VarzOptions) (*server.Varz, error) {
	b.connector.presenceMu.RLock()
	sys := b.connector.sysConn
	b.connector.presenceMu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	nodes, err := sysPingVarz(ctx, sys)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, errors.New("no NATS cluster nodes responded to $SYS varz")
	}
	agg := &server.Varz{
		ID:      "cluster",
		Name:    "cluster",
		Version: nodes[0].Version,
	}
	if len(nodes) == 1 {
		agg.ID = nodes[0].ID
		agg.Name = nodes[0].Name
	}
	for _, v := range nodes {
		agg.Connections += v.Connections
		agg.InClientMsgs += v.InClientMsgs
		agg.OutClientMsgs += v.OutClientMsgs
		agg.InClientBytes += v.InClientBytes
		agg.OutClientBytes += v.OutClientBytes
	}
	return agg, nil
}

func (b *externalMonitorBackend) Connz(opts *server.ConnzOptions) (*server.Connz, error) {
	b.connector.presenceMu.RLock()
	sys := b.connector.sysConn
	b.connector.presenceMu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	query := server.ConnzOptions{}
	if opts != nil {
		query.CID = opts.CID
		query.MQTTClient = opts.MQTTClient
		query.Subscriptions = opts.Subscriptions
		query.Username = opts.Username
		query.User = opts.User
	}

	perServer, err := sysPingConnz(ctx, sys, &query)
	if err != nil {
		return nil, err
	}

	var merged []*server.ConnInfo
	for _, sc := range perServer {
		merged = append(merged, sc.Conns...)
	}

	sortOpt := server.BySubs
	if opts != nil && opts.Sort != "" {
		sortOpt = opts.Sort
	}
	sortConnInfos(merged, sortOpt)

	total := len(merged)
	offset := 0
	limit := total
	if opts != nil {
		offset = max(opts.Offset, 0)
		if opts.Limit > 0 {
			limit = opts.Limit
		}
	}
	if offset >= total {
		return &server.Connz{Total: total, Offset: offset, Limit: limit}, nil
	}
	end := min(offset+limit, total)
	return &server.Connz{
		Conns:  merged[offset:end],
		Total:  total,
		Offset: offset,
		Limit:  limit,
	}, nil
}

func sortNodeConnInfos(conns []broker.NodeConnInfo, sortOpt server.SortOpt) {
	slices.SortFunc(conns, func(a, b broker.NodeConnInfo) int {
		if c := compareConnInfos(a.Conn, b.Conn, sortOpt); c != 0 {
			return c
		}
		if n := cmp.Compare(a.Node, b.Node); n != 0 {
			return n
		}
		if n := strings.Compare(a.Conn.MQTTClient, b.Conn.MQTTClient); n != 0 {
			return n
		}
		return cmp.Compare(a.Conn.Cid, b.Conn.Cid)
	})
}

func sortConnInfos(conns []*server.ConnInfo, sortOpt server.SortOpt) {
	slices.SortFunc(conns, func(a, b *server.ConnInfo) int {
		if c := compareConnInfos(a, b, sortOpt); c != 0 {
			return c
		}
		if n := strings.Compare(a.MQTTClient, b.MQTTClient); n != 0 {
			return n
		}
		return cmp.Compare(a.Cid, b.Cid)
	})
}

func compareConnInfos(a, b *server.ConnInfo, sortOpt server.SortOpt) int {
	switch sortOpt {
	case server.ByCid:
		return cmp.Compare(a.Cid, b.Cid)
	case server.ByStart:
		return a.Start.Compare(b.Start)
	case server.BySubs:
		return cmp.Compare(b.NumSubs, a.NumSubs)
	case server.ByPending:
		return cmp.Compare(b.Pending, a.Pending)
	case server.ByOutMsgs:
		return cmp.Compare(b.OutMsgs, a.OutMsgs)
	case server.ByInMsgs:
		return cmp.Compare(b.InMsgs, a.InMsgs)
	case server.ByOutBytes:
		return cmp.Compare(b.OutBytes, a.OutBytes)
	case server.ByInBytes:
		return cmp.Compare(b.InBytes, a.InBytes)
	case server.ByLast:
		return b.LastActivity.Compare(a.LastActivity)
	case server.ByIdle:
		return cmp.Compare(parseDurationOrZero(b.Idle), parseDurationOrZero(a.Idle))
	case server.ByUptime:
		return cmp.Compare(parseDurationOrZero(a.Uptime), parseDurationOrZero(b.Uptime))
	case server.ByRTT:
		return cmp.Compare(parseDurationOrZero(b.RTT), parseDurationOrZero(a.RTT))
	default:
		return cmp.Compare(b.NumSubs, a.NumSubs)
	}
}

// ClusterConnz gathers connections across the NATS cluster (or local embedded server)
// with node attribution, optional node/type filtering, sorting and pagination.
func (c *Connector) ClusterConnz(ctx context.Context, q broker.ClusterConnzQuery) (broker.NodeConnzResult, error) {
	c.presenceMu.RLock()
	srv, sys := c.natsSvr, c.sysConn
	c.presenceMu.RUnlock()

	if !c.isExternal() {
		if srv == nil {
			return broker.NodeConnzResult{}, server.ErrServerNotRunning
		}
		if c.isSingleNode() || sys == nil || !sys.IsConnected() || countConnectedRoutePeers(srv.Server()) == 0 {
			return localClusterConnz(srv.Server(), q)
		}
	}

	reqCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
	}

	sortOpt := cmp.Or(q.Sort, server.BySubs)
	offset := max(q.Offset, 0)

	if q.Node != "" {
		nodes, err := c.ClusterVarz(reqCtx)
		if err != nil {
			return broker.NodeConnzResult{}, err
		}
		var target *server.Varz
		for _, v := range nodes {
			if v != nil && (v.Name == q.Node || v.ID == q.Node) {
				target = v
				break
			}
		}
		if target == nil {
			return broker.NodeConnzResult{Conns: []broker.NodeConnInfo{}, Total: 0}, nil
		}
		if q.Type == "" && q.CID == 0 {
			env, err := sysRequestServerConnz(reqCtx, sys, target.ID, server.ConnzEventOptions{
				ConnzOptions: server.ConnzOptions{
					MQTTClient:    q.ClientID,
					Sort:          sortOpt,
					Offset:        offset,
					Limit:         q.Limit,
					Subscriptions: q.Subscriptions,
				},
			})
			if err != nil {
				return broker.NodeConnzResult{}, err
			}
			conns := make([]broker.NodeConnInfo, 0, len(env.Data.Conns))
			for _, ci := range env.Data.Conns {
				conns = append(conns, broker.NodeConnInfo{
					Node:     target.Name,
					ServerID: target.ID,
					Conn:     ci,
				})
			}
			return broker.NodeConnzResult{Conns: conns, Total: env.Data.Total}, nil
		}

		sc := sysFetchServerConnz(reqCtx, sys, target.ID, target.Name, &server.ConnzOptions{
			CID:           q.CID,
			MQTTClient:    q.ClientID,
			Subscriptions: q.Subscriptions,
		}, sysConnzPageSize)
		merged := make([]broker.NodeConnInfo, 0, len(sc.Conns))
		for _, ci := range sc.Conns {
			if q.Type != "" && ci.Type != q.Type {
				continue
			}
			merged = append(merged, broker.NodeConnInfo{
				Node:     sc.ServerName,
				ServerID: sc.ServerID,
				Conn:     ci,
			})
		}
		if q.CID == 0 {
			sortNodeConnInfos(merged, sortOpt)
		}
		return sliceNodeConnz(merged, offset, q.Limit), nil
	}

	perServer, err := sysPingConnz(reqCtx, sys, &server.ConnzOptions{
		CID:           q.CID,
		MQTTClient:    q.ClientID,
		Subscriptions: q.Subscriptions,
	})
	if err != nil {
		return broker.NodeConnzResult{}, err
	}
	var merged []broker.NodeConnInfo
	for _, sc := range perServer {
		for _, ci := range sc.Conns {
			if q.Type != "" && ci.Type != q.Type {
				continue
			}
			merged = append(merged, broker.NodeConnInfo{
				Node:     sc.ServerName,
				ServerID: sc.ServerID,
				Conn:     ci,
			})
		}
	}
	if q.CID == 0 {
		sortNodeConnInfos(merged, sortOpt)
	}
	return sliceNodeConnz(merged, offset, q.Limit), nil
}

func localClusterConnz(srv *server.Server, q broker.ClusterConnzQuery) (broker.NodeConnzResult, error) {
	v, err := srv.Varz(nil)
	if err != nil {
		return broker.NodeConnzResult{}, err
	}
	if q.Node != "" && q.Node != v.Name && q.Node != v.ID {
		return broker.NodeConnzResult{Conns: []broker.NodeConnInfo{}, Total: 0}, nil
	}
	sortOpt := cmp.Or(q.Sort, server.BySubs)
	offset := max(q.Offset, 0)
	if q.Type == "" {
		connz, err := srv.Connz(&server.ConnzOptions{
			CID:           q.CID,
			MQTTClient:    q.ClientID,
			Sort:          sortOpt,
			Offset:        offset,
			Limit:         q.Limit,
			Subscriptions: q.Subscriptions,
		})
		if err != nil {
			return broker.NodeConnzResult{}, err
		}
		conns := make([]broker.NodeConnInfo, 0, len(connz.Conns))
		for _, ci := range connz.Conns {
			conns = append(conns, broker.NodeConnInfo{
				Node:     v.Name,
				ServerID: v.ID,
				Conn:     ci,
			})
		}
		return broker.NodeConnzResult{Conns: conns, Total: connz.Total}, nil
	}

	var merged []broker.NodeConnInfo
	scanOffset := 0
	for {
		connz, err := srv.Connz(&server.ConnzOptions{
			CID:           q.CID,
			MQTTClient:    q.ClientID,
			Sort:          sortOpt,
			Offset:        scanOffset,
			Limit:         sysConnzPageSize,
			Subscriptions: q.Subscriptions,
		})
		if err != nil {
			return broker.NodeConnzResult{}, err
		}
		for _, ci := range connz.Conns {
			if ci.Type == q.Type {
				merged = append(merged, broker.NodeConnInfo{
					Node:     v.Name,
					ServerID: v.ID,
					Conn:     ci,
				})
			}
		}
		scanOffset += len(connz.Conns)
		if len(connz.Conns) == 0 || len(connz.Conns) < sysConnzPageSize || (connz.Total > 0 && scanOffset >= connz.Total) {
			break
		}
	}
	return sliceNodeConnz(merged, offset, q.Limit), nil
}

func sliceNodeConnz(merged []broker.NodeConnInfo, offset, limit int) broker.NodeConnzResult {
	total := len(merged)
	if offset >= total {
		return broker.NodeConnzResult{Conns: []broker.NodeConnInfo{}, Total: total}
	}
	end := total
	if limit > 0 {
		end = min(offset+limit, total)
	}
	return broker.NodeConnzResult{
		Conns: merged[offset:end],
		Total: total,
	}
}

func parseDurationOrZero(s string) time.Duration {
	if s == "" {
		return 0
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0
	}
	return d
}
