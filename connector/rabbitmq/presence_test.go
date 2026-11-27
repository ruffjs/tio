package rabbitmq

import (
	"testing"
	"time"

	"ruff.io/tio/connector"
)

func TestPresenceReconnectKeepsNewerSession(t *testing.T) {
	p := newPresence(0)
	now := time.Now()

	// New connection on node B arrives before node A's close event.
	if ci := p.connected("d1", &session{Name: "A", ClientID: "d1", ConnectedAt: now, SeenAt: now}); !ci.Connected {
		t.Fatal("expected connected event for A")
	}
	if ci := p.connected("d1", &session{Name: "B", ConnectedAt: now, SeenAt: now}); ci.Connected {
		t.Fatal("second session must not emit another connected event")
	}
	if ci, changed := p.disconnected("d1", "A", "closed", now); changed {
		t.Fatalf("old session close must not disconnect, got %+v", ci)
	}
	if connected := connectedOf(p, "d1"); !connected {
		t.Fatal("device must stay connected while B is open")
	}
	if _, changed := p.disconnected("d1", "B", "closed", now); !changed {
		t.Fatal("closing the last session must emit disconnected")
	}
	if connected := connectedOf(p, "d1"); connected {
		t.Fatal("device must be disconnected")
	}
}

func TestPresenceSnapshotKeepsNewerEvents(t *testing.T) {
	p := newPresence(0)
	snapshotStart := time.Now().Add(-time.Second)
	now := time.Now()

	// The connection was created after the snapshot was taken.
	p.connected("d1", &session{Name: "new", ConnectedAt: now, SeenAt: now})
	events := p.applySnapshot(nil, snapshotStart, now.Add(time.Second))
	if len(events) != 0 {
		t.Fatalf("new connection must survive a stale snapshot: %+v", events)
	}
	if connected := connectedOf(p, "d1"); !connected {
		t.Fatal("device must still be connected")
	}
}

func TestPresenceSnapshotAddsAndRemoves(t *testing.T) {
	p := newPresence(0)
	now := time.Now()
	start := now.Add(-time.Second)

	p.connected("gone", &session{Name: "old", ConnectedAt: now.Add(-time.Minute), SeenAt: now.Add(-time.Minute)})
	conns := []mgmtConnection{{
		Name: "fresh", User: "d2", Protocol: "MQTT 3-1-1", PeerHost: "10.0.0.1", PeerPort: 1883,
		ConnectedAt: now.UnixMilli(), ClientProperties: map[string]any{"client_id": "d2"},
	}}

	events := p.applySnapshot(conns, start, now)
	if len(events) != 1 || !events[0].Connected {
		t.Fatalf("expected the new connection only, got %+v", events)
	}
	events = p.applySnapshot(conns, start, now.Add(time.Second))
	if len(events) != 1 || events[0].Connected {
		t.Fatalf("expected one disconnect after the second miss, got %+v", events)
	}
	if connected := connectedOf(p, "gone"); connected {
		t.Fatal("gone must be disconnected")
	}
	if connected := connectedOf(p, "d2"); !connected {
		t.Fatal("d2 must be connected")
	}
}

func TestPresenceSnapshotToleratesOneStaleMiss(t *testing.T) {
	p := newPresence(0)
	now := time.Now()
	old := now.Add(-time.Minute)
	p.connected("d1", &session{Name: "A", ConnectedAt: old, SeenAt: old})

	if events := p.applySnapshot(nil, now, now); len(events) != 0 {
		t.Fatalf("one stale snapshot must not disconnect: %+v", events)
	}
	if connected := connectedOf(p, "d1"); !connected {
		t.Fatal("device must stay connected after one miss")
	}
	events := p.applySnapshot(nil, now.Add(time.Second), now.Add(time.Second))
	if len(events) != 1 || events[0].Connected {
		t.Fatalf("second miss must disconnect: %+v", events)
	}
}

func connectedOf(p *presence, thingID string) bool {
	ci, ok := p.get(thingID)
	return ok && ci.Connected
}

func TestPresenceGraceUsesCloseTimestamp(t *testing.T) {
	p := newPresence(5 * time.Millisecond)
	var events []connector.ClientInfo
	p.emit = func(cis []connector.ClientInfo) { events = append(events, cis...) }

	base := time.Now().Add(-time.Minute)
	p.connected("d1", &session{Name: "A", ConnectedAt: base, SeenAt: base})
	closeTS := base.Add(time.Second)
	p.disconnected("d1", "A", "closed", closeTS)
	time.Sleep(30 * time.Millisecond)

	if len(events) != 1 || events[0].Connected {
		t.Fatalf("expected one disconnect event, got %+v", events)
	}
	if !events[0].DisconnectedAt.Equal(closeTS) {
		t.Fatalf("disconnect must keep the close event time: got %v want %v", events[0].DisconnectedAt, closeTS)
	}
}

func TestPresenceQuickReconnectDoesNotFlap(t *testing.T) {
	p := newPresence(50 * time.Millisecond)
	var events []connector.ClientInfo
	p.emit = func(cis []connector.ClientInfo) { events = append(events, cis...) }

	base := time.Now()
	p.connected("d1", &session{Name: "A", ConnectedAt: base, SeenAt: base})
	p.disconnected("d1", "A", "closed", base.Add(time.Second))
	p.connected("d1", &session{Name: "B", ConnectedAt: base.Add(2 * time.Second), SeenAt: time.Now()})
	time.Sleep(80 * time.Millisecond)

	for _, e := range events {
		if !e.Connected {
			t.Fatalf("quick reconnect must not emit a disconnect: %+v", events)
		}
	}
}

func TestPresenceSnapshotDisconnectCarriesRevision(t *testing.T) {
	p := newPresence(0)
	base := time.Now().Add(-time.Minute)
	p.connected("d1", &session{Name: "A", ConnectedAt: base, SeenAt: base})
	now := time.Now()
	p.applySnapshot(nil, now, now)
	events := p.applySnapshot(nil, now.Add(time.Second), now.Add(time.Second))
	if len(events) != 1 || events[0].Connected {
		t.Fatalf("expected one disconnect, got %+v", events)
	}
	if events[0].PresenceRevision == 0 || events[0].PresenceEpoch == 0 {
		t.Fatalf("snapshot disconnect must carry a revision: %+v", events[0])
	}
}

func TestEmitPresenceHandlerUsesThingID(t *testing.T) {
	c := &Connector{pres: newPresence(0)}
	var got []connector.ClientInfo
	c.OnLocalPresence(func(ci connector.ClientInfo) { got = append(got, ci) })
	now := time.Now()
	c.emitPresence([]connector.ClientInfo{{
		ClientId: "web-client-id", Username: "dev0001", Connected: true, ConnectedAt: &now,
	}})
	if len(got) != 1 || got[0].ClientId != "dev0001" {
		t.Fatalf("handler must key by thing ID: %+v", got)
	}
}
