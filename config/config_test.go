package config

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestLoadConfigDefaults(t *testing.T) {
	v := viper.New()
	v.SetConfigName("config")
	v.SetConfigType("yaml")
	v.AddConfigPath(t.TempDir())
	cfg, err := loadConfig(v)
	require.NoError(t, err)
	require.False(t, cfg.Nats.Enabled)
	require.Equal(t, "embedded", cfg.Nats.Mode)
	require.Equal(t, 4222, cfg.Nats.Server.Port)
	require.Equal(t, 1883, cfg.Connector.MqttBroker.TcpPort)
	require.Equal(t, 8083, cfg.Connector.MqttBroker.WsPort)
	require.Equal(t, []UserPassword{{Name: "$biz", Password: "public"}, {Name: "$tio", Password: "public"}}, cfg.Connector.MqttBroker.SuperUsers)
	require.Equal(t, "./data/nats", cfg.Nats.JetStream.StoreDir)
	require.Equal(t, 1, cfg.Nats.JetStream.Replicas)
	require.Equal(t, 80000, cfg.Nats.JetStream.DefaultMaxConsumers)
	require.False(t, cfg.Cluster.Enabled)
	require.Equal(t, 2*time.Second, cfg.Cluster.KickTimeout.Duration())
	require.Equal(t, 330*time.Second, cfg.Cluster.MethodRespTTL.Duration())
	require.True(t, cfg.Cluster.BroadcastDownlink)
}

func TestLoadConfigFile(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "config.yaml")
	nats := filepath.Join(dir, "nats.yaml")
	require.NoError(t, os.WriteFile(main, []byte("api:\n  port: 9100\nnats:\n  enabled: true\n  configFile: ./nats.yaml\n"), 0600))
	require.NoError(t, os.WriteFile(nats, []byte("nats:\n  mode: external\n  url: nats://127.0.0.1:4222\n  server:\n    port: 14222\n  jetStream:\n    enabled: true\n    replicas: 3\n    defaultMaxConsumers: 25000\n"), 0600))
	cfg, err := LoadConfigFile(main)
	require.NoError(t, err)
	require.Equal(t, 9100, cfg.API.Port)
	require.True(t, cfg.Nats.Enabled)
	require.Equal(t, "external", cfg.Nats.Mode)
	require.Equal(t, nats, cfg.Nats.ConfigFile)
	require.Equal(t, 14222, cfg.Nats.Server.Port)
	require.True(t, cfg.Nats.JetStream.Enabled)
	require.Equal(t, 3, cfg.Nats.JetStream.Replicas)
	require.Equal(t, 25000, cfg.Nats.JetStream.DefaultMaxConsumers)
	require.Equal(t, "$tio-app", cfg.Nats.AppClient.User)

	// Absolute configFile reference is accepted.
	require.NoError(t, os.WriteFile(main, []byte("nats:\n  configFile: "+nats+"\n"), 0600))
	require.NoError(t, os.WriteFile(nats, []byte("nats:\n  server:\n    port: 14223\n"), 0600))
	cfg, err = LoadConfigFile(main)
	require.NoError(t, err)
	require.Equal(t, 14223, cfg.Nats.Server.Port)
}

func TestLoadConfigNatsConfigFileOverridesJetStream(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "config.yaml")
	nats := filepath.Join(dir, "nats.yaml")
	require.NoError(t, os.WriteFile(main, []byte("nats:\n  enabled: true\n  configFile: ./nats.yaml\n"), 0600))
	require.NoError(t, os.WriteFile(nats, []byte("nats:\n  jetStream:\n    enabled: false\n    storeDir: /tmp/tio-nats\n"), 0600))
	cfg, err := LoadConfigFile(main)
	require.NoError(t, err)
	require.False(t, cfg.Nats.JetStream.Enabled)
	require.Equal(t, "/tmp/tio-nats", cfg.Nats.JetStream.StoreDir)
}

