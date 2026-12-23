package embed

// embedded comqtt broker adapter

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/pkg/codec"

	redisv9 "github.com/redis/go-redis/v9"
	mqtt "github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/hooks/storage/badger"
	"github.com/wind-c/comqtt/v2/mqtt/hooks/storage/redis"
	"github.com/wind-c/comqtt/v2/mqtt/listeners"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
	"github.com/wind-c/comqtt/v2/mqtt/system"
)

var _ connector.Connector = (*Broker)(nil)

type Broker struct {
	opt Options

	svr *mqtt.Server

	authzFn AuthzFn
	aclFn   AclFn

	codec  codec.Codec
	bridge Bridge

	// clients caches connector.ClientInfo keyed by thingId. Populated by the
	// presence hook; Connected is always refreshed from the live client.
	clients sync.Map

	// liveByClient/liveByUser index live sessions by authenticated principal.
	// It keeps IsConnected/ClientInfo O(1) and AllClientInfo O(n) instead of
	// scanning every broker client per lookup.
	liveMu       sync.Mutex
	liveByClient map[string]string
	liveByUser   map[string]map[string]struct{}

	// cluster is nil in single-node mode; populated only when SetClusterExtension
	// is called before Prepare.
	cluster atomic.Pointer[clusterRuntime]
	// sessionSeq assigns monotonically increasing physical session handles
	// across the lifetime of Broker so Shutdown / extension replacement never
	// reuses an old seq for a new connection.
	sessionSeq atomic.Uint64

	clientsSnapMu  sync.Mutex
	clientsSnapAt  time.Time
	clientsSnap    []ClientSummary
	clientsSnapTTL time.Duration

	presenceHandlers []connector.PresenceHandler
	presenceMu       sync.Mutex

	presenceEpoch    int64
	presenceRevision atomic.Uint64

	subId atomic.Int32

	subCtx    context.Context
	subCancel context.CancelFunc
	subMu     sync.RWMutex
	closing   bool
	subWG     sync.WaitGroup
	conns     map[net.Conn]struct{}
	connWG    sync.WaitGroup
}

func (b *Broker) ConfigureAuth(authzFn AuthzFn, aclFn AclFn) error {
	b.authzFn = authzFn
	b.aclFn = aclFn
	return nil
}

// SetClusterExtension registers an optional ClusterExtension to intercept
// session lifecycle and retained publishes. Must be called before Prepare
// (or after Shutdown). Passing nil restores lightweight single-node mode.
func (b *Broker) SetClusterExtension(ext ClusterExtension) error {
	b.subMu.Lock()
	defer b.subMu.Unlock()
	if b.svr != nil {
		return errors.New("cannot change cluster extension after Prepare")
	}
	if ext == nil {
		b.cluster.Store(nil)
		return nil
	}
	if _, err := config.ResolvePresenceTopics(b.opt.PresenceTopics, b.opt.ProtocolMode, true); err != nil {
		return err
	}
	b.cluster.Store(newClusterRuntime(ext))
	return nil
}

// PresenceTopicsPolicy returns the resolved MQTT presence topic emission mode
// ("legacy", "event", or "disabled").
func (b *Broker) PresenceTopicsPolicy() string {
	mode, err := config.ResolvePresenceTopics(b.opt.PresenceTopics, b.opt.ProtocolMode, b.cluster.Load() != nil)
	if err != nil {
		return config.PresenceTopicsDisabled
	}
	return mode
}

