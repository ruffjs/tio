package config

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"ruff.io/tio"

	_ "embed"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
	"ruff.io/tio/db/mysql"
	"ruff.io/tio/db/sqlite"
)

var natsDecodeHook = viper.DecodeHook(mapstructure.ComposeDecodeHookFunc(
	mapstructure.StringToTimeDurationHookFunc(),
	mapstructure.StringToSliceHookFunc(","),
	mapstructure.TextUnmarshallerHookFunc(),
))

var (
	Version   = ""
	GitCommit = ""

	defaultConfigYaml []byte
)

func init() {
	defaultConfigYaml = tio.DefaultConfigYaml
}

const (
	// DBSqlite DB type
	DBSqlite = "sqlite"
	DBMySQL  = "mysql"
)

type UserPassword struct {
	Name     string `json:"name"`
	Password string `json:"-"`
}

type Redis struct {
	Addr      string `json:"redis"`
	Password  string `json:"-"`
	DB        int    `json:"db"`
	KeyPrefix string `json:"keyPrefix"`
}

type InnerMqttStorage struct {
	Type     string `json:"type"`
	FilePath string `json:"filePath"`
	Redis    Redis  `json:"redis"`
}

type InnerMqttBroker struct {
	TcpPort           int              `json:"tcpPort"`
	TcpSslPort        int              `json:"tcpSslPort"`
	WsPort            int              `json:"wsPort"`
	WssPort           int              `json:"wssPort"`
	PublicTcpPort     *int             `json:"publicTcpPort"`
	PublicTcpSslPort  *int             `json:"publicTcpSslPort"`
	PublicWsPort      *int             `json:"publicWsPort"`
	PublicWssPort     *int             `json:"publicWssPort"`
	CertFile          string           `json:"-" mapstructure:"certFile"`
	KeyFile           string           `json:"-" mapstructure:"keyFile"`
	ClientCAFile      string           `json:"-" mapstructure:"clientCaFile"`
	RequireClientCert bool             `json:"requireClientCert" mapstructure:"requireClientCert"`
	Storage           InnerMqttStorage `json:"-" mapstructure:"storage"`
	SuperUsers        []UserPassword   `json:"superUsers"`
	MaximumInflight   uint16           `json:"maximumInflight"`
	PresenceTopics    string           `json:"presenceTopics" mapstructure:"presenceTopics"`
}

const (
	PresenceTopicsAuto     = "auto"
	PresenceTopicsLegacy   = "legacy"
	PresenceTopicsEvent    = "event"
	PresenceTopicsDisabled = "disabled"
)

// ResolvePresenceTopics validates connector.mqttBroker.presenceTopics and
// resolves "auto" (or empty) to the concrete emission policy for the given
// protocol mode and cluster toggle.
func ResolvePresenceTopics(raw, protocolMode string, clusterEnabled bool) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		mode = PresenceTopicsAuto
	}
	switch mode {
	case PresenceTopicsAuto:
		if clusterEnabled || strings.ToLower(strings.TrimSpace(protocolMode)) == "simple" {
			return PresenceTopicsDisabled, nil
		}
		return PresenceTopicsLegacy, nil
	case PresenceTopicsLegacy:
		if clusterEnabled {
			return "", fmt.Errorf("connector.mqttBroker.presenceTopics=%q is not supported when cluster.enabled=true; use %q, %q, or %q",
				PresenceTopicsLegacy, PresenceTopicsAuto, PresenceTopicsEvent, PresenceTopicsDisabled)
		}
		return PresenceTopicsLegacy, nil
	case PresenceTopicsEvent, PresenceTopicsDisabled:
		return mode, nil
	default:
		return "", fmt.Errorf("connector.mqttBroker.presenceTopics must be %q, %q, %q, or %q, got %q",
			PresenceTopicsAuto, PresenceTopicsLegacy, PresenceTopicsEvent, PresenceTopicsDisabled, raw)
	}
}

type Protocol struct {
	DefaultEncoding string `json:"defaultEncoding" mapstructure:"defaultEncoding"`
	Mode            string `json:"mode" mapstructure:"mode"`
}