func TestLoadConfigErrors(t *testing.T) {
	cases := []struct {
		name, main, nats, want string
	}{
		{"old encoding key", "protocol:\n  encoding: cbor\n", "", "protocol.defaultEncoding"},
		{"invalid main", "api: [\n", "", "read main config"},
		{"missing NATS file", "nats:\n  configFile: missing.yaml\n", "", "read NATS config"},
		{"NATS path is a directory", "nats:\n  configFile: .\n", "", "read NATS config"},
		{"invalid NATS YAML", "nats:\n  configFile: nats.yaml\n", "nats: [\n", "read NATS config"},
		{"unknown NATS option", "nats:\n  configFile: nats.yaml\n", "nats:\n  server:\n    unknownOpt: 1\n", "decode NATS config"},
		{"invalid consumer limit", "nats:\n  enabled: true\n  configFile: nats.yaml\n", "nats:\n  jetStream:\n    defaultMaxConsumers: -2\n", "defaultMaxConsumers"},
		{"negative replicas", "nats:\n  enabled: true\n  configFile: nats.yaml\n", "nats:\n  jetStream:\n    replicas: -1\n", "jetStream.replicas"},
		{"single-node embedded replicas > 1", "nats:\n  enabled: true\n  configFile: nats.yaml\n", "nats:\n  jetStream:\n    replicas: 3\n", "jetStream.replicas"},
		{"negative maxAgeSeconds", "nats:\n  enabled: true\n  configFile: nats.yaml\n", "nats:\n  jetStream:\n    maxAgeSeconds: -1\n", "jetStream.maxAgeSeconds"},
		{"negative maxMsgs", "nats:\n  enabled: true\n  configFile: nats.yaml\n", "nats:\n  jetStream:\n    maxMsgs: -1\n", "jetStream.maxMsgs"},
		{"negative maxBytes", "nats:\n  enabled: true\n  configFile: nats.yaml\n", "nats:\n  jetStream:\n    maxBytes: -1\n", "jetStream.maxBytes"},
		{"embedded maxBytes exceeds maxStore", "nats:\n  enabled: true\n  configFile: nats.yaml\n", "nats:\n  jetStream:\n    enabled: true\n    maxStore: 1024\n    maxBytes: 2048\n", "jetStream.maxBytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			filename := filepath.Join(dir, "config.yaml")
			require.NoError(t, os.WriteFile(filename, []byte(tc.main), 0600))
			if tc.nats != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "nats.yaml"), []byte(tc.nats), 0600))
			}
			_, err := LoadConfigFile(filename)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestLoadConfigRejectsLegacyKeys(t *testing.T) {
	cases := []struct {
		name, yaml, oldKey, newKey string
	}{
		{"connector type", "connector:\n  type: nats\n", "connector.type", "connector.mqttBroker"},
		{"connector nats file", "connector:\n  natsConfigFile: ./nats.yaml\n", "connector.natsConfigFile", "nats.configFile"},
		{"connector nats block", "connector:\n  nats:\n    enabled: true\n", "connector.nats", "top-level nats"},
		{"nats server mqtt port", "nats:\n  server:\n    mqttPort: 1883\n", "nats.server.mqttPort", "connector.mqttBroker.tcpPort"},
		{"nats server ws port", "nats:\n  server:\n    wsPort: 8083\n", "nats.server.wsPort", "connector.mqttBroker.wsPort"},
		{"nats server mqtt tls", "nats:\n  server:\n    mqttTls:\n      certFile: server.pem\n", "nats.server.mqttTls", "connector.mqttBroker.certFile"},
		{"nats server mqtt stream replicas", "nats:\n  server:\n    mqttStreamReplicas: 3\n", "nats.server.mqttStreamReplicas", "nats.jetStream"},
		{"nats server presence replicas", "nats:\n  server:\n    presenceReplicas: 3\n", "nats.server.presenceReplicas", "no longer stored in NATS"},
		{"nats mqtt publisher", "nats:\n  mqttPublisher:\n    user: pub\n", "nats.mqttPublisher", "nats.appClient"},
		{"nats super users", "nats:\n  superUsers:\n    - name: $biz\n      password: x\n", "nats.superUsers", "connector.mqttBroker.superUsers"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			filename := filepath.Join(dir, "config.yaml")
			require.NoError(t, os.WriteFile(filename, []byte(tc.yaml), 0600))
			_, err := LoadConfigFile(filename)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.oldKey)
			require.ErrorContains(t, err, tc.newKey)
		})
	}
}

func TestLoadConfigRejectsInvalidMqttTLS(t *testing.T) {
	cases := []struct {
		name, yaml, want string
	}{
		{"require client cert without CA", "connector:\n  mqttBroker:\n    requireClientCert: true\n", "clientCaFile"},
		{"tcp ssl without cert", "connector:\n  mqttBroker:\n    tcpSslPort: 8883\n", "tcpSslPort requires"},
		{"wss without key", "connector:\n  mqttBroker:\n    wssPort: 8443\n    certFile: server.pem\n", "wssPort requires"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			filename := filepath.Join(dir, "config.yaml")
			require.NoError(t, os.WriteFile(filename, []byte(tc.yaml), 0600))
			_, err := LoadConfigFile(filename)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.want)
		})
	}

	// Complete TLS settings still load.
	dir := t.TempDir()
	filename := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte(
		"connector:\n  mqttBroker:\n    tcpSslPort: 8883\n    wssPort: 8443\n    certFile: server.pem\n    keyFile: server-key.pem\n    clientCaFile: ca.pem\n    requireClientCert: true\n"), 0600))
	_, err := LoadConfigFile(filename)
	require.NoError(t, err)
}

