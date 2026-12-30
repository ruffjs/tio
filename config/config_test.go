package config

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	require.Equal(t, 1883, cfg.Connector.Nats.Server.MqttPort)
	require.Equal(t, 8083, cfg.Connector.Nats.Server.WsPort)
	require.Equal(t, "./data/nats/tio-node-1", cfg.Connector.Nats.Server.StoreDir)
	require.Equal(t, 80000, cfg.Connector.Nats.Server.JetStreamDefaultMaxConsumers)
	require.False(t, cfg.Connector.Nats.Server.MqttConsumerMemoryStorage)
	require.False(t, cfg.Connector.Nats.Server.MqttDowngradeSubToQos0)
	require.False(t, cfg.Connector.PresenceRetained)
	require.NotNil(t, cfg.Shadow.DeltaRetryEnabled)
	require.True(t, *cfg.Shadow.DeltaRetryEnabled)
	require.Equal(t, []UserPassword{{Name: "$biz", Password: "public"}, {Name: "$tio", Password: "public"}}, cfg.Connector.Nats.SuperUsers)
	require.NoError(t, ValidateNatsConfig(cfg.Connector.Nats, cfg.DB.Typ))
}

func TestLoadConfigFile(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "config.yaml")
	nats := filepath.Join(dir, "nats.yaml")
	require.NoError(t, os.WriteFile(main, []byte("api:\n  port: 9100\nconnector:\n  presenceRetained: true\n  natsConfigFile: ./nats.yaml\nshadow:\n  deltaRetryEnabled: false\n"), 0600))
	require.NoError(t, os.WriteFile(nats, []byte("server:\n  mqttPort: 1884\n  wsPort: 0\n  jetStreamDefaultMaxConsumers: 25000\n  mqttConsumerMemoryStorage: true\n  mqttDowngradeSubToQos0: true\nsuperUsers:\n  - name: custom\n    password: secret\n"), 0600))
	cfg, err := LoadConfigFile(main)
	require.NoError(t, err)
	require.Equal(t, 9100, cfg.API.Port)
	require.True(t, cfg.Connector.PresenceRetained)
	require.NotNil(t, cfg.Shadow.DeltaRetryEnabled)
	require.False(t, *cfg.Shadow.DeltaRetryEnabled)
	require.Equal(t, nats, cfg.Connector.NatsConfigFile)
	require.Equal(t, 1884, cfg.Connector.Nats.Server.MqttPort)
	require.Zero(t, cfg.Connector.Nats.Server.WsPort)
	require.Equal(t, 25000, cfg.Connector.Nats.Server.JetStreamDefaultMaxConsumers)
	require.True(t, cfg.Connector.Nats.Server.MqttConsumerMemoryStorage)
	require.True(t, cfg.Connector.Nats.Server.MqttDowngradeSubToQos0)
	require.Equal(t, 4222, cfg.Connector.Nats.Server.Port)
	require.Equal(t, "$tio-app", cfg.Connector.Nats.AppClient.User)
	require.Equal(t, []UserPassword{{Name: "custom", Password: "secret"}}, cfg.Connector.Nats.SuperUsers)

	// Lists can also be cleared, and absolute file references are accepted.
	require.NoError(t, os.WriteFile(main, []byte("connector:\n  natsConfigFile: "+nats+"\n"), 0600))
	require.NoError(t, os.WriteFile(nats, []byte("superUsers: []\n"), 0600))
	cfg, err = LoadConfigFile(main)
	require.NoError(t, err)
	require.Empty(t, cfg.Connector.Nats.SuperUsers)
	require.Equal(t, 80000, cfg.Connector.Nats.Server.JetStreamDefaultMaxConsumers)
}