// Prepare restores the broker state so inline subscriptions can replay retained
// messages before Start opens the network listeners.
func (b *Broker) Prepare(_ context.Context) error {
	if b.authzFn == nil || b.aclFn == nil {
		return errors.New("connector not configured: call ConfigureAuth first")
	}
	if _, err := config.ResolvePresenceTopics(b.opt.PresenceTopics, b.opt.ProtocolMode, b.cluster.Load() != nil); err != nil {
		return err
	}
	b.subMu.Lock()
	if b.svr != nil {
		b.subMu.Unlock()
		return nil
	}

	svr := mqtt.New(&mqtt.Options{
		InlineClient:           true,
		SysTopicResendInterval: 5,
		Logger:                 slog.Default(),
	})
	b.svr = svr
	// Older releases wrote nanosecond epochs. A smaller unit here would make
	// every existing row look newer, so presence updates would never apply.
	b.presenceEpoch = time.Now().UnixNano()
	b.subCtx, b.subCancel = context.WithCancel(context.Background())
	b.closing = false
	b.conns = make(map[net.Conn]struct{})
	rt := b.cluster.Load()
	b.subMu.Unlock()

	if rt != nil {
		if err := svr.AddHook(&clusterAuthHook{b: b, auth: authHook{authzFn: b.authzFn, aclFn: b.aclFn}, rt: rt}, nil); err != nil {
			_ = b.Shutdown()
			return fmt.Errorf("add auth hook: %w", err)
		}
		if err := svr.AddHook(&clusterPresenceHook{b: b, rt: rt}, nil); err != nil {
			_ = b.Shutdown()
			return fmt.Errorf("add presence hook: %w", err)
		}
		if err := svr.AddHook(&clusterPublishHook{b: b, rt: rt}, nil); err != nil {
			_ = b.Shutdown()
			return fmt.Errorf("add publish hook: %w", err)
		}
	} else {
		if err := svr.AddHook(&authHook{authzFn: b.authzFn, aclFn: b.aclFn}, nil); err != nil {
			_ = b.Shutdown()
			return fmt.Errorf("add auth hook: %w", err)
		}
		if err := svr.AddHook(&presenceHook{b: b}, nil); err != nil {
			_ = b.Shutdown()
			return fmt.Errorf("add presence hook: %w", err)
		}
		if err := svr.AddHook(&publishHook{b: b}, nil); err != nil {
			_ = b.Shutdown()
			return fmt.Errorf("add publish hook: %w", err)
		}
	}
	if err := b.addStorageHook(svr); err != nil {
		_ = b.Shutdown()
		return err
	}
	// Serve restores storage and starts the broker loop. Listeners are added in Start.
	if err := svr.Serve(); err != nil {
		_ = b.Shutdown()
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

func (b *Broker) Start(ctx context.Context) error {
	svr := b.server()
	if svr == nil {
		if err := b.Prepare(ctx); err != nil {
			return err
		}
		svr = b.server()
	}

	if err := b.addListeners(svr); err != nil {
		_ = b.Shutdown()
		return err
	}
	rt := b.cluster.Load()
	svr.Listeners.ServeAll(func(listener string, conn net.Conn) error {
		b.subMu.Lock()
		if b.closing {
			b.subMu.Unlock()
			return conn.Close()
		}
		b.conns[conn] = struct{}{}
		b.connWG.Add(1)
		b.subMu.Unlock()

		defer func() {
			if rt != nil {
				rt.onConnClosed(conn)
			}
			b.subMu.Lock()
			delete(b.conns, conn)
			b.subMu.Unlock()
			b.connWG.Done()
		}()
		return svr.EstablishConnection(listener, conn)
	})
	return nil
}

func (b *Broker) addStorageHook(svr *mqtt.Server) error {
	st := b.opt.Storage
	switch {
	case st.Type == "file" && st.FilePath != "":
		if err := svr.AddHook(new(badger.Hook), &badger.Options{Path: st.FilePath}); err != nil {
			return fmt.Errorf("add badger storage hook: %w", err)
		}
		slog.Info("add storage badger hook", "path", st.FilePath)
	case st.Type == "redis":
		pre := "mqtt:"
		if st.Redis.KeyPrefix != "" {
			pre = strings.TrimSpace(st.Redis.KeyPrefix)
		}
		err := svr.AddHook(new(redis.Hook), &redis.Options{
			HPrefix: pre,
			Options: &redisv9.Options{
				Addr:     st.Redis.Addr,
				Password: st.Redis.Password,
				DB:       st.Redis.DB,
			},
		})
		if err != nil {
			return fmt.Errorf("add redis storage hook: %w", err)
		}
		slog.Info("add storage redis hook", "prefix", pre, "addr", st.Redis.Addr)
	}
	return nil
}

func (b *Broker) addListeners(svr *mqtt.Server) error {
	if b.opt.TcpPort > 0 {
		tcp := listeners.NewTCP("tio-tcp", fmt.Sprintf(":%d", b.opt.TcpPort), nil)
		if err := svr.AddListener(tcp); err != nil {
			return fmt.Errorf("add tcp listener: %w", err)
		}
	}

	if b.opt.TcpSslPort > 0 && b.opt.KeyFile != "" && b.opt.CertFile != "" {
		cert, err := readCert(b.opt.KeyFile, b.opt.CertFile)
		if err != nil {
			return fmt.Errorf("load tcp-ssl cert: %w", err)
		}
		tlsCfg, err := b.buildTLSConfig(cert)
		if err != nil {
			return fmt.Errorf("load tcp-ssl client ca: %w", err)
		}
		tcpSsl := listeners.NewTCP("tio-tcp-ssl", fmt.Sprintf(":%d", b.opt.TcpSslPort), &listeners.Config{
			TLSConfig: tlsCfg,
		})
		if err := svr.AddListener(tcpSsl); err != nil {
			return fmt.Errorf("add tcp-ssl listener: %w", err)
		}
	}

	if b.opt.WsPort > 0 {
		ws := listeners.NewWebsocket("tio-ws", fmt.Sprintf(":%d", b.opt.WsPort), nil)
		if err := svr.AddListener(ws); err != nil {
			return fmt.Errorf("add ws listener: %w", err)
		}
	}

	if b.opt.WssPort > 0 && b.opt.KeyFile != "" && b.opt.CertFile != "" {
		cert, err := readCert(b.opt.KeyFile, b.opt.CertFile)
		if err != nil {
			return fmt.Errorf("load wss cert: %w", err)
		}
		tlsCfg, err := b.buildTLSConfig(cert)
		if err != nil {
			return fmt.Errorf("load wss client ca: %w", err)
		}
		wss := listeners.NewWebsocket("tio-wss", fmt.Sprintf(":%d", b.opt.WssPort), &listeners.Config{
			TLSConfig: tlsCfg,
		})
		if err := svr.AddListener(wss); err != nil {
			return fmt.Errorf("add wss listener: %w", err)
		}
	}

	return nil
}

func (b *Broker) buildTLSConfig(cert tls.Certificate) (*tls.Config, error) {
	if b.opt.RequireClientCert && b.opt.ClientCAFile == "" {
		return nil, errors.New("requireClientCert requires clientCaFile")
	}
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	if b.opt.ClientCAFile != "" {
		pool, err := readCACertPool(b.opt.ClientCAFile)
		if err != nil {
			return nil, err
		}
		tlsCfg.ClientCAs = pool
		tlsCfg.ClientAuth = tls.VerifyClientCertIfGiven
		if b.opt.RequireClientCert {
			tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
		}
	}
	return tlsCfg, nil
}

func readCert(keyFile, certFile string) (tls.Certificate, error) {
	keyBytes, err := os.ReadFile(keyFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("read key file %q: %w", keyFile, err)
	}
	certBytes, err := os.ReadFile(certFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("read cert file %q: %w", certFile, err)
	}
	cert, err := tls.X509KeyPair(certBytes, keyBytes)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("parse cert/key pair: %w", err)
	}
	return cert, nil
}

func readCACertPool(caFile string) (*x509.CertPool, error) {
	caBytes, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read ca file %q: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBytes) {
		return nil, fmt.Errorf("no certificates parsed from %q", caFile)
	}
	return pool, nil
}