func TestValidateNatsConfig_DisabledSkipsValidation(t *testing.T) {
	require.NoError(t, ValidateNatsConfig(NatsConfig{Enabled: false}, DBMySQL))
	require.NoError(t, ValidateNatsConfig(NatsConfig{Enabled: false, Server: NatsServerConfig{Routes: []string{"nats://a:6222"}}}, DBSqlite))
}

func TestValidateNatsConfig_MultiNodeWithSQLite(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.Routes = []string{"nats://node-2:6222"}
	err := ValidateNatsConfig(cfg, DBSqlite)
	require.Error(t, err)
	require.ErrorContains(t, err, "sqlite")
}

func TestLoadConfigRejectsEmptyMqttBrokerSuperUser(t *testing.T) {
	cases := []struct {
		name, yaml, want string
	}{
		{"empty name", "connector:\n  mqttBroker:\n    superUsers:\n      - name: \"\"\n        password: x\n", "superUsers[].name"},
		{"empty password", "connector:\n  mqttBroker:\n    superUsers:\n      - name: $biz\n        password: \"\"\n", "superUsers[\"$biz\"].password"},
		{"name without dollar", "connector:\n  mqttBroker:\n    superUsers:\n      - name: biz\n        password: x\n", "must start with '$'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			filename := filepath.Join(dir, "config.yaml")
			require.NoError(t, os.WriteFile(filename, []byte(tc.yaml), 0600))
			_, err := LoadConfigFile(filename)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestShippedConfigs(t *testing.T) {
	for _, filename := range []string{
		"../config.yaml",
		"../integration_tests/config-test.yaml",
		"../demos/mtls/config.mtls.yaml",
		"../deployments/nats-cluster/configs/node-1.yaml",
		"../deployments/nats-cluster/configs/node-2.yaml",
		"../deployments/nats-cluster/configs/node-3.yaml",
	} {
		t.Run(filename, func(t *testing.T) {
			_, err := LoadConfigFile(filename)
			require.NoError(t, err)
		})
	}
}

func TestLoadNatsDefaultsFile(t *testing.T) {
	defaultsFile, err := filepath.Abs("../config-nats.default.yaml")
	require.NoError(t, err)
	filename := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte("nats:\n  configFile: "+defaultsFile+"\n"), 0600))
	cfg, err := LoadConfigFile(filename)
	require.NoError(t, err)
	defaults, err := LoadConfigFile("../config.yaml")
	require.NoError(t, err)
	defaults.Nats.ConfigFile = defaultsFile
	require.Equal(t, defaults.Nats, cfg.Nats)
}

func TestConfigMarshalOmitsSecrets(t *testing.T) {
	cfg := Config{
		ProvisionSecret: "super-secret",
	}
	cfg.API.BasicAuth.Name = "admin"
	cfg.API.BasicAuth.Password = "pass"
	cfg.DB.Mysql.Password = "mysql-pass"
	cfg.DB.Sqlite.FilePath = "tio.sqlite"
	cfg.Connector.MqttBroker.SuperUsers = []UserPassword{{Name: "root", Password: "root-pass"}}
	cfg.Nats.AppClient = NatsClientConfig{User: "app", Password: "app-secret"}
	cfg.Nats.SystemClient = NatsClientConfig{User: "sys", Password: "sys-secret"}
	cfg.Nats.Server.ClusterPassword = "route-secret"

	b, err := json.Marshal(cfg, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	require.NoError(t, err)
	got := string(b)
	for _, secret := range []string{"super-secret", "pass", "mysql-pass", "root-pass", "app-secret", "sys-secret", "route-secret"} {
		require.NotContains(t, got, secret)
	}
	require.NotContains(t, got, "ProvisionSecret")
}

func validSingleNatsConfig() NatsConfig {
	return NatsConfig{
		Enabled: true,
		Mode:    "embedded",
		Server: NatsServerConfig{
			ServerName:      "tio-node-1",
			ClusterName:     "tio",
			Port:            4222,
			MonitorPort:     0,
			ClusterUser:     "$tio-route",
			ClusterPassword: "public",
		},
		AppClient:    NatsClientConfig{User: "$tio-app", Password: "public"},
		SystemClient: NatsClientConfig{User: "$tio-sys", Password: "public"},
		JetStream:    NatsJetStreamConfig{Enabled: true, StoreDir: "./data/nats"},
		BridgeQueue:  NatsBridgeQueueConfig{MaxMessages: 8192, MaxBytes: 16 << 20},
	}
}

func TestValidateNatsConfig_ValidSingleNode(t *testing.T) {
	require.NoError(t, ValidateNatsConfig(validSingleNatsConfig(), DBSqlite))
}

func TestValidateNatsConfig_ValidMultiNodeWithMySQL(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.Routes = []string{"nats://node-2:6222", "nats://node-3:6222"}
	require.NoError(t, ValidateNatsConfig(cfg, DBMySQL))
}

func TestValidateNatsConfig_EmptyServerName(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.ServerName = ""
	err := ValidateNatsConfig(cfg, DBSqlite)
	require.Error(t, err)
	require.ErrorContains(t, err, "serverName")
}

func TestValidateNatsConfig_EmptyClusterName(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.ClusterName = ""
	require.Error(t, ValidateNatsConfig(cfg, DBSqlite))
}

func TestValidateNatsConfig_IncompleteRouteTLS(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.RouteTLS = NatsTLSConfig{CertFile: "/path/cert.pem"}
	err := ValidateNatsConfig(cfg, DBSqlite)
	require.Error(t, err)
	require.ErrorContains(t, err, "routeTls")
}

func TestValidateNatsConfig_EmptyClientUser(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*NatsConfig)
		field  string
	}{
		{"empty appClient user", func(c *NatsConfig) { c.AppClient.User = "" }, "appClient"},
		{"empty systemClient user", func(c *NatsConfig) { c.SystemClient.User = "" }, "systemClient"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validSingleNatsConfig()
			tt.mutate(&cfg)
			err := ValidateNatsConfig(cfg, DBSqlite)
			require.Error(t, err)
			require.ErrorContains(t, err, tt.field)
		})
	}
}