func (p Protocol) Validate() error {
	switch p.DefaultEncoding {
	case "json", "cbor":
	default:
		return fmt.Errorf("protocol.defaultEncoding must be 'json' or 'cbor', got %q", p.DefaultEncoding)
	}
	switch p.Mode {
	case "legacy", "simple", "dual":
	default:
		return fmt.Errorf("protocol.mode must be 'legacy', 'simple' or 'dual', got %q", p.Mode)
	}
	return nil
}

type Config struct {
	Log struct {
		Level string `json:"level,omitzero"`
	} `json:"log"`
	API struct {
		Port      int          `json:"port"`
		Cors      bool         `json:"cors"`
		BasicAuth UserPassword `json:"basicAuth"`
	} `json:"api"`
	DB struct {
		Typ    string        `json:"type" mapstructure:"type"`
		Mysql  mysql.Config  `json:"mysql"`
		Sqlite sqlite.Config `json:"sqlite"`
	} `json:"-" mapstructure:"db"`
	Auth struct {
		// AllowPasswordBootstrap lets a thing with an empty AuthValue store the
		// first password it presents. Off by default.
		AllowPasswordBootstrap bool `json:"allowPasswordBootstrap"`
	} `json:"auth"`
	Connector       Connector `json:"connector"`
	Protocol        Protocol  `json:"protocol"`
	ProvisionSecret string    `json:"-"`
	Shadow          struct {
		IgnoreMetadataFor []string `json:"ignoreMetadataFor"`
	} `json:"shadow"`
	Pprof struct {
		Port    int  `json:"port"`
		Enabled bool `json:"enabled"`
	} `json:"pprof"`
	// Nats is decoded separately from config-nats.default.yaml and the main
	// config's nats block; see loadNats.
	Nats    NatsConfig    `json:"nats" mapstructure:"-"`
	Cluster ClusterConfig `json:"cluster" mapstructure:"cluster"`
}

type Duration time.Duration

func (d Duration) Duration() time.Duration { return time.Duration(d) }

func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(strings.TrimSpace(string(text)))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

type ClusterConfig struct {
	Enabled           bool     `json:"enabled" mapstructure:"enabled"`
	NodeID            string   `json:"nodeId" mapstructure:"nodeId"`
	PresenceReplicas  int      `json:"presenceReplicas" mapstructure:"presenceReplicas"`
	KickTimeout       Duration `json:"kickTimeout" mapstructure:"kickTimeout"`
	MethodRespTTL     Duration `json:"methodRespTTL" mapstructure:"methodRespTTL"`
	BroadcastDownlink bool     `json:"broadcastDownlink" mapstructure:"broadcastDownlink"`
	HeartbeatInterval Duration `json:"heartbeatInterval" mapstructure:"heartbeatInterval"`
	LeaseTTL          Duration `json:"leaseTTL" mapstructure:"leaseTTL"`
	ReconcileInterval Duration `json:"reconcileInterval" mapstructure:"reconcileInterval"`
	ReconcileWorkers  int      `json:"reconcileWorkers" mapstructure:"reconcileWorkers"`
}

func ReadConfig() Config {
	v := viper.New()
	v.SetConfigName("config")
	v.SetConfigType("yaml")
	v.AddConfigPath("/etc/tio/")
	v.AddConfigPath("$HOME/.tio")
	v.AddConfigPath(".")
	cfg, err := loadConfig(v)
	if err != nil {
		log.Fatalf("Error read config file: %v", err)
	}
	return cfg
}

// LoadConfigFile loads a main config and its optional NATS file.
func LoadConfigFile(filename string) (Config, error) {
	v := viper.New()
	v.SetConfigFile(filename)
	return loadConfig(v)
}

