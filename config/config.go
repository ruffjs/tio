package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"ruff.io/tio"

	_ "embed"

	"github.com/spf13/viper"
	"ruff.io/tio/db/mysql"
	"ruff.io/tio/db/sqlite"
)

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

	// Connector type

	// ConnectorEmqx EMQX MQTT broker
	ConnectorEmqx = "emqx"
	// ConnectorMqttEmbed MQTT broker embedded in tio
	ConnectorMqttEmbed = "embed"
	// ConnectorNats NATS connector
	ConnectorNats = "nats"

	// NATS connector modes
	NatsModeEmbedded = "embedded"
	NatsModeExternal = "external"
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
	Storage           InnerMqttStorage `json:"storage"`
	SuperUsers        []UserPassword   `json:"superUsers"`
	MaximumInflight   uint16           `json:"maximumInflight"`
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
	} `json:"db"`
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
		DeltaRetryEnabled *bool    `json:"deltaRetryEnabled"`
	} `json:"shadow"`
	Pprof struct {
		Port    int  `json:"port"`
		Enabled bool `json:"enabled"`
	} `json:"pprof"`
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
	if main.InConfig("connector.nats") {
		return Config{}, fmt.Errorf("move connector.nats to a separate YAML file and reference it with connector.natsConfigFile")
	}
	if main.InConfig("protocol.encoding") {
		return Config{}, fmt.Errorf("rename protocol.encoding to protocol.defaultEncoding; Thing.payloadEncoding takes precedence in every mode")
	}

	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(bytes.NewReader(defaultConfigYaml)); err != nil {
		return Config{}, fmt.Errorf("read defaults: %w", err)
	}
	nats := viper.New()
	nats.SetConfigType("yaml")
	if err := nats.ReadConfig(bytes.NewReader(tio.DefaultNatsConfigYaml)); err != nil {
		return Config{}, fmt.Errorf("read NATS defaults: %w", err)
	}
	if err := v.MergeConfigMap(main.AllSettings()); err != nil {
		return Config{}, fmt.Errorf("merge main config: %w", err)
	}
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode main config: %w", err)
	}
	if filename := cfg.Connector.NatsConfigFile; filename != "" {
		if !filepath.IsAbs(filename) {
			filename = filepath.Join(filepath.Dir(main.ConfigFileUsed()), filename)
		}
		data, err := os.ReadFile(filename)
		if err != nil {
			return Config{}, fmt.Errorf("read NATS config %q: %w", filename, err)
		}
		if err := nats.MergeConfig(bytes.NewReader(data)); err != nil {
			return Config{}, fmt.Errorf("read NATS config %q: %w", filename, err)
		}
		cfg.Connector.NatsConfigFile = filename
	}
	if err := nats.UnmarshalExact(&cfg.Connector.Nats); err != nil {
		return Config{}, fmt.Errorf("decode NATS config: %w", err)
	}
	if cfg.Connector.Typ == ConnectorNats {
		if err := ValidateNatsConfig(cfg.Connector.Nats, cfg.DB.Typ); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

type Connector struct {
	Typ              string            `json:"type" mapstructure:"type"`
	PresenceRetained bool              `json:"presenceRetained" mapstructure:"presenceRetained"`
	MqttClient       MqttClientConfig  `json:"mqttClient"`
	MqttBroker       InnerMqttBroker   `json:"mqttBroker"`
	Emqx             EmqxAdapterConfig `json:"emqx"`
	NatsConfigFile   string            `json:"natsConfigFile"`
	Nats             NatsConfig        `json:"nats" mapstructure:"-"`
}

type MqttClientConfig struct {
	ClientId     string     `json:"clientId"`
	Host         string     `json:"host"`
	Port         int        `json:"port"`
	User         string     `json:"user"`
	Password     string     `json:"-"`
	WillTopic    string     `json:"WillTopic"`
	WillPayload  string     `json:"willPayload"`
	CleanSession *bool      `json:"cleanSession"`
	TLS          *TLSConfig `json:"tls,omitzero"`
}

type TLSConfig struct {
	CAFile             string `json:"caFile" mapstructure:"caFile"`
	CertFile           string `json:"certFile" mapstructure:"certFile"`
	KeyFile            string `json:"keyFile" mapstructure:"keyFile"`
	ServerName         string `json:"serverName" mapstructure:"serverName"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify" mapstructure:"insecureSkipVerify"`
}

type EmqxAdapterConfig struct {
	ApiPrefix   string `json:"apiPrefix"` // like http://localhost:18083
	ApiUser     string `json:"apiUser"`
	ApiPassword string `json:"-"`
}

type NatsConfig struct {
	Mode          string             `json:"mode"`
	Server        NatsServerConfig   `json:"server"`
	External      NatsExternalConfig `json:"external"`
	AppClient     NatsClientConfig   `json:"appClient"`
	SystemClient  NatsClientConfig   `json:"systemClient"`
	AuthClient    NatsClientConfig   `json:"authClient"`
	MqttPublisher NatsClientConfig   `json:"mqttPublisher"`
	SuperUsers    []UserPassword     `json:"superUsers"`
}

func (c NatsConfig) IsExternal() bool {
	return c.Mode == NatsModeExternal
}

func (c NatsConfig) EffectiveDefaultMaxConsumers() int {
	if c.IsExternal() {
		return c.External.JetStreamDefaultMaxConsumers
	}
	return c.Server.JetStreamDefaultMaxConsumers
}

type NatsExternalConfig struct {
	URLs                         []string `json:"urls"`
	MqttURL                      string   `json:"mqttUrl"`
	AuthIssuerSeed               string   `json:"-"`
	AuthIssuerSeedFile           string   `json:"authIssuerSeedFile"`
	AuthXKeySeed                 string   `json:"-"`
	AuthXKeySeedFile             string   `json:"authXKeySeedFile"`
	PresenceReplicas             int      `json:"presenceReplicas"`
	JetStreamDefaultMaxConsumers int      `json:"jetStreamDefaultMaxConsumers"`
	AuthConcurrency              int      `json:"authConcurrency"`
	ReconcileIntervalSec         int      `json:"reconcileIntervalSec"`
	InstanceID                   string   `json:"instanceId"`
}

type NatsServerConfig struct {
	ServerName         string        `json:"serverName"`
	ClusterName        string        `json:"clusterName"`
	Port               int           `json:"port"`
	ClusterPort        int           `json:"clusterPort"`
	ClusterAdvertise   string        `json:"clusterAdvertise"`
	Routes             []string      `json:"routes"`
	MqttPort           int           `json:"mqttPort"`
	WsPort             int           `json:"wsPort"`
	MonitorPort        int           `json:"monitorPort"`
	StoreDir           string        `json:"storeDir"`
	JetStreamMaxMemory int64         `json:"jetStreamMaxMemory"`
	JetStreamMaxStore  int64         `json:"jetStreamMaxStore"`
	MqttStreamReplicas int           `json:"mqttStreamReplicas"`
	PresenceReplicas   int           `json:"presenceReplicas"`
	ClusterUser        string        `json:"clusterUser"`
	ClusterPassword    string        `json:"-"`
	ClientTLS          NatsTLSConfig `json:"clientTls"`
	MqttTLS            NatsTLSConfig `json:"mqttTls"`
	WebsocketTLS       NatsTLSConfig `json:"websocketTls"`
	RouteTLS           NatsTLSConfig `json:"routeTls"`

	JetStreamDefaultMaxConsumers int  `json:"jetStreamDefaultMaxConsumers"`
	MqttConsumerMemoryStorage    bool `json:"mqttConsumerMemoryStorage"`
	MqttDowngradeSubToQos0       bool `json:"mqttDowngradeSubToQos0"`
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
	CAFile     string `json:"caFile"`
	CertFile   string `json:"certFile"`
	KeyFile    string `json:"keyFile"`
	ServerName string `json:"serverName"`
}

func ValidateNatsConfig(cfg NatsConfig, dbType string) error {
	switch cfg.Mode {
	case "", NatsModeEmbedded:
		return validateEmbeddedNatsConfig(cfg, dbType)
	case NatsModeExternal:
		return validateExternalNatsConfig(cfg)
	default:
		return fmt.Errorf("nats mode must be %q or %q, got %q", NatsModeEmbedded, NatsModeExternal, cfg.Mode)
	}
}

func validateExternalNatsConfig(cfg NatsConfig) error {
	ext := cfg.External
	if len(ext.URLs) == 0 {
		return fmt.Errorf("nats external.urls must not be empty")
	}
	for i, u := range ext.URLs {
		if u == "" {
			return fmt.Errorf("nats external.urls[%d] must not be empty", i)
		}
	}
	if ext.MqttURL == "" {
		return fmt.Errorf("nats external.mqttUrl must not be empty")
	}
	if ext.AuthIssuerSeed == "" && ext.AuthIssuerSeedFile == "" {
		return fmt.Errorf("nats external requires authIssuerSeed or authIssuerSeedFile")
	}
	switch ext.PresenceReplicas {
	case 0, 1, 3:
	default:
		return fmt.Errorf("nats external.presenceReplicas must be 1 or 3, got %d", ext.PresenceReplicas)
	}
	if ext.JetStreamDefaultMaxConsumers < -1 {
		return fmt.Errorf("nats external.jetStreamDefaultMaxConsumers must be -1, 0, or positive")
	}
	if ext.AuthConcurrency < 0 {
		return fmt.Errorf("nats external.authConcurrency must be 0 (default) or positive, got %d", ext.AuthConcurrency)
	}
	if ext.ReconcileIntervalSec < 0 {
		return fmt.Errorf("nats external.reconcileIntervalSec must be 0 (default) or positive, got %d", ext.ReconcileIntervalSec)
	}
	if cfg.AppClient.User == "" || cfg.AppClient.Password == "" {
		return fmt.Errorf("nats appClient user and password must not be empty")
	}
	if cfg.SystemClient.User == "" || cfg.SystemClient.Password == "" {
		return fmt.Errorf("nats systemClient user and password must not be empty")
	}
	if cfg.AuthClient.User == "" || cfg.AuthClient.Password == "" {
		return fmt.Errorf("nats authClient user and password must not be empty")
	}
	if cfg.MqttPublisher.User == "" || cfg.MqttPublisher.Password == "" {
		return fmt.Errorf("nats mqttPublisher user and password must not be empty")
	}
	for _, u := range cfg.SuperUsers {
		if u.Name == "" {
			return fmt.Errorf("nats superUsers[].name must not be empty")
		}
		if u.Password == "" {
			return fmt.Errorf("nats superUsers[%q].password must not be empty", u.Name)
		}
	}
	return nil
}

func validateEmbeddedNatsConfig(cfg NatsConfig, dbType string) error {
	s := cfg.Server
	isMultiNode := len(s.Routes) > 0

	if s.ServerName == "" {
		return fmt.Errorf("nats server.serverName must not be empty")
	}
	if s.ClusterName == "" {
		return fmt.Errorf("nats server.clusterName must not be empty")
	}

	if isMultiNode && dbType == DBSqlite {
		return fmt.Errorf("nats multi-node routes are not supported with sqlite database")
	}

	if s.StoreDir == "" {
		return fmt.Errorf("nats server.storeDir must not be empty when JetStream is used")
	}
	if s.JetStreamDefaultMaxConsumers < -1 {
		return fmt.Errorf("nats server.jetStreamDefaultMaxConsumers must be -1, 0, or positive")
	}

	if !isMultiNode {
		if s.MqttStreamReplicas != 1 {
			return fmt.Errorf("nats single-node mqttStreamReplicas must be 1, got %d", s.MqttStreamReplicas)
		}
		if s.PresenceReplicas != 1 {
			return fmt.Errorf("nats single-node presenceReplicas must be 1, got %d", s.PresenceReplicas)
		}
	} else {
		if s.MqttStreamReplicas != 3 {
			return fmt.Errorf("nats multi-node mqttStreamReplicas must be 3, got %d", s.MqttStreamReplicas)
		}
		if s.PresenceReplicas != 3 {
			return fmt.Errorf("nats multi-node presenceReplicas must be 3, got %d", s.PresenceReplicas)
		}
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
	if cfg.MqttPublisher.User == "" {
		return fmt.Errorf("nats mqttPublisher.user must not be empty")
	}
	if cfg.MqttPublisher.Password == "" {
		return fmt.Errorf("nats mqttPublisher.password must not be empty")
	}
	for _, u := range cfg.SuperUsers {
		if u.Name == "" {
			return fmt.Errorf("nats superUsers[].name must not be empty")
		}
		if u.Password == "" {
			return fmt.Errorf("nats superUsers[%q].password must not be empty", u.Name)
		}
	}

	return nil
}

func natsTLSEmpty(t NatsTLSConfig) bool {
	return t.CertFile == "" && t.KeyFile == "" && t.CAFile == ""
}

var GlobalCtxCancel context.CancelFunc
