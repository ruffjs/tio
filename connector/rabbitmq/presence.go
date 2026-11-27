package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"ruff.io/tio/connector"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	eventExchange = "amq.rabbitmq.event"
	eventCreated  = "connection.created"
	eventClosed   = "connection.closed"
)

type session struct {
	Name        string
	ClientID    string
	RemoteAddr  string
	Node        string
	ConnectedAt time.Time
	SeenAt      time.Time
	Misses      int
}

type presenceRecord struct {
	ThingID        string
	ClientID       string
	RemoteAddr     string
	Connected      bool
	ConnectedAt    time.Time
	DisconnectedAt time.Time
	Epoch          int64
	Revision       uint64
	Sessions       map[string]*session
}

type pendingDisconnect struct {
	timer *time.Timer
	gen   uint64
	ts    time.Time
}

type presence struct {
	mu       sync.Mutex
	records  map[string]*presenceRecord
	handler  connector.PresenceHandler
	grace    time.Duration
	emit     func([]connector.ClientInfo)
	pending  map[string]*pendingDisconnect
	gen      uint64
	epoch    int64
	revision uint64
}

func newPresence(grace time.Duration) *presence {
	return &presence{
		records: make(map[string]*presenceRecord),
		grace:   grace,
		pending: make(map[string]*pendingDisconnect),
		epoch:   time.Now().UnixNano(),
	}
}

// nextRevision gives connection status writes an ordering that survives a
// process restart. Timestamps alone reject replayed connections whose
// connected_at predates a stored disconnect.
func (p *presence) nextRevision() (int64, uint64) {
	p.revision++
	return p.epoch, p.revision
}

func (p *presence) setHandler(h connector.PresenceHandler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handler = h
}

func (p *presence) connected(thingID string, s *session) connector.ClientInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec := p.record(thingID)
	if rec.Sessions == nil {
		rec.Sessions = make(map[string]*session)
	}
	rec.Sessions[s.Name] = s
	if pd := p.pending[thingID]; pd != nil {
		pd.timer.Stop()
		delete(p.pending, thingID)
	}
	if rec.Connected {
		return connector.ClientInfo{}
	}
	rec.Connected = true
	rec.ConnectedAt = s.ConnectedAt
	rec.ClientID = s.ClientID
	rec.RemoteAddr = s.RemoteAddr
	rec.Epoch, rec.Revision = p.nextRevision()
	connectedAt := rec.ConnectedAt
	return connector.ClientInfo{
		ClientId:         rec.ClientID,
		Username:         thingID,
		Connected:        true,
		ConnectedAt:      &connectedAt,
		RemoteAddr:       rec.RemoteAddr,
		PresenceEpoch:    rec.Epoch,
		PresenceRevision: rec.Revision,
	}
}

func (p *presence) disconnected(thingID, name, reason string, ts time.Time) (connector.ClientInfo, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.records[thingID]
	if !ok || !rec.Connected {
		return connector.ClientInfo{}, false
	}
	delete(rec.Sessions, name)
	if len(rec.Sessions) > 0 {
		return connector.ClientInfo{}, false
	}
	if p.grace > 0 {
		if p.pending[thingID] != nil {
			return connector.ClientInfo{}, false
		}
		p.gen++
		gen := p.gen
		p.pending[thingID] = &pendingDisconnect{gen: gen, ts: ts}
		p.pending[thingID].timer = time.AfterFunc(p.grace, func() {
			p.finishDisconnect(thingID, gen, reason)
		})
		return connector.ClientInfo{}, false
	}
	ci := p.markDisconnected(rec, thingID, ts, reason)
	return ci, true
}