func TestLoadConfigErrors(t *testing.T) {
	cases := []struct {
		name, main, nats, want string
	}{
		{"inline settings", "connector:\n  nats:\n    server:\n      mqttPort: 1884\n", "", "connector.natsConfigFile"},
		{"empty inline settings", "connector:\n  nats: {}\n", "", "connector.natsConfigFile"},
		{"old encoding key", "protocol:\n  encoding: cbor\n", "", "protocol.defaultEncoding"},
		{"invalid main", "api: [\n", "", "read main config"},
		{"missing NATS file", "connector:\n  natsConfigFile: missing.yaml\n", "", "read NATS config"},
		{"NATS path is a directory", "connector:\n  natsConfigFile: .\n", "", "read NATS config"},
		{"invalid NATS YAML", "connector:\n  natsConfigFile: nats.yaml\n", "server: [\n", "read NATS config"},
		{"unknown NATS option", "connector:\n  natsConfigFile: nats.yaml\n", "server:\n  mqttPrt: 1884\n", "decode NATS config"},
		{"invalid consumer limit", "connector:\n  natsConfigFile: nats.yaml\n", "server:\n  jetStreamDefaultMaxConsumers: -2\n", "jetStreamDefaultMaxConsumers"},
		{"invalid single-node replicas", "connector:\n  natsConfigFile: nats.yaml\n", "server:\n  mqttStreamReplicas: 3\n", "single-node mqttStreamReplicas"},
		{"invalid nats mode", "connector:\n  natsConfigFile: nats.yaml\n", "mode: bogus\n", "nats mode must be"},
		{"external missing urls", "connector:\n  natsConfigFile: nats.yaml\n", "mode: external\n", "external.urls"},
		{"external missing mqttUrl", "connector:\n  natsConfigFile: nats.yaml\n", "mode: external\nexternal:\n  urls: [nats://127.0.0.1:4222]\n", "external.mqttUrl"},
		{"external missing issuer seed", "connector:\n  natsConfigFile: nats.yaml\n", "mode: external\nexternal:\n  urls: [nats://127.0.0.1:4222]\n  mqttUrl: tcp://127.0.0.1:1883\n", "authIssuerSeed"},
		{"external missing authClient", "connector:\n  natsConfigFile: nats.yaml\n", "mode: external\nexternal:\n  urls: [nats://127.0.0.1:4222]\n  mqttUrl: tcp://127.0.0.1:1883\n  authIssuerSeed: SAAEXAMPLE\n", "authClient"},
		{"external invalid replicas", "connector:\n  natsConfigFile: nats.yaml\n", "mode: external\nexternal:\n  urls: [nats://127.0.0.1:4222]\n  mqttUrl: tcp://127.0.0.1:1883\n  authIssuerSeed: SAAEXAMPLE\n  presenceReplicas: 2\nauthClient:\n  user: $tio-auth\n  password: secret\n", "presenceReplicas"},
		{"external negative authConcurrency", "connector:\n  natsConfigFile: nats.yaml\n", "mode: external\nexternal:\n  urls: [nats://127.0.0.1:4222]\n  mqttUrl: tcp://127.0.0.1:1883\n  authIssuerSeed: SAAEXAMPLE\n  authConcurrency: -1\nauthClient:\n  user: $tio-auth\n  password: secret\n", "authConcurrency"},
		{"external negative reconcileIntervalSec", "connector:\n  natsConfigFile: nats.yaml\n", "mode: external\nexternal:\n  urls: [nats://127.0.0.1:4222]\n  mqttUrl: tcp://127.0.0.1:1883\n  authIssuerSeed: SAAEXAMPLE\n  reconcileIntervalSec: -5\nauthClient:\n  user: $tio-auth\n  password: secret\n", "reconcileIntervalSec"},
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
	require.NoError(t, os.WriteFile(filename, []byte("connector:\n  natsConfigFile: "+defaultsFile+"\n"), 0600))
	cfg, err := LoadConfigFile(filename)
	require.NoError(t, err)
	defaults, err := LoadConfigFile("../config.yaml")
	require.NoError(t, err)
	require.Equal(t, defaults.Connector.Nats, cfg.Connector.Nats)
}

func TestLoadExternalNatsConfig(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "config.yaml")
	nats := filepath.Join(dir, "nats.yaml")
	require.NoError(t, os.WriteFile(main, []byte("connector:\n  type: nats\n  natsConfigFile: ./nats.yaml\n"), 0600))
	require.NoError(t, os.WriteFile(nats, []byte(`mode: external
external:
  urls:
    - nats://127.0.0.1:4222
    - nats://127.0.0.1:4223
  mqttUrl: tcp://127.0.0.1:1883
  authIssuerSeed: SAAEXAMPLE
  presenceReplicas: 3
  jetStreamDefaultMaxConsumers: 50000
  authConcurrency: 256
  reconcileIntervalSec: 45
  instanceId: tio-stateless-1
authClient:
  user: $tio-auth
  password: auth-password
mqttPublisher:
  tls:
    serverName: mqtt.example.test
`), 0600))
	cfg, err := LoadConfigFile(main)
	require.NoError(t, err)
	require.True(t, cfg.Connector.Nats.IsExternal())
	require.Equal(t, 50000, cfg.Connector.Nats.EffectiveDefaultMaxConsumers())
	require.Equal(t, 3, cfg.Connector.Nats.External.PresenceReplicas)
	require.Equal(t, 256, cfg.Connector.Nats.External.AuthConcurrency)
	require.Equal(t, 45, cfg.Connector.Nats.External.ReconcileIntervalSec)
	require.Equal(t, "tio-stateless-1", cfg.Connector.Nats.External.InstanceID)
	require.Equal(t, "mqtt.example.test", cfg.Connector.Nats.MqttPublisher.TLS.ServerName)
}