func loadConfig(main *viper.Viper) (Config, error) {
	if err := main.ReadInConfig(); err != nil {
		if _, ok := errors.AsType[viper.ConfigFileNotFoundError](err); !ok {
			return Config{}, fmt.Errorf("read main config: %w", err)
		}
	}
	if main.InConfig("protocol.encoding") {
		return Config{}, fmt.Errorf("rename protocol.encoding to protocol.defaultEncoding; Thing.payloadEncoding takes precedence in every mode")
	}
	if err := rejectLegacyConfig(main); err != nil {
		return Config{}, err
	}

	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(bytes.NewReader(defaultConfigYaml)); err != nil {
		return Config{}, fmt.Errorf("read defaults: %w", err)
	}
	if err := v.MergeConfigMap(main.AllSettings()); err != nil {
		return Config{}, fmt.Errorf("merge main config: %w", err)
	}
	var cfg Config
	if err := v.Unmarshal(&cfg, natsDecodeHook); err != nil {
		return Config{}, fmt.Errorf("decode main config: %w", err)
	}

	if err := validateMqttBroker(cfg.Connector.MqttBroker); err != nil {
		return Config{}, err
	}
	if err := loadNats(main, &cfg); err != nil {
		return Config{}, err
	}
	if err := validateMqttBrokerSuperUsers(cfg.Connector.MqttBroker.SuperUsers); err != nil {
		return Config{}, err
	}
	if err := ValidateClusterConfig(cfg.Cluster, cfg.Nats); err != nil {
		return Config{}, err
	}
	if _, err := ResolvePresenceTopics(cfg.Connector.MqttBroker.PresenceTopics, cfg.Protocol.Mode, cfg.Cluster.Enabled); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// rejectLegacyConfig turns removed keys into explicit migration errors instead
// of silently starting with NATS or device ingress disabled.
func rejectLegacyConfig(v *viper.Viper) error {
	removed := []struct{ key, msg string }{
		{"connector.type", "connector.type has been removed; devices connect through the embedded comqtt broker configured under connector.mqttBroker"},
		{"connector.natsConfigFile", "move connector.natsConfigFile to nats.configFile"},
		{"connector.nats", "move connector.nats to the top-level nats block"},
		{"nats.server.mqttPort", "move nats.server.mqttPort to connector.mqttBroker.tcpPort"},
		{"nats.server.wsPort", "move nats.server.wsPort to connector.mqttBroker.wsPort"},
		{"nats.server.mqttTls", "move nats.server.mqttTls to connector.mqttBroker.certFile, keyFile, clientCaFile and requireClientCert"},
		{"nats.server.mqttStreamReplicas", "remove nats.server.mqttStreamReplicas; the bridge stream is configured under nats.jetStream"},
		{"nats.server.presenceReplicas", "remove nats.server.presenceReplicas; presence is no longer stored in NATS"},
		{"nats.mqttPublisher", "remove nats.mqttPublisher; the bridge uses nats.appClient"},
		{"nats.superUsers", "move nats.superUsers to connector.mqttBroker.superUsers"},
	}
	for _, r := range removed {
		if v.InConfig(r.key) {
			return fmt.Errorf("%s is no longer supported: %s", r.key, r.msg)
		}
	}
	return nil
}

// loadNats decodes the NATS config by merging, in order: the embedded NATS
// defaults, the main config's nats block, then (optionally) the file referenced
// by nats.configFile (resolved relative to the main config file).
func loadNats(main *viper.Viper, cfg *Config) error {
	nats := viper.New()
	nats.SetConfigType("yaml")
	if err := nats.ReadConfig(bytes.NewReader(tio.DefaultNatsConfigYaml)); err != nil {
		return fmt.Errorf("read NATS defaults: %w", err)
	}
	// The defaults are wrapped under a top-level "nats" key, mirroring the main
	// config's nats section.
	if sub := nats.Sub("nats"); sub != nil {
		nats = sub
	} else {
		return fmt.Errorf("NATS defaults missing top-level nats key")
	}

	if sub := main.Sub("nats"); sub != nil {
		if err := nats.MergeConfigMap(sub.AllSettings()); err != nil {
			return fmt.Errorf("merge nats config: %w", err)
		}
	}

	if err := nats.UnmarshalExact(&cfg.Nats, natsDecodeHook); err != nil {
		return fmt.Errorf("decode NATS config: %w", err)
	}

	if filename := cfg.Nats.ConfigFile; filename != "" {
		if !filepath.IsAbs(filename) {
			filename = filepath.Join(filepath.Dir(main.ConfigFileUsed()), filename)
		}
		data, err := os.ReadFile(filename)
		if err != nil {
			return fmt.Errorf("read NATS config %q: %w", filename, err)
		}
		// The referenced file uses the same wrapped shape as the defaults.
		file := viper.New()
		file.SetConfigType("yaml")
		if err := file.ReadConfig(bytes.NewReader(data)); err != nil {
			return fmt.Errorf("read NATS config %q: %w", filename, err)
		}
		if sub := file.Sub("nats"); sub != nil {
			if err := nats.MergeConfigMap(sub.AllSettings()); err != nil {
				return fmt.Errorf("read NATS config %q: %w", filename, err)
			}
		} else {
			return fmt.Errorf("read NATS config %q: missing top-level nats key", filename)
		}
		if err := nats.UnmarshalExact(&cfg.Nats, natsDecodeHook); err != nil {
			return fmt.Errorf("decode NATS config: %w", err)
		}
		cfg.Nats.ConfigFile = filename
	}

	if cfg.Nats.Enabled {
		if err := ValidateNatsConfig(cfg.Nats, cfg.DB.Typ); err != nil {
			return err
		}
	}
	return nil
}

type Connector struct {
	MqttBroker InnerMqttBroker `json:"mqttBroker"`
}

type NatsConfig struct {
	Enabled      bool                  `json:"enabled" mapstructure:"enabled"`
	Mode         string                `json:"mode" mapstructure:"mode"`
	URL          string                `json:"-" mapstructure:"url"`
	ConfigFile   string                `json:"configFile" mapstructure:"configFile"`
	Server       NatsServerConfig      `json:"server" mapstructure:"server"`
	AppClient    NatsClientConfig      `json:"appClient" mapstructure:"appClient"`
	SystemClient NatsClientConfig      `json:"systemClient" mapstructure:"systemClient"`
	JetStream    NatsJetStreamConfig   `json:"jetStream" mapstructure:"jetStream"`
	BridgeQueue  NatsBridgeQueueConfig `json:"bridgeQueue" mapstructure:"bridgeQueue"`
}

type NatsBridgeQueueConfig struct {
	MaxMessages int      `json:"maxMessages" mapstructure:"maxMessages"`
	MaxBytes    ByteSize `json:"maxBytes" mapstructure:"maxBytes"`
	MaxInflight int      `json:"maxInflight" mapstructure:"maxInflight"`
}

type NatsJetStreamConfig struct {
	Enabled             bool   `json:"enabled" mapstructure:"enabled"`
	StoreDir            string `json:"storeDir" mapstructure:"storeDir"`
	MaxMemory           int64  `json:"maxMemory" mapstructure:"maxMemory"`
	MaxStore            int64  `json:"maxStore" mapstructure:"maxStore"`
	MaxAgeSeconds       int64  `json:"maxAgeSeconds" mapstructure:"maxAgeSeconds"`
	MaxMsgs             int64  `json:"maxMsgs" mapstructure:"maxMsgs"`
	MaxBytes            int64  `json:"maxBytes" mapstructure:"maxBytes"`
	Replicas            int      `json:"replicas" mapstructure:"replicas"`
	DefaultMaxConsumers int      `json:"defaultMaxConsumers" mapstructure:"defaultMaxConsumers"`
	InitTimeout         Duration `json:"initTimeout,omitzero" mapstructure:"initTimeout"`
}

type NatsServerConfig struct {
	ServerName       string        `json:"serverName"`
	ClusterName      string        `json:"clusterName"`
	Port             int           `json:"port"`
	ClusterPort      int           `json:"clusterPort"`
	ClusterAdvertise string        `json:"clusterAdvertise"`
	Routes           []string      `json:"routes"`
	MonitorPort      int           `json:"monitorPort"`
	ClusterUser      string        `json:"clusterUser"`
	ClusterPassword  string        `json:"-"`
	ClientTLS        NatsTLSConfig `json:"clientTls"`
	RouteTLS         NatsTLSConfig `json:"routeTls"`
}

type NatsTLSConfig struct {
	CertFile          string `json:"certFile"`
	KeyFile           string `json:"keyFile"`
	CAFile            string `json:"caFile"`
	RequireClientCert bool   `json:"requireClientCert"`
}

type NatsClientConfig struct {
	User     string              `json:"user"`
	Password string              `json:"-"`
	TLS      NatsTLSClientConfig `json:"tls"`
}

type NatsTLSClientConfig struct {
	CAFile   string `json:"caFile"`
	CertFile string `json:"certFile"`
	KeyFile  string `json:"keyFile"`
}

type MqttClientConfig struct {
	ClientId     string `json:"clientId"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	User         string `json:"user"`
	Password     string `json:"-"`
	WillTopic    string `json:"WillTopic"`
	WillPayload  string `json:"willPayload"`
	CleanSession *bool  `json:"cleanSession"`
}

func ValidateNatsConfig(cfg NatsConfig, dbType string) error {
	if !cfg.Enabled {
		return nil
	}

	s := cfg.Server
	isMultiNode := len(s.Routes) > 0

	if cfg.BridgeQueue.MaxMessages < 1 {
		return fmt.Errorf("nats bridgeQueue.maxMessages must be >= 1")
	}
	if cfg.BridgeQueue.MaxBytes <= 0 {
		return fmt.Errorf("nats bridgeQueue.maxBytes must be > 0")
	}
	if cfg.BridgeQueue.MaxInflight < 0 {
		return fmt.Errorf("nats bridgeQueue.maxInflight must be >= 0")
	}

	if s.ServerName == "" {
		return fmt.Errorf("nats server.serverName must not be empty")
	}
	if s.ClusterName == "" {
		return fmt.Errorf("nats server.clusterName must not be empty")
	}

	if isMultiNode && dbType == DBSqlite {
		return fmt.Errorf("nats multi-node routes are not supported with sqlite database")
	}

	if cfg.JetStream.Enabled && cfg.JetStream.StoreDir == "" {
		return fmt.Errorf("nats jetStream.storeDir must not be empty when JetStream is enabled")
	}
	if cfg.JetStream.MaxAgeSeconds < 0 {
		return fmt.Errorf("nats jetStream.maxAgeSeconds must be >= 0")
	}
	if cfg.JetStream.MaxMsgs < 0 {
		return fmt.Errorf("nats jetStream.maxMsgs must be >= 0")
	}
	if cfg.JetStream.MaxBytes < 0 {
		return fmt.Errorf("nats jetStream.maxBytes must be >= 0")
	}
	if cfg.JetStream.Enabled && cfg.Mode != "external" && cfg.JetStream.MaxStore > 0 && cfg.JetStream.MaxBytes > cfg.JetStream.MaxStore {
		return fmt.Errorf("nats jetStream.maxBytes (%d) must be <= jetStream.maxStore (%d)", cfg.JetStream.MaxBytes, cfg.JetStream.MaxStore)
	}
	if cfg.JetStream.Replicas < 0 {
		return fmt.Errorf("nats jetStream.replicas must be >= 0")
	}
	if cfg.JetStream.Replicas > 1 && cfg.Mode != "external" && !isMultiNode {
		return fmt.Errorf("nats single-node embedded jetStream.replicas must be <= 1, got %d", cfg.JetStream.Replicas)
	}
	if cfg.JetStream.DefaultMaxConsumers < -1 {
		return fmt.Errorf("nats jetStream.defaultMaxConsumers must be -1, 0, or positive")
	}
	if cfg.JetStream.InitTimeout < 0 {
		return fmt.Errorf("nats jetStream.initTimeout must be >= 0")
	}

	if !natsTLSEmpty(s.RouteTLS) {
		if s.RouteTLS.CAFile == "" || s.RouteTLS.CertFile == "" || s.RouteTLS.KeyFile == "" {
			return fmt.Errorf("nats routeTls requires caFile, certFile, and keyFile to all be set")
		}
	}

	if cfg.AppClient.User == "" {
		return fmt.Errorf("nats appClient.user must not be empty")
	}
	if cfg.AppClient.Password == "" {
		return fmt.Errorf("nats appClient.password must not be empty")
	}
	if cfg.SystemClient.User == "" {
		return fmt.Errorf("nats systemClient.user must not be empty")
	}
	if cfg.SystemClient.Password == "" {
		return fmt.Errorf("nats systemClient.password must not be empty")
	}

	return nil
}

func natsTLSEmpty(t NatsTLSConfig) bool {
	return t.CertFile == "" && t.KeyFile == "" && t.CAFile == ""
}

// validateMqttBroker fails fast on TLS settings that would otherwise be
// silently ignored: a required client cert without a CA, or a TLS port with no
// certificate/key.
func validateMqttBroker(b InnerMqttBroker) error {
	if b.RequireClientCert && b.ClientCAFile == "" {
		return fmt.Errorf("connector.mqttBroker.requireClientCert requires connector.mqttBroker.clientCaFile")
	}
	if b.TcpSslPort > 0 && (b.CertFile == "" || b.KeyFile == "") {
		return fmt.Errorf("connector.mqttBroker.tcpSslPort requires connector.mqttBroker.certFile and keyFile")
	}
	if b.WssPort > 0 && (b.CertFile == "" || b.KeyFile == "") {
		return fmt.Errorf("connector.mqttBroker.wssPort requires connector.mqttBroker.certFile and keyFile")
	}
	return nil
}

func validateMqttBrokerSuperUsers(users []UserPassword) error {
	for _, u := range users {
		if u.Name == "" {
			return fmt.Errorf("connector.mqttBroker.superUsers[].name must not be empty")
		}
		if u.Password == "" {
			return fmt.Errorf("connector.mqttBroker.superUsers[%q].password must not be empty", u.Name)
		}
		// Thing ids cannot start with '$', so only '$'-prefixed names are
		// unambiguous super users in the name-based ACL.
		if !strings.HasPrefix(u.Name, "$") {
			return fmt.Errorf("connector.mqttBroker.superUsers[%q].name must start with '$' to avoid colliding with a thing id", u.Name)
		}
	}
	return nil
}

func ValidateClusterConfig(cfg ClusterConfig, natsCfg NatsConfig) error {
	if !cfg.Enabled {
		return nil
	}
	if !natsCfg.Enabled {
		return fmt.Errorf("cluster.enabled requires nats.enabled=true")
	}
	if !natsCfg.JetStream.Enabled {
		return fmt.Errorf("cluster.enabled requires nats.jetStream.enabled=true")
	}
	explicitNodeID := strings.TrimSpace(cfg.NodeID)
	if natsCfg.Mode == "external" {
		if explicitNodeID == "" {
			return fmt.Errorf("cluster.nodeId must be explicitly set when cluster.enabled=true and nats.mode=external")
		}
		if !validClusterNodeID(explicitNodeID) {
			return fmt.Errorf("cluster.nodeId %q must be a single NATS subject token without '.', '*', '>', '/', or whitespace", explicitNodeID)
		}
	} else {
		nodeID := cmp.Or(explicitNodeID, strings.TrimSpace(natsCfg.Server.ServerName))
		if nodeID != "" && !validClusterNodeID(nodeID) {
			return fmt.Errorf("cluster.nodeId %q must be a single NATS subject token without '.', '*', '>', '/', or whitespace", nodeID)
		}
	}
	if cfg.PresenceReplicas < 0 {
		return fmt.Errorf("cluster.presenceReplicas must be >= 0")
	}
	if cfg.PresenceReplicas > 1 && natsCfg.Mode != "external" && len(natsCfg.Server.Routes) == 0 {
		return fmt.Errorf("cluster.presenceReplicas (%d) must be <= 1 for single-node embedded NATS", cfg.PresenceReplicas)
	}
	if cfg.KickTimeout < 0 {
		return fmt.Errorf("cluster.kickTimeout must be >= 0")
	}
	if cfg.MethodRespTTL < 0 {
		return fmt.Errorf("cluster.methodRespTTL must be >= 0")
	}
	if cfg.HeartbeatInterval < 0 {
		return fmt.Errorf("cluster.heartbeatInterval must be >= 0")
	}
	if cfg.LeaseTTL < 0 {
		return fmt.Errorf("cluster.leaseTTL must be >= 0")
	}
	if cfg.ReconcileInterval < 0 {
		return fmt.Errorf("cluster.reconcileInterval must be >= 0")
	}
	if cfg.ReconcileWorkers < 0 {
		return fmt.Errorf("cluster.reconcileWorkers must be >= 0")
	}
	hb := cfg.HeartbeatInterval.Duration()
	if hb == 0 {
		hb = 2 * time.Second
	}
	ttl := cfg.LeaseTTL.Duration()
	if ttl == 0 {
		ttl = 8 * time.Second
	}
	if ttl < 2*hb {
		return fmt.Errorf("cluster.leaseTTL (%s) must be >= 2 * cluster.heartbeatInterval (%s)", ttl, hb)
	}
	return nil
}

func validClusterNodeID(id string) bool {
	if id == "" || strings.ContainsAny(id, ".*>/") {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

var GlobalCtxCancel context.CancelFunc