// finishDisconnect emits the disconnect only if no new session arrived during
// the grace period. A quick reconnect is a takeover, not an offline event.
func (p *presence) finishDisconnect(thingID string, gen uint64, reason string) {
	p.mu.Lock()
	pd := p.pending[thingID]
	if pd == nil || pd.gen != gen {
		p.mu.Unlock()
		return
	}
	delete(p.pending, thingID)
	rec := p.records[thingID]
	if rec == nil || !rec.Connected || len(rec.Sessions) > 0 {
		p.mu.Unlock()
		return
	}
	ci := p.markDisconnected(rec, thingID, pd.ts, reason)
	p.mu.Unlock()
	if p.emit != nil && ci.Username != "" {
		p.emit([]connector.ClientInfo{ci})
	}
}

func (p *presence) markDisconnected(rec *presenceRecord, thingID string, ts time.Time, reason string) connector.ClientInfo {
	rec.Connected = false
	rec.DisconnectedAt = ts
	rec.ClientID = thingID
	rec.Epoch, rec.Revision = p.nextRevision()
	disconnectedAt := ts
	return connector.ClientInfo{
		ClientId:         rec.ClientID,
		Username:         thingID,
		Connected:        false,
		DisconnectedAt:   &disconnectedAt,
		RemoteAddr:       rec.RemoteAddr,
		DisconnectReason: reason,
		PresenceEpoch:    rec.Epoch,
		PresenceRevision: rec.Revision,
	}
}

func (p *presence) record(thingID string) *presenceRecord {
	rec, ok := p.records[thingID]
	if !ok {
		rec = &presenceRecord{ThingID: thingID, Sessions: make(map[string]*session)}
		p.records[thingID] = rec
	}
	return rec
}

func (p *presence) get(thingID string) (connector.ClientInfo, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.records[thingID]
	if !ok {
		return connector.ClientInfo{}, false
	}
	ci := connector.ClientInfo{
		ClientId:         rec.ClientID,
		Username:         rec.ThingID,
		Connected:        rec.Connected,
		RemoteAddr:       rec.RemoteAddr,
		DisconnectReason: "",
		PresenceEpoch:    rec.Epoch,
		PresenceRevision: rec.Revision,
	}
	if rec.Connected {
		ts := rec.ConnectedAt
		ci.ConnectedAt = &ts
	} else {
		ts := rec.DisconnectedAt
		ci.DisconnectedAt = &ts
	}
	return ci, true
}

func (p *presence) all() []connector.ClientInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	result := make([]connector.ClientInfo, 0, len(p.records))
	for id := range p.records {
		rec := p.records[id]
		ci := connector.ClientInfo{ClientId: rec.ClientID, Username: rec.ThingID, Connected: rec.Connected, RemoteAddr: rec.RemoteAddr, PresenceEpoch: rec.Epoch, PresenceRevision: rec.Revision}
		if rec.Connected {
			ts := rec.ConnectedAt
			ci.ConnectedAt = &ts
		} else {
			ts := rec.DisconnectedAt
			ci.DisconnectedAt = &ts
		}
		result = append(result, ci)
	}
	return result
}