func (b *Broker) server() *mqtt.Server {
	b.subMu.RLock()
	defer b.subMu.RUnlock()
	return b.svr
}

func (b *Broker) Publish(topic string, payload []byte) error {
	svr := b.server()
	if svr == nil {
		return errors.New("broker not started")
	}
	return svr.Publish(topic, payload, false, 0)
}

func (b *Broker) PublishReliable(topic string, payload []byte) error {
	svr := b.server()
	if svr == nil {
		return errors.New("broker not started")
	}
	return svr.Publish(topic, payload, false, 1)
}

func (m RetainedMeta) toPacketProperties(now int64) packets.Properties {
	props := packets.Properties{
		PayloadFormatFlag: m.PayloadFormatFlag,
		PayloadFormat:     m.PayloadFormat,
		ContentType:       m.ContentType,
		ResponseTopic:     m.ResponseTopic,
	}
	if len(m.CorrelationData) > 0 {
		props.CorrelationData = bytes.Clone(m.CorrelationData)
	}
	if len(m.UserProperties) > 0 {
		props.User = make([]packets.UserProperty, len(m.UserProperties))
		for i, u := range m.UserProperties {
			props.User[i] = packets.UserProperty{Key: u.Key, Val: u.Val}
		}
	}
	if m.ExpiresAtUnix > now {
		props.MessageExpiryInterval = uint32(m.ExpiresAtUnix - now)
	}
	return props
}