func TestConfigMarshalOmitsSecrets(t *testing.T) {
	cfg := Config{
		ProvisionSecret: "super-secret",
	}
	cfg.API.BasicAuth.Name = "admin"
	cfg.API.BasicAuth.Password = "pass"
	cfg.DB.Mysql.Password = "mysql-pass"
	cfg.DB.Sqlite.FilePath = "tio.sqlite"
	cfg.Connector.MqttClient.Password = "mqtt-pass"
	cfg.Connector.Emqx.ApiPassword = "emqx-pass"
	cfg.Connector.MqttBroker.SuperUsers = []UserPassword{{Name: "root", Password: "root-pass"}}

	b, err := json.Marshal(cfg, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	got := string(b)
	if strings.Contains(got, "super-secret") {
		t.Fatalf("provision secret should not be marshaled: %s", got)
	}
	if strings.Contains(got, "pass") {
		t.Fatalf("password fields should not be marshaled: %s", got)
	}
	if strings.Contains(got, "ProvisionSecret") {
		t.Fatalf("provision secret field name should not be marshaled: %s", got)
	}
}

func TestNatsConfigMarshalOmitsSecrets(t *testing.T) {
	cfg := NatsConfig{
		Server: NatsServerConfig{
			ClusterPassword: "route-secret",
		},
		AppClient:     NatsClientConfig{User: "app", Password: "app-secret"},
		SystemClient:  NatsClientConfig{User: "sys", Password: "sys-secret"},
		MqttPublisher: NatsClientConfig{User: "pub", Password: "pub-secret"},
	}

	b, err := json.Marshal(cfg, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	if err != nil {
		t.Fatalf("marshal nats config: %v", err)
	}

	got := string(b)
	for _, secret := range []string{"route-secret", "app-secret", "sys-secret", "pub-secret"} {
		if strings.Contains(got, secret) {
			t.Fatalf("nats secret %q should not be marshaled: %s", secret, got)
		}
	}
}

func validSingleNatsConfig() NatsConfig {
	return NatsConfig{
		Server: NatsServerConfig{
			ServerName:         "tio-node-1",
			ClusterName:        "tio",
			Port:               4222,
			ClusterPort:        6222,
			MqttPort:           1883,
			WsPort:             8083,
			StoreDir:           "./data/nats/tio-node-1",
			JetStreamMaxMemory: 268435456,
			JetStreamMaxStore:  1073741824,
			MqttStreamReplicas: 1,
			PresenceReplicas:   1,
			ClusterUser:        "$tio-route",
			ClusterPassword:    "public",
		},
		AppClient:     NatsClientConfig{User: "$tio-app", Password: "public"},
		SystemClient:  NatsClientConfig{User: "$tio-sys", Password: "public"},
		MqttPublisher: NatsClientConfig{User: "$tio-pub", Password: "public"},
	}
}

func TestValidateNatsConfig_ValidSingleNode(t *testing.T) {
	cfg := validSingleNatsConfig()
	if err := ValidateNatsConfig(cfg, DBSqlite); err != nil {
		t.Fatalf("expected valid single-node config, got: %v", err)
	}
}

func TestValidateNatsConfig_ValidMultiNodeWithMySQL(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.Routes = []string{"nats://node-2:6222", "nats://node-3:6222"}
	cfg.Server.MqttStreamReplicas = 3
	cfg.Server.PresenceReplicas = 3

	if err := ValidateNatsConfig(cfg, DBMySQL); err != nil {
		t.Fatalf("expected valid multi-node config with mysql, got: %v", err)
	}
}

func TestValidateNatsConfig_EmptyServerName(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.ServerName = ""

	err := ValidateNatsConfig(cfg, DBSqlite)
	if err == nil {
		t.Fatal("expected error for empty serverName")
	}
	if !strings.Contains(err.Error(), "serverName") {
		t.Fatalf("expected serverName in error, got: %v", err)
	}
}

func TestValidateNatsConfig_EmptyClusterName(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.ClusterName = ""

	err := ValidateNatsConfig(cfg, DBSqlite)
	if err == nil {
		t.Fatal("expected error for empty clusterName")
	}
}

func TestValidateNatsConfig_MultiNodeWithSQLite(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.Routes = []string{"nats://node-2:6222"}
	cfg.Server.MqttStreamReplicas = 3
	cfg.Server.PresenceReplicas = 3

	err := ValidateNatsConfig(cfg, DBSqlite)
	if err == nil {
		t.Fatal("expected error for multi-node with sqlite")
	}
	if !strings.Contains(err.Error(), "sqlite") {
		t.Fatalf("expected sqlite in error, got: %v", err)
	}
}

func TestValidateNatsConfig_InvalidReplicaCountSingleNode(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.MqttStreamReplicas = 3

	err := ValidateNatsConfig(cfg, DBSqlite)
	if err == nil {
		t.Fatal("expected error for invalid mqttStreamReplicas on single node")
	}
}

func TestValidateNatsConfig_InvalidReplicaCountMultiNode(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.Routes = []string{"nats://node-2:6222"}
	cfg.Server.MqttStreamReplicas = 1
	cfg.Server.PresenceReplicas = 3

	err := ValidateNatsConfig(cfg, DBMySQL)
	if err == nil {
		t.Fatal("expected error for invalid mqttStreamReplicas on multi-node")
	}
}

func TestValidateNatsConfig_TLSUsesConfiguredMqttPort(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.MqttPort = 1883
	cfg.Server.MqttTLS = NatsTLSConfig{
		CertFile: "/path/cert.pem",
		KeyFile:  "/path/key.pem",
		CAFile:   "/path/ca.pem",
	}

	err := ValidateNatsConfig(cfg, DBSqlite)
	if err != nil {
		t.Fatalf("expected MQTT TLS on the configured listener port to be valid: %v", err)
	}
}

func TestValidateNatsConfig_IncompleteRouteTLS(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.RouteTLS = NatsTLSConfig{
		CertFile: "/path/cert.pem",
	}

	err := ValidateNatsConfig(cfg, DBSqlite)
	if err == nil {
		t.Fatal("expected error for incomplete route TLS")
	}
	if !strings.Contains(err.Error(), "routeTls") {
		t.Fatalf("expected routeTls in error, got: %v", err)
	}
}

func TestValidateNatsConfig_EmptyClientUser(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*NatsConfig)
		field  string
	}{
		{"empty appClient user", func(c *NatsConfig) { c.AppClient.User = "" }, "appClient"},
		{"empty systemClient user", func(c *NatsConfig) { c.SystemClient.User = "" }, "systemClient"},
		{"empty mqttPublisher user", func(c *NatsConfig) { c.MqttPublisher.User = "" }, "mqttPublisher"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validSingleNatsConfig()
			tt.mutate(&cfg)
			err := ValidateNatsConfig(cfg, DBSqlite)
			if err == nil {
				t.Fatalf("expected error for %s", tt.field)
			}
			if !strings.Contains(err.Error(), tt.field) {
				t.Fatalf("expected %s in error, got: %v", tt.field, err)
			}
		})
	}
}

func TestValidateNatsConfig_EmptyStoreDir(t *testing.T) {
	cfg := validSingleNatsConfig()
	cfg.Server.StoreDir = ""

	err := ValidateNatsConfig(cfg, DBSqlite)
	if err == nil {
		t.Fatal("expected error for empty storeDir")
	}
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

func TestValidateNatsConfigRejectsEmptyPasswords(t *testing.T) {
	cfg, err := LoadConfigFile("../config.yaml")
	require.NoError(t, err)
	n := cfg.Connector.Nats
	require.NoError(t, ValidateNatsConfig(n, DBMySQL))

	n.SuperUsers = append(n.SuperUsers, UserPassword{Name: "empty", Password: ""})
	require.Error(t, ValidateNatsConfig(n, DBMySQL))

	n = cfg.Connector.Nats
	n.AppClient.Password = ""
	require.Error(t, ValidateNatsConfig(n, DBMySQL))

	n = cfg.Connector.Nats
	n.SystemClient.Password = ""
	require.Error(t, ValidateNatsConfig(n, DBMySQL))

	n = cfg.Connector.Nats
	n.MqttPublisher.Password = ""
	require.Error(t, ValidateNatsConfig(n, DBMySQL))
}