// applySnapshot reconciles the local index with a management API listing.
// Connections first seen after the snapshot started are kept: their create
// event is newer than the snapshot.
func (p *presence) applySnapshot(conns []mgmtConnection, snapshotStart, now time.Time) []connector.ClientInfo {
	p.mu.Lock()
	defer p.mu.Unlock()

	seen := make(map[string]map[string]bool)
	var events []connector.ClientInfo
	for _, c := range conns {
		thingID := c.User
		if thingID == "" || strings.HasPrefix(thingID, "$") {
			continue
		}
		if seen[thingID] == nil {
			seen[thingID] = make(map[string]bool)
		}
		seen[thingID][c.Name] = true
		rec := p.record(thingID)
		if rec.Sessions == nil {
			rec.Sessions = make(map[string]*session)
		}
		if _, ok := rec.Sessions[c.Name]; ok {
			continue
		}
		s := &session{
			Name:        c.Name,
			ClientID:    clientIDOf(c.ClientProperties),
			RemoteAddr:  joinHostPort(c.PeerHost, c.PeerPort),
			Node:        c.Node,
			ConnectedAt: time.UnixMilli(c.ConnectedAt),
			SeenAt:      snapshotStart,
		}
		rec.Sessions[c.Name] = s
		if !rec.Connected {
			rec.Connected = true
			rec.ConnectedAt = s.ConnectedAt
			rec.ClientID = s.ClientID
			rec.RemoteAddr = s.RemoteAddr
			rec.Epoch, rec.Revision = p.nextRevision()
			ts := s.ConnectedAt
			events = append(events, connector.ClientInfo{
				ClientId: s.ClientID, Username: thingID, Connected: true, ConnectedAt: &ts, RemoteAddr: s.RemoteAddr,
				PresenceEpoch: rec.Epoch, PresenceRevision: rec.Revision,
			})
		}
	}

	for thingID, rec := range p.records {
		for name, s := range rec.Sessions {
			if seen[thingID][name] {
				s.Misses = 0
				continue
			}
			if s.SeenAt.After(snapshotStart) {
				continue
			}
			// The management snapshot lags live connections; require two
			// consecutive misses before dropping a session seen by events.
			s.Misses++
			if s.Misses < 2 {
				continue
			}
			delete(rec.Sessions, name)
		}
		if rec.Connected && len(rec.Sessions) == 0 {
			ts := snapshotStart
			ci := p.markDisconnected(rec, thingID, ts, "reconciled")
			events = append(events, ci)
		}
	}
	return events
}

// disconnectAll is used when the broker is unreachable: every device is
// offline from Tio's point of view until reconciliation says otherwise.
func (p *presence) disconnectAll(now time.Time, reason string) []connector.ClientInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pd := range p.pending {
		pd.timer.Stop()
	}
	p.pending = make(map[string]*pendingDisconnect)
	var events []connector.ClientInfo
	for thingID, rec := range p.records {
		if !rec.Connected {
			continue
		}
		rec.Sessions = make(map[string]*session)
		events = append(events, p.markDisconnected(rec, thingID, now, reason))
	}
	return events
}

func (p *presence) sessionsOf(thingID string) []*session {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.records[thingID]
	if !ok {
		return nil
	}
	result := make([]*session, 0, len(rec.Sessions))
	for _, s := range rec.Sessions {
		result = append(result, s)
	}
	return result
}

var clientIDRe = regexp.MustCompile(`\{client_id,longstr,<<"?([^">]*)">>`)

func mqttEvent(evt amqp.Delivery) (thingID, clientID, connName, remoteAddr, protocol string, ts time.Time, ok bool) {
	header := func(k string) string {
		if v, exists := evt.Headers[k]; exists {
			switch val := v.(type) {
			case string:
				return val
			case int32:
				return strconv.FormatInt(int64(val), 10)
			case int64:
				return strconv.FormatInt(val, 10)
			case bool:
				return strconv.FormatBool(val)
			}
		}
		return ""
	}
	protocol = header("protocol")
	if !strings.Contains(protocol, "MQTT") {
		return "", "", "", "", "", time.Time{}, false
	}
	thingID = header("user")
	connName = header("name")
	if thingID == "" || connName == "" || strings.HasPrefix(thingID, "$") {
		return "", "", "", "", "", time.Time{}, false
	}
	if props, exists := evt.Headers["client_properties"]; exists {
		clientID = parseClientID(props)
	}
	remoteAddr = parsePeerHost(header("peer_host"), header("peer_port"))
	if ms, exists := evt.Headers["timestamp_in_ms"]; exists {
		switch v := ms.(type) {
		case int64:
			ts = time.UnixMilli(v)
		case int32:
			ts = time.UnixMilli(int64(v))
		}
	}
	if ts.IsZero() {
		ts = time.Now()
	}
	return thingID, clientID, connName, remoteAddr, protocol, ts, true
}