func (m RetainedMeta) hasMQTT5Metadata() bool {
	return m.PayloadFormatFlag ||
		m.ContentType != "" ||
		m.ResponseTopic != "" ||
		len(m.CorrelationData) > 0 ||
		len(m.UserProperties) > 0 ||
		m.ExpiresAtUnix > 0
}

func (b *Broker) PublishRetained(topic string, payload []byte) error {
	svr := b.server()
	if svr == nil {
		return errors.New("broker not started")
	}
	return svr.Publish(topic, payload, true, 1)
}

// PublishRetainedWithMeta stores a retained packet with full transferable
// MQTT 5 metadata/expiry in the local index and dispatches a live publish once
// to current subscribers with remaining MessageExpiryInterval, MQTT 5 RAP, and
// subscriber QoS capping. Expired messages are deleted instead of stored/sent.
func (b *Broker) PublishRetainedWithMeta(topic string, payload []byte, meta RetainedMeta) error {
	svr := b.server()
	if svr == nil {
		return errors.New("broker not started")
	}
	if !meta.hasMQTT5Metadata() && b.cluster.Load() == nil {
		return svr.Publish(topic, payload, true, meta.Qos)
	}
	now := time.Now().Unix()
	if meta.ExpiresAtUnix > 0 && meta.ExpiresAtUnix <= now {
		return b.SetLocalRetainedOnlyWithMeta(topic, nil, RetainedMeta{})
	}
	created := meta.CreatedUnix
	if created <= 0 {
		created = now
	}
	props := meta.toPacketProperties(now)
	retainPk := packets.Packet{
		FixedHeader: packets.FixedHeader{
			Type:   packets.Publish,
			Qos:    meta.Qos,
			Retain: true,
		},
		TopicName:  topic,
		Payload:    bytes.Clone(payload),
		Properties: props,
		Created:    created,
		Expiry:     meta.ExpiresAtUnix,
	}
	svr.Topics.RetainMessage(retainPk.Copy(false))
	atomic.StoreInt64(&svr.Info.Retained, int64(svr.Topics.Retained.Len()))

	// Dispatch live publish to current subscribers.
	// Set Created=now so comqtt's PublishToSubscribers (which computes
	// pk.Expiry = pk.Created + pk.Properties.MessageExpiryInterval) lands on
	// the exact absolute ExpiresAtUnix without double-subtracting elapsed time.
	livePk := retainPk
	livePk.Created = now
	svr.PublishToSubscribers(livePk, true)
	return nil
}

// SetLocalRetainedOnlyWithMeta updates or deletes the local comqtt retained
// index preserving transferable MQTT 5 properties and absolute expiry without
// re-publishing a live message. Expired messages delete any stale entry.
func (b *Broker) SetLocalRetainedOnlyWithMeta(topic string, payload []byte, meta RetainedMeta) error {
	svr := b.server()
	if svr == nil {
		return errors.New("broker not started")
	}
	now := time.Now().Unix()
	if len(payload) > 0 && meta.ExpiresAtUnix > 0 && meta.ExpiresAtUnix <= now {
		payload = nil
		meta = RetainedMeta{}
	}
	created := meta.CreatedUnix
	if created <= 0 {
		created = now
	}
	pk := packets.Packet{
		FixedHeader: packets.FixedHeader{
			Type:   packets.Publish,
			Qos:    meta.Qos,
			Retain: true,
		},
		TopicName:  topic,
		Payload:    bytes.Clone(payload),
		Properties: meta.toPacketProperties(now),
		Created:    created,
		Expiry:     meta.ExpiresAtUnix,
	}
	svr.Topics.RetainMessage(pk)
	atomic.StoreInt64(&svr.Info.Retained, int64(svr.Topics.Retained.Len()))
	return nil
}

type msg struct {
	topic   string
	payload []byte
}

func (m *msg) Topic() string   { return m.topic }
func (m *msg) Payload() []byte { return m.payload }

func (b *Broker) Subscribe(ctx context.Context, topic string, cb func(connector.Message)) error {
	b.subMu.RLock()
	svr := b.svr
	subCtx := b.subCtx
	closing := b.closing
	b.subMu.RUnlock()
	if svr == nil || closing {
		return errors.New("broker not started")
	}
	subId := int(b.subId.Add(1))
	if err := svr.Subscribe(topic, subId, func(cl *mqtt.Client, sub packets.Subscription, pk packets.Packet) {
		cb(&msg{topic: pk.TopicName, payload: pk.Payload})
	}); err != nil {
		return err
	}
	b.subWG.Add(1)
	go func() {
		defer b.subWG.Done()
		select {
		case <-ctx.Done():
		case <-subCtx.Done():
			return
		}
		b.subMu.RLock()
		defer b.subMu.RUnlock()
		if b.closing || b.svr == nil {
			return
		}
		_ = b.svr.Unsubscribe(topic, subId)
	}()
	return nil
}

