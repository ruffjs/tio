package embed

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	comqtt "github.com/wind-c/comqtt/v2/mqtt"
	"ruff.io/tio/config"
	"ruff.io/tio/connector"
)

type stubClusterExtension struct{}

func (stubClusterExtension) OnPreConnect(SessionInfo) bool                         { return true }
func (stubClusterExtension) OnSessionEstablished(SessionInfo)                      {}
func (stubClusterExtension) OnCandidateAborted(SessionInfo)                        {}
func (stubClusterExtension) OnSessionDisconnected(SessionInfo, error, bool)        {}
func (stubClusterExtension) OnRetainedPublish(string, []byte, RetainedMeta) error  { return nil }

func TestSingleNodeInstallsLightweightHooksOnly(t *testing.T) {
	b := InitBroker(Options{})
	if err := b.ConfigureAuth(
		func(ctx connector.AuthContext) (connector.AuthResult, bool) {
			return connector.AuthResult{Principal: ctx.Username}, true
		},
		func(string, string, string, bool) bool { return true },
	); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}
	if err := b.Prepare(t.Context()); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	t.Cleanup(func() { _ = b.Shutdown() })

	if b.cluster.Load() != nil {
		t.Fatal("expected single-node broker to have nil cluster runtime")
	}
	if b.HasLiveSession(1) {
		t.Fatal("HasLiveSession should return false in single-node mode")
	}
	if b.CloseSessionWithTakeover(1) {
		t.Fatal("CloseSessionWithTakeover should return false in single-node mode")
	}

	// Verify single-node publish hook does not register OnPublished on the hot path.
	ph := &publishHook{b: b}
	if !ph.Provides(comqtt.OnPublish) {
		t.Fatal("single-node publishHook must provide OnPublish")
	}
	if ph.Provides(comqtt.OnPublished) {
		t.Fatal("single-node publishHook must not provide OnPublished")
	}
}

func TestSetClusterExtensionLifecycle(t *testing.T) {
	b := InitBroker(Options{})
	if err := b.ConfigureAuth(
		func(ctx connector.AuthContext) (connector.AuthResult, bool) {
			return connector.AuthResult{Principal: ctx.Username}, true
		},
		func(string, string, string, bool) bool { return true },
	); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}

	if err := b.SetClusterExtension(stubClusterExtension{}); err != nil {
		t.Fatalf("SetClusterExtension before Prepare: %v", err)
	}
	if b.cluster.Load() == nil {
		t.Fatal("expected cluster runtime to be initialized")
	}
	if err := b.Prepare(t.Context()); err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	if err := b.SetClusterExtension(nil); err == nil {
		t.Fatal("expected SetClusterExtension after Prepare to fail")
	}

	if err := b.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := b.SetClusterExtension(nil); err != nil {
		t.Fatalf("SetClusterExtension after Shutdown: %v", err)
	}
	if b.cluster.Load() != nil {
		t.Fatal("expected cluster runtime to be cleared after setting nil")
	}
}

type sessionSeqTrackingExtension struct {
	stubClusterExtension
	connected chan SessionInfo
}

func (e sessionSeqTrackingExtension) OnSessionEstablished(info SessionInfo) {
	e.connected <- info
}