func parseClientID(v any) string {
	switch props := v.(type) {
	case string:
		if m := clientIDRe.FindStringSubmatch(props); len(m) == 2 {
			return m[1]
		}
	case []any:
		for _, item := range props {
			if s, ok := item.(string); ok {
				if m := clientIDRe.FindStringSubmatch(s); len(m) == 2 {
					return m[1]
				}
			}
		}
	case []string:
		for _, s := range props {
			if m := clientIDRe.FindStringSubmatch(s); len(m) == 2 {
				return m[1]
			}
		}
	}
	return ""
}

// parsePeerHost decodes the Erlang address tuple RabbitMQ puts in event
// headers, e.g. {0,0,0,0,0,65535,49320,55041} for 192.168.215.1.
func parsePeerHost(host, port string) string {
	host = strings.TrimSpace(host)
	if !strings.HasPrefix(host, "{") {
		if host != "" && port != "" {
			return host + ":" + port
		}
		return host
	}
	parts := strings.Split(strings.Trim(host, "{}"), ",")
	if len(parts) != 8 {
		return host
	}
	nums := make([]int64, 8)
	for i, p := range parts {
		n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil {
			return host
		}
		nums[i] = n
	}
	v4 := nums[0] == 0 && nums[1] == 0 && nums[2] == 0 && nums[3] == 0 && nums[4] == 0 && nums[5] == 65535
	if v4 {
		ip := fmt.Sprintf("%d.%d.%d.%d", nums[6]>>8, nums[6]&255, nums[7]>>8, nums[7]&255)
		if port != "" {
			return ip + ":" + port
		}
		return ip
	}
	groups := make([]string, 8)
	for i, n := range nums {
		groups[i] = strconv.FormatInt(n, 16)
	}
	ip := strings.Join(groups, ":")
	if port != "" {
		return "[" + ip + "]:" + port
	}
	return ip
}

func joinHostPort(host string, port int) string {
	if host == "" {
		return ""
	}
	if port == 0 {
		return host
	}
	return fmt.Sprintf("%s:%d", host, port)
}

// consumeEvents keeps one exclusive queue per Tio instance bound to the
// broker event exchange. Events are a hint; reconciliation repairs gaps.
func (c *Connector) consumeEvents(ctx context.Context) error {
	conn, err := dialAMQP(c.cfg.AMQPURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()

	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		return fmt.Errorf("declare event queue: %w", err)
	}
	for _, key := range []string{eventCreated, eventClosed} {
		if err := ch.QueueBind(q.Name, key, eventExchange, false, nil); err != nil {
			return fmt.Errorf("bind %s: %w", key, err)
		}
	}
	deliveries, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume events: %w", err)
	}
	c.markEventReady()
	c.setEventConsumerUp(true)
	defer c.setEventConsumerUp(false)
	c.triggerReconcile()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d, ok := <-deliveries:
			if !ok {
				return errors.New("event consumer closed")
			}
			c.handlePresenceEvent(d)
		}
	}
}

func (c *Connector) handlePresenceEvent(d amqp.Delivery) {
	thingID, clientID, name, remoteAddr, _, ts, ok := mqttEvent(d)
	if !ok {
		return
	}
	var events []connector.ClientInfo
	switch d.RoutingKey {
	case eventCreated:
		ci := c.pres.connected(thingID, &session{
			Name: name, ClientID: clientID, RemoteAddr: remoteAddr, ConnectedAt: ts, SeenAt: time.Now(),
		})
		if ci.Username != "" {
			events = append(events, ci)
		}
	case eventClosed:
		ci, changed := c.pres.disconnected(thingID, name, "connection closed", ts)
		if changed {
			events = append(events, ci)
		}
	}
	c.emitPresence(events)
}