// QueueSubscribe degenerates to Subscribe: with a single node there is only one
// consumer, so queue-group semantics are equivalent.
func (b *Broker) QueueSubscribe(ctx context.Context, topic, queue string, cb func(connector.Message)) error {
	return b.Subscribe(ctx, topic, cb)
}

// IsConnected reports true if any live client has thingId as its authenticated
// principal (username). Several clients may share a username and a closed client
// can remain in svr.Clients briefly, so every match is checked for liveness.
func (b *Broker) IsConnected(thingId string) (bool, error) {
	return b.anyLiveClient(thingId), nil
}

// anyLiveClient reports whether any non-closed live client has thingId as its
// authenticated principal (username).
func (b *Broker) anyLiveClient(thingId string) bool {
	ids := b.liveClientIDs(thingId)
	if len(ids) == 0 {
		return false
	}
	svr := b.server()
	if svr == nil {
		return false
	}
	for _, cid := range ids {
		if cl, ok := svr.Clients.Get(cid); ok && !cl.Closed() {
			return true
		}
	}
	return false
}

// anyTrackedClient reports whether any session for thingId is still registered
// in liveByUser (used by presenceHook.OnDisconnect to emit a single offline
// event only when the last session finishes disconnecting).
func (b *Broker) anyTrackedClient(thingId string) bool {
	b.liveMu.Lock()
	defer b.liveMu.Unlock()
	return len(b.liveByUser[thingId]) > 0
}

// HasLiveSession reports whether the exact physical session seq is still open.
// Returns false when no ClusterExtension is attached.
func (b *Broker) HasLiveSession(seq uint64) bool {
	rt := b.cluster.Load()
	if rt == nil {
		return false
	}
	return rt.hasLiveSession(seq)
}

// CloseSessionWithTakeover stops the exact physical session seq with
// packets.ErrSessionTakenOver so it will not emit a disconnect event.
func (b *Broker) CloseSessionWithTakeover(seq uint64) bool {
	return b.CloseSession(seq, packets.ErrSessionTakenOver)
}

// CloseSession stops the exact physical session seq with the given cause.
func (b *Broker) CloseSession(seq uint64, reason error) bool {
	rt := b.cluster.Load()
	if rt == nil {
		return false
	}
	return rt.closeSession(seq, reason)
}

func (b *Broker) markLive(clientID, username string) {
	b.liveMu.Lock()
	defer b.liveMu.Unlock()
	if b.liveByClient == nil {
		b.liveByClient = make(map[string]string)
		b.liveByUser = make(map[string]map[string]struct{})
	}
	if old, ok := b.liveByClient[clientID]; ok {
		if old == username {
			return
		}
		b.removeLiveLocked(clientID, old)
	}
	b.liveByClient[clientID] = username
	if b.liveByUser[username] == nil {
		b.liveByUser[username] = make(map[string]struct{})
	}
	b.liveByUser[username][clientID] = struct{}{}
}

func (b *Broker) markOffline(clientID string) {
	b.liveMu.Lock()
	defer b.liveMu.Unlock()
	if username, ok := b.liveByClient[clientID]; ok {
		b.removeLiveLocked(clientID, username)
	}
}

func (b *Broker) removeLiveLocked(clientID, username string) {
	delete(b.liveByClient, clientID)
	set := b.liveByUser[username]
	if set == nil {
		return
	}
	delete(set, clientID)
	if len(set) == 0 {
		delete(b.liveByUser, username)
	}
}

func (b *Broker) liveClientIDs(thingId string) []string {
	b.liveMu.Lock()
	defer b.liveMu.Unlock()
	set := b.liveByUser[thingId]
	if len(set) == 0 {
		return nil
	}
	ids := make([]string, 0, len(set))
	for cid := range set {
		ids = append(ids, cid)
	}
	return ids
}