func TestValidateNatsConfig_EmptyJetStreamStoreDir(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.JetStream.StoreDir = ""
	err := ValidateNatsConfig(cfg, DBSqlite)
	require.Error(t, err)
	require.ErrorContains(t, err, "storeDir")
}

func TestProtocolValidate(t *testing.T) {
	tests := []struct {
		name    string
		p       Protocol
		wantErr bool
	}{
		{"json_legacy", Protocol{DefaultEncoding: "json", Mode: "legacy"}, false},
		{"json_simple", Protocol{DefaultEncoding: "json", Mode: "simple"}, false},
		{"cbor_legacy", Protocol{DefaultEncoding: "cbor", Mode: "legacy"}, false},
		{"cbor_simple", Protocol{DefaultEncoding: "cbor", Mode: "simple"}, false},
		{"json_dual", Protocol{DefaultEncoding: "json", Mode: "dual"}, false},
		{"cbor_dual", Protocol{DefaultEncoding: "cbor", Mode: "dual"}, false},
		{"unknown_encoding", Protocol{DefaultEncoding: "xml", Mode: "legacy"}, true},
		{"empty_encoding", Protocol{DefaultEncoding: "", Mode: "legacy"}, true},
		{"unknown_mode", Protocol{DefaultEncoding: "json", Mode: "fast"}, true},
		{"empty_mode", Protocol{DefaultEncoding: "json", Mode: ""}, true},
		{"both_empty", Protocol{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.p.Validate()
			if tt.wantErr && err == nil {
				t.Fatal("expected error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateNatsConfig_JetStreamRetentionLimits(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Mode = "external"
	cfg.JetStream.MaxStore = 1024
	cfg.JetStream.MaxBytes = 2048
	require.NoError(t, ValidateNatsConfig(cfg, DBMySQL))
}

func TestValidateNatsConfigRejectsEmptyPasswords(t *testing.T) {
	cfg, err := LoadConfigFile("../config.yaml")
	require.NoError(t, err)
	n := cfg.Nats
	n.Enabled = true
	n.JetStream.Enabled = true
	n.JetStream.StoreDir = "./data/nats"
	require.NoError(t, ValidateNatsConfig(n, DBMySQL))

	n2 := n
	n2.AppClient.Password = ""
	require.Error(t, ValidateNatsConfig(n2, DBMySQL))

	n3 := n
	n3.SystemClient.Password = ""
	require.Error(t, ValidateNatsConfig(n3, DBMySQL))
}

func TestValidateClusterConfig(t *testing.T) {
	require.NoError(t, ValidateClusterConfig(ClusterConfig{Enabled: false}, NatsConfig{}))

	natsOK := validSingleNatsConfig()
	require.NoError(t, ValidateClusterConfig(ClusterConfig{
		Enabled:          true,
		NodeID:           "tio-node-a",
		PresenceReplicas: 1,
		KickTimeout:      Duration(2 * time.Second),
		MethodRespTTL:    Duration(time.Minute),
	}, natsOK))

	err := ValidateClusterConfig(ClusterConfig{Enabled: true}, NatsConfig{Enabled: false})
	require.ErrorContains(t, err, "nats.enabled")

	noJS := natsOK
	noJS.JetStream.Enabled = false
	err = ValidateClusterConfig(ClusterConfig{Enabled: true}, noJS)
	require.ErrorContains(t, err, "nats.jetStream.enabled")

	err = ValidateClusterConfig(ClusterConfig{Enabled: true, NodeID: "bad.node"}, natsOK)
	require.ErrorContains(t, err, "cluster.nodeId")

	err = ValidateClusterConfig(ClusterConfig{Enabled: true, PresenceReplicas: 3}, natsOK)
	require.ErrorContains(t, err, "presenceReplicas")

	extNats := natsOK
	extNats.Mode = "external"
	// External multi-node cluster requires explicit cluster.nodeId so nodes do not
	// silently inherit the default nats.server.serverName ("tio-node-1").
	err = ValidateClusterConfig(ClusterConfig{Enabled: true, PresenceReplicas: 3}, extNats)
	require.ErrorContains(t, err, "cluster.nodeId")

	require.NoError(t, ValidateClusterConfig(ClusterConfig{
		Enabled:           true,
		NodeID:            "tio-ext-1",
		PresenceReplicas:  3,
		HeartbeatInterval: Duration(2 * time.Second),
		LeaseTTL:          Duration(8 * time.Second),
		ReconcileInterval: Duration(time.Second),
		ReconcileWorkers:  32,
	}, extNats))

	err = ValidateClusterConfig(ClusterConfig{
		Enabled:           true,
		NodeID:            "tio-ext-1",
		HeartbeatInterval: Duration(5 * time.Second),
		LeaseTTL:          Duration(8 * time.Second),
	}, extNats)
	require.ErrorContains(t, err, "cluster.leaseTTL")

	err = ValidateClusterConfig(ClusterConfig{
		Enabled:          true,
		NodeID:           "tio-ext-1",
		ReconcileWorkers: -1,
	}, extNats)
	require.ErrorContains(t, err, "cluster.reconcileWorkers")
}

func TestResolvePresenceTopicsAndLoadConfig(t *testing.T) {
	cases := []struct {
		name           string
		raw            string
		protocolMode   string
		clusterEnabled bool
		want           string
		wantErr        string
	}{
		{"single legacy auto", "", "legacy", false, PresenceTopicsLegacy, ""},
		{"single dual auto", "auto", "dual", false, PresenceTopicsLegacy, ""},
		{"single simple auto", "auto", "simple", false, PresenceTopicsDisabled, ""},
		{"single legacy disabled", "disabled", "legacy", false, PresenceTopicsDisabled, ""},
		{"single dual event", "event", "dual", false, PresenceTopicsEvent, ""},
		{"single simple legacy", "legacy", "simple", false, PresenceTopicsLegacy, ""},
		{"cluster legacy auto", "auto", "legacy", true, PresenceTopicsDisabled, ""},
		{"cluster dual auto", "", "dual", true, PresenceTopicsDisabled, ""},
		{"cluster event", "event", "dual", true, PresenceTopicsEvent, ""},
		{"cluster disabled", "disabled", "dual", true, PresenceTopicsDisabled, ""},
		{"cluster legacy rejected", "legacy", "dual", true, "", "not supported when cluster.enabled=true"},
		{"invalid value", "bogus", "legacy", false, "", "presenceTopics must be"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolvePresenceTopics(tc.raw, tc.protocolMode, tc.clusterEnabled)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	// Verify LoadConfigFile rejects cluster.enabled=true + presenceTopics=legacy.
	dir := t.TempDir()
	fn := filepath.Join(dir, "config.yaml")
	yaml := `
connector:
  mqttBroker:
    presenceTopics: legacy
nats:
  enabled: true
  jetStream:
    enabled: true
cluster:
  enabled: true
  nodeId: node-1
`
	require.NoError(t, os.WriteFile(fn, []byte(yaml), 0o600))
	_, err := LoadConfigFile(fn)
	require.ErrorContains(t, err, "presenceTopics")
}