func (c *Connector) emitPresence(events []connector.ClientInfo) {
	for _, ci := range events {
		slog.Debug("RabbitMQ presence", "thingId", ci.Username, "connected", ci.Connected)
		if c.deviceCodec != nil {
			ts := time.Now()
			if ci.Connected && ci.ConnectedAt != nil {
				ts = *ci.ConnectedAt
			} else if ci.DisconnectedAt != nil {
				ts = *ci.DisconnectedAt
			}
			eventType := connector.EventDisconnected
			if ci.Connected {
				eventType = connector.EventConnected
			}
			payload, err := c.deviceCodec.Marshal(connector.PresenceEvent{
				Timestamp:   ts.UnixMilli(),
				TimestampUs: ts.UnixMicro(),
				EventType:   eventType,
				ThingId:     ci.Username,
				ClientId:    ci.ClientId,
				RemoteAddr:  ci.RemoteAddr,
			})
			if err == nil {
				_ = c.PublishReliable(connector.TopicPresenceEvent(ci.Username), payload)
				_ = c.PublishRetained(connector.TopicPresence(ci.Username), payload)
			}
		}
		if h := c.pres.handler; h != nil {
			// conn_status is keyed by thing ID, not by the MQTT client ID.
			handlerInfo := ci
			handlerInfo.ClientId = ci.Username
			h(handlerInfo)
		}
	}
}

func (c *Connector) triggerReconcile() {
	select {
	case c.reconcileNow <- struct{}{}:
	default:
	}
}

func (c *Connector) setEventConsumerUp(up bool) {
	c.eventMu.Lock()
	c.eventUp = up
	if !up {
		c.eventDownAt = time.Now()
	}
	c.eventMu.Unlock()
}

func (c *Connector) reconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.ReconcileEvery())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.reconcileNow:
			c.reconcile(ctx)
		case <-ticker.C:
			c.reconcile(ctx)
		}
	}
}

func (c *Connector) reconcile(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	start := time.Now()
	conns, err := c.mgmt.Connections(ctx)
	if err != nil {
		c.reconcileFailures++
		c.eventMu.Lock()
		downSince := c.eventDownAt
		up := c.eventUp
		c.eventMu.Unlock()
		if !up && c.reconcileFailures >= c.cfg.ReconcileFailureLimit && !downSince.IsZero() && time.Since(downSince) > c.cfg.ReconcileEvery() {
			c.emitPresence(c.pres.disconnectAll(time.Now(), "broker unreachable"))
			c.reconcileFailures = 0
		}
		slog.Warn("RabbitMQ presence reconcile failed", "error", err)
		return
	}
	c.reconcileFailures = 0
	events := c.pres.applySnapshot(conns, start, time.Now())
	c.emitPresence(events)
}

func (c *Connector) AllClientInfo() ([]connector.ClientInfo, error) {
	return c.pres.all(), nil
}

func (c *Connector) ClientInfo(thingID string) (connector.ClientInfo, error) {
	ci, ok := c.pres.get(thingID)
	if !ok {
		return connector.ClientInfo{}, fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingID)
	}
	return ci, nil
}

func (c *Connector) IsConnected(thingID string) (bool, error) {
	ci, ok := c.pres.get(thingID)
	if !ok {
		return false, nil
	}
	return ci.Connected, nil
}

func (c *Connector) Close(thingID string) error {
	return c.CloseAll(thingID)
}

func (c *Connector) CloseAll(thingID string) error {
	sessions := c.pres.sessionsOf(thingID)
	if len(sessions) == 0 {
		return fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingID)
	}
	var errs error
	for _, s := range sessions {
		if err := c.mgmt.DeleteConnection(context.Background(), s.Name); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	return errs
}

func (c *Connector) Remove(thingID string) error {
	_ = c.CloseAll(thingID)
	c.pres.mu.Lock()
	delete(c.pres.records, thingID)
	c.pres.mu.Unlock()
	_ = c.PublishRetained(connector.TopicPresence(thingID), nil)
	return nil
}

func (c *Connector) OnLocalPresence(handler connector.PresenceHandler) {
	c.pres.setHandler(handler)
}

func (c *Connector) markEventReady() {
	c.eventReadyOnce.Do(func() { close(c.eventReady) })
}

func clientIDOf(props map[string]any) string {
	if v, ok := props["client_id"]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}