func (b *Broker) ClientInfo(thingId string) (connector.ClientInfo, error) {
	if c, ok := b.clients.Load(thingId); ok {
		ci := c.(connector.ClientInfo)
		ci.Connected = b.anyLiveClient(thingId)
		return ci, nil
	}
	return connector.ClientInfo{ClientId: thingId}, fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingId)
}

func (b *Broker) AllClientInfo() ([]connector.ClientInfo, error) {
	clients := make([]connector.ClientInfo, 0)
	b.clients.Range(func(_, value any) bool {
		ci := value.(connector.ClientInfo)
		ci.Connected = b.anyLiveClient(ci.Username)
		clients = append(clients, ci)
		return true
	})
	return clients, nil
}

func (b *Broker) Close(thingId string) error {
	svr := b.server()
	if svr == nil {
		return fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingId)
	}
	var closed bool
	for _, cid := range b.liveClientIDs(thingId) {
		if cl, ok := svr.Clients.Get(cid); ok && !cl.Closed() {
			cl.Stop(errors.New("manual close"))
			closed = true
		}
	}
	if !closed {
		return fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingId)
	}
	return nil
}

// CloseAll closes the thing's connections but never errors when none match:
// REST kick allows repeated calls.
func (b *Broker) CloseAll(thingId string) error {
	svr := b.server()
	if svr == nil {
		return nil
	}
	for _, cid := range b.liveClientIDs(thingId) {
		if cl, ok := svr.Clients.Get(cid); ok {
			cl.Stop(errors.New("manual close"))
		}
	}
	return nil
}

// Shutdown closes the embedded comqtt server. It is idempotent.
func (b *Broker) Shutdown() error {
	b.subMu.Lock()
	if b.svr == nil || b.closing {
		b.subMu.Unlock()
		return nil
	}
	// Wake inline-subscription cleanup goroutines and stop them from touching
	// the storage hooks while svr.Close tears them down.
	b.closing = true
	if b.subCancel != nil {
		b.subCancel()
	}
	svr := b.svr
	conns := slices.Collect(maps.Keys(b.conns))
	b.subMu.Unlock()

	// Stop client connections directly so disconnect hooks persist offline presence
	// before comqtt closes storage, without blocking synchronously in
	// DisconnectClient -> WritePacket for up to 1.5*Keepalive on stalled half-open sockets.
	for _, cl := range svr.Clients.GetAll() {
		if !cl.Net.Inline && !cl.Closed() {
			cl.Stop(packets.ErrServerShuttingDown)
		}
	}
	for _, conn := range conns {
		_ = conn.Close() // also unblock connections still waiting for CONNECT
	}
	b.connWG.Wait()

	err := svr.Close()
	if rt := b.cluster.Load(); rt != nil {
		rt.reset()
	}

	b.subMu.Lock()
	b.svr = nil
	b.subMu.Unlock()
	b.clientsSnapMu.Lock()
	b.clientsSnap = nil
	b.clientsSnapAt = time.Time{}
	b.clientsSnapMu.Unlock()
	b.subWG.Wait()
	return err
}

func (b *Broker) Remove(thingId string) error {
	if err := b.Close(thingId); err != nil && !errors.Is(err, connector.ErrConnectionNotFound) {
		return err
	}
	if b.PresenceTopicsPolicy() == config.PresenceTopicsLegacy {
		go func() {
			// wait for the thing connection to close
			time.Sleep(time.Second)
			_ = b.PublishRetained(connector.TopicPresence(thingId), nil)
		}()
	}
	return nil
}

func (b *Broker) OnLocalPresence(h connector.PresenceHandler) {
	b.presenceMu.Lock()
	defer b.presenceMu.Unlock()
	b.presenceHandlers = append(b.presenceHandlers, h)
}

// EmitPresenceEventOnly emits presence to local handlers (DB), the NATS bridge
// (tio.{id}.presence), and — only when presenceTopics is "event" — the local
// non-retained MQTT topic tio/{id}/presence. It never publishes MQTT retained
// presence.
func (b *Broker) EmitPresenceEventOnly(ci connector.ClientInfo) {
	b.publishPresence(ci, false)
}