func TestClusterExtensionReplacementDoesNotReusePhysicalSessionSeq(t *testing.T) {
	port := freePort(t)
	b := InitBroker(Options{TcpPort: port})
	require.NoError(t, b.ConfigureAuth(allowAllAuthzFn, allowAllAclFn))
	t.Cleanup(func() { _ = b.Shutdown() })

	startAndConnect := func(clientID string) (SessionInfo, func()) {
		t.Helper()
		ext := sessionSeqTrackingExtension{connected: make(chan SessionInfo, 1)}
		require.NoError(t, b.SetClusterExtension(ext))
		require.NoError(t, b.Start(t.Context()))
		cl := connectPaho(t, port, clientID)
		select {
		case info := <-ext.connected:
			return info, func() { cl.Disconnect(0) }
		case <-time.After(2 * time.Second):
			t.Fatal("session did not establish")
			return SessionInfo{}, func() {}
		}
	}

	oldSess, disconnectOld := startAndConnect("seq-reuse-old")
	defer disconnectOld()
	require.True(t, b.HasLiveSession(oldSess.Seq))
	require.NoError(t, b.Shutdown())
	require.False(t, b.HasLiveSession(oldSess.Seq))

	newSess, disconnectNew := startAndConnect("seq-reuse-new")
	defer disconnectNew()
	require.Greater(t, newSess.Seq, oldSess.Seq, "new physical session must not reuse old seq after Shutdown/SetClusterExtension")
	require.True(t, b.HasLiveSession(newSess.Seq))
	require.False(t, b.HasLiveSession(oldSess.Seq), "old seq must not resolve to new connection")
	require.False(t, b.CloseSession(oldSess.Seq, errors.New("stale close")), "stale CloseSession must not close new connection")
	require.True(t, b.HasLiveSession(newSess.Seq), "new connection must stay live after stale CloseSession")
}

func TestSingleNodePropertyFreePublishRetainedWithMetaPersistsAcrossRestart(t *testing.T) {
	storage := config.InnerMqttStorage{Type: "file", FilePath: filepath.Join(t.TempDir(), "badger")}
	b := startBroker(t, storage)
	require.NoError(t, b.PublishRetained("single/retained/control", []byte("control")))
	require.NoError(t, b.PublishRetainedWithMeta("single/retained/meta", []byte("meta"), RetainedMeta{Qos: 1}))
	require.NoError(t, b.Shutdown())

	restarted := startBroker(t, storage)
	defer restarted.Shutdown()

	cl := connectPaho(t, restarted.opt.TcpPort, "single-badger-restart")
	controlCh := subscribePaho(t, cl, "single/retained/control")
	metaCh := subscribePaho(t, cl, "single/retained/meta")

	select {
	case got := <-controlCh:
		require.Equal(t, "control", got)
	case <-time.After(2 * time.Second):
		t.Fatal("PublishRetained value did not survive Badger restart")
	}
	select {
	case got := <-metaCh:
		require.Equal(t, "meta", got)
	case <-time.After(2 * time.Second):
		t.Fatal("property-free PublishRetainedWithMeta value did not survive Badger restart")
	}
}