// MarshalPresenceEvent encodes ci into the external presence payload using the
// broker's configured codec (JSON or CBOR), preserving the exact external field
// schema with no cluster-internal metadata.
func (b *Broker) MarshalPresenceEvent(ci connector.ClientInfo) ([]byte, connector.PresenceEvent, error) {
	evt := connector.PresenceEvent{
		ThingId:          ci.Username,
		ClientId:         ci.ClientId,
		RemoteAddr:       ci.RemoteAddr,
		DisconnectReason: ci.DisconnectReason,
	}
	var ts *time.Time
	if ci.Connected {
		evt.EventType = connector.EventConnected
		ts = ci.ConnectedAt
	} else {
		evt.EventType = connector.EventDisconnected
		ts = ci.DisconnectedAt
	}
	if ts != nil {
		evt.Timestamp = ts.UnixMilli()
		evt.TimestampUs = ts.UnixMicro()
	}
	if b.codec == nil {
		return nil, evt, nil
	}
	payload, err := b.codec.Marshal(evt)
	if err != nil {
		return nil, evt, err
	}
	return payload, evt, nil
}

// PublishLocalSimplePresence publishes a non-retained presence event on
// tio/{thingId}/presence locally when presenceTopics is configured as "event".
func (b *Broker) PublishLocalSimplePresence(thingId string, payload []byte) {
	if b.PresenceTopicsPolicy() != config.PresenceTopicsEvent {
		return
	}
	if svr := b.server(); svr != nil {
		if err := svr.Publish(connector.TopicSimplePresence(thingId), payload, false, 1); err != nil {
			slog.Error("publish simple presence event", "thingId", thingId, "error", err)
		}
	}
}

// publishPresence records the client's presence in the local cache and emits
// the presence event to MQTT, local handlers and (if enabled) the bridge.
func (b *Broker) publishPresence(ci connector.ClientInfo, publishRetained bool) {
	if !isPublishPresent(ci.Username) {
		return
	}
	if ci.PresenceEpoch == 0 {
		ci.PresenceEpoch = b.presenceEpoch
	}
	if ci.PresenceRevision == 0 {
		ci.PresenceRevision = b.presenceRevision.Add(1)
	}
	b.clients.Store(ci.Username, ci)

	payload, evt, err := b.MarshalPresenceEvent(ci)
	if err != nil {
		slog.Error("marshal presence event", "thingId", ci.Username, "error", err)
		return
	}

	if svr := b.server(); svr != nil {
		switch b.PresenceTopicsPolicy() {
		case config.PresenceTopicsLegacy:
			if publishRetained {
				if err := svr.Publish(connector.TopicPresence(ci.Username), payload, true, 1); err != nil {
					slog.Error("publish retained presence", "thingId", ci.Username, "error", err)
				}
			}
			if err := svr.Publish(connector.TopicPresenceEvent(ci.Username), payload, false, 1); err != nil {
				slog.Error("publish presence event", "thingId", ci.Username, "error", err)
			}
		case config.PresenceTopicsEvent:
			if err := svr.Publish(connector.TopicSimplePresence(ci.Username), payload, false, 1); err != nil {
				slog.Error("publish simple presence event", "thingId", ci.Username, "error", err)
			}
		case config.PresenceTopicsDisabled:
			// MQTT presence topics disabled; northbound consumers use NATS / HTTP API.
		}
	}

	b.presenceMu.Lock()
	handlers := append([]connector.PresenceHandler(nil), b.presenceHandlers...)
	b.presenceMu.Unlock()
	// Local handlers key state by thing id (username). The MQTT client id stays
	// on PresenceEvent for NATS/MQTT consumers.
	handlerInfo := ci
	handlerInfo.ClientId = ci.Username
	for _, h := range handlers {
		h(handlerInfo)
	}

	if b.bridge != nil {
		b.bridge.ForwardPresence(evt, payload)
	}
}

func (b *Broker) StatsInfo() *system.Info {
	svr := b.server()
	if svr == nil {
		return nil
	}
	return svr.Info
}

// ClientSummary is the per-client view used by the monitoring page. It avoids
// copying the client's subscription set for list queries.
type ClientSummary struct {
	ClientID        string    `json:"clientId"`
	ThingID         string    `json:"thingId"`
	Remote          string    `json:"remote"`
	Listener        string    `json:"listener"`
	ProtocolVersion byte      `json:"protocolVersion"`
	Clean           bool      `json:"clean"`
	Connected       bool      `json:"connected"`
	Keepalive       uint16    `json:"keepalive"`
	ConnectedAt     time.Time `json:"connectedAt"`
	Subscriptions   int       `json:"subscriptions"`
	Inflight        int       `json:"inflight"`
	BytesIn         int64     `json:"bytesIn"`
	BytesOut        int64     `json:"bytesOut"`
}

type ClientPage struct {
	Page     int             `json:"page"`
	PageSize int             `json:"pageSize"`
	Total    int             `json:"total"`
	Items    []ClientSummary `json:"items"`
}

type ClientSubscription struct {
	Filter            string   `json:"filter"`
	QoS               byte     `json:"qos"`
	ShareName         []string `json:"shareName,omitempty"`
	NoLocal           bool     `json:"noLocal"`
	RetainAsPublished bool     `json:"retainAsPublished"`
}

type ClientDetail struct {
	ClientSummary
	SubscriptionList []ClientSubscription `json:"subscriptionList"`
}

func (b *Broker) clientsSnapshot() []ClientSummary {
	svr := b.server()
	if svr == nil {
		return nil
	}
	b.clientsSnapMu.Lock()
	defer b.clientsSnapMu.Unlock()
	if b.clientsSnapTTL > 0 && b.clientsSnap != nil && time.Since(b.clientsSnapAt) < b.clientsSnapTTL {
		return b.clientsSnap
	}
	all := svr.Clients.GetAll()
	snap := make([]ClientSummary, 0, len(all))
	for _, c := range all {
		if c.Net.Inline {
			continue // broker-internal client, not a device
		}
		snap = append(snap, b.clientSummary(c))
	}
	sort.Slice(snap, func(i, j int) bool { return snap[i].ClientID < snap[j].ClientID })
	b.clientsSnap = snap
	b.clientsSnapAt = time.Now()
	return snap
}

// ClientsPage filters, sorts and pages clients in memory, including offline
// persistent sessions. The list marks each row with Connected.
func (b *Broker) ClientsPage(page, pageSize int, query string) ClientPage {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}
	snap := b.clientsSnapshot()
	if len(snap) == 0 {
		return ClientPage{Page: page, PageSize: pageSize, Items: []ClientSummary{}}
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var items []ClientSummary
	if q == "" {
		items = snap
	} else {
		items = make([]ClientSummary, 0)
		for _, s := range snap {
			if strings.Contains(strings.ToLower(s.ClientID), q) ||
				strings.Contains(strings.ToLower(s.ThingID), q) {
				items = append(items, s)
			}
		}
	}
	total := len(items)
	start := (page - 1) * pageSize
	if start > total {
		start = total
	}
	end := min(start+pageSize, total)
	paged := make([]ClientSummary, end-start)
	copy(paged, items[start:end])
	return ClientPage{Page: page, PageSize: pageSize, Total: total, Items: paged}
}

func (b *Broker) ClientDetail(id string) (ClientDetail, bool) {
	svr := b.server()
	if svr == nil {
		return ClientDetail{}, false
	}
	c, ok := svr.Clients.Get(id)
	if !ok || c.Net.Inline {
		return ClientDetail{}, false
	}
	d := ClientDetail{ClientSummary: b.clientSummary(c)}
	if c.State.Subscriptions != nil {
		for _, sub := range c.State.Subscriptions.GetAll() {
			d.SubscriptionList = append(d.SubscriptionList, ClientSubscription{
				Filter:            sub.Filter,
				QoS:               sub.Qos,
				ShareName:         sub.ShareName,
				NoLocal:           sub.NoLocal,
				RetainAsPublished: sub.RetainAsPublished,
			})
		}
	}
	sort.Slice(d.SubscriptionList, func(i, j int) bool {
		return d.SubscriptionList[i].Filter < d.SubscriptionList[j].Filter
	})
	return d, true
}

func (b *Broker) clientSummary(c *mqtt.Client) ClientSummary {
	c.RLock()
	defer c.RUnlock()
	s := ClientSummary{
		ClientID:        c.ID,
		ThingID:         string(c.Properties.Username),
		Remote:          c.Net.Remote,
		Listener:        c.Net.Listener,
		ProtocolVersion: c.Properties.ProtocolVersion,
		Clean:           c.Properties.Clean,
		Connected:       !c.Closed(),
		Keepalive:       c.State.Keepalive,
		ConnectedAt:     c.ConnectedAt,
		BytesIn:         c.BytesRecv(),
		BytesOut:        c.BytesSent(),
	}
	if c.State.Subscriptions != nil {
		s.Subscriptions = c.State.Subscriptions.Len()
	}
	if c.State.Inflight != nil {
		s.Inflight = c.State.Inflight.Len()
	}
	return s
}