func TestSingleNodePresenceTopicsPolicyMatrix(t *testing.T) {
	cases := []struct {
		name           string
		protocolMode   string
		presenceTopics string
		wantLegacy     bool
		wantEvent      bool
	}{
		{"legacy_auto", "legacy", "auto", true, false},
		{"dual_auto", "dual", "auto", true, false},
		{"legacy_disabled", "legacy", "disabled", false, false},
		{"dual_disabled", "dual", "disabled", false, false},
		{"simple_auto", "simple", "auto", false, false},
		{"dual_event", "dual", "event", false, true},
		{"simple_event", "simple", "event", false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			port := freePort(t)
			fwd := make(chan connector.PresenceEvent, 8)
			localPres := make(chan connector.ClientInfo, 8)
			b := InitBroker(Options{
				TcpPort:        port,
				Storage:        config.InnerMqttStorage{Type: "none"},
				Codec:          mustJSONCodec(t),
				ProtocolMode:   tc.protocolMode,
				PresenceTopics: tc.presenceTopics,
				Bridge:         testBridge{presence: fwd},
			})
			require.NoError(t, b.ConfigureAuth(allowAllAuthzFn, allowAllAclFn))
			b.OnLocalPresence(func(ci connector.ClientInfo) {
				localPres <- ci
			})
			require.NoError(t, b.Prepare(t.Context()))
			require.NoError(t, b.Start(t.Context()))
			defer b.Shutdown()

			const id = "dev-policy"
			legacyRet := make(chan string, 4)
			legacyEvt := make(chan string, 4)
			simpleEvt := make(chan string, 4)
			require.NoError(t, b.Subscribe(t.Context(), connector.TopicPresence(id), func(m connector.Message) {
				legacyRet <- string(m.Payload())
			}))
			require.NoError(t, b.Subscribe(t.Context(), connector.TopicPresenceEvent(id), func(m connector.Message) {
				legacyEvt <- string(m.Payload())
			}))
			require.NoError(t, b.Subscribe(t.Context(), connector.TopicSimplePresence(id), func(m connector.Message) {
				simpleEvt <- string(m.Payload())
			}))

			cl := connectPaho(t, port, id)
			defer cl.Disconnect(0)

			// Local presence handler (DB) and NATS bridge always fire regardless of MQTT presenceTopics.
			select {
			case ci := <-localPres:
				require.True(t, ci.Connected)
			case <-time.After(2 * time.Second):
				t.Fatal("missing local presence callback")
			}
			select {
			case evt := <-fwd:
				require.Equal(t, connector.EventConnected, evt.EventType)
			case <-time.After(2 * time.Second):
				t.Fatal("missing forwarded NATS presence event")
			}

			if tc.wantLegacy {
				select {
				case got := <-legacyRet:
					require.Contains(t, got, `"eventType":"connected"`)
				case <-time.After(2 * time.Second):
					t.Fatal("expected legacy retained presence")
				}
				select {
				case got := <-legacyEvt:
					require.Contains(t, got, `"eventType":"connected"`)
				case <-time.After(2 * time.Second):
					t.Fatal("expected legacy presence event")
				}
			} else {
				select {
				case got := <-legacyRet:
					t.Fatalf("unexpected legacy retained presence: %s", got)
				case <-time.After(120 * time.Millisecond):
				}
				select {
				case got := <-legacyEvt:
					t.Fatalf("unexpected legacy presence event: %s", got)
				case <-time.After(80 * time.Millisecond):
				}
			}

			if tc.wantEvent {
				select {
				case got := <-simpleEvt:
					require.Contains(t, got, `"eventType":"connected"`)
				case <-time.After(2 * time.Second):
					t.Fatal("expected simple non-retained tio/{id}/presence event")
				}
				// Verify tio/{id}/presence is NOT retained for a late subscriber.
				late := make(chan string, 2)
				require.NoError(t, b.Subscribe(t.Context(), connector.TopicSimplePresence(id), func(m connector.Message) {
					late <- string(m.Payload())
				}))
				select {
				case got := <-late:
					t.Fatalf("tio/{id}/presence must not be retained, got replay: %s", got)
				case <-time.After(120 * time.Millisecond):
				}
			} else {
				select {
				case got := <-simpleEvt:
					t.Fatalf("unexpected simple presence event: %s", got)
				case <-time.After(80 * time.Millisecond):
				}
			}
		})
	}

	// Cluster extension rejects presenceTopics="legacy".
	b := InitBroker(Options{PresenceTopics: config.PresenceTopicsLegacy})
	require.ErrorContains(t, b.SetClusterExtension(stubClusterExtension{}), "presenceTopics")
}

func BenchmarkSingleNodePublish(b *testing.B) {
	brk := InitBroker(Options{})
	if err := brk.ConfigureAuth(
		func(ctx connector.AuthContext) (connector.AuthResult, bool) {
			return connector.AuthResult{Principal: ctx.Username}, true
		},
		func(string, string, string, bool) bool { return true },
	); err != nil {
		b.Fatalf("ConfigureAuth: %v", err)
	}
	if err := brk.Prepare(b.Context()); err != nil {
		b.Fatalf("Prepare: %v", err)
	}
	defer func() { _ = brk.Shutdown() }()

	if err := brk.Subscribe(b.Context(), "bench/topic", func(connector.Message) {}); err != nil {
		b.Fatalf("Subscribe: %v", err)
	}
	payload := []byte(`{"temp":25.3,"ok":true}`)

	b.ReportAllocs()
	for b.Loop() {
		if err := brk.Publish("bench/topic", payload); err != nil {
			b.Fatalf("Publish: %v", err)
		}
	}
}
