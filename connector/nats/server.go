package nats

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"ruff.io/tio/config"
	"ruff.io/tio/metrics"

	server "github.com/nats-io/nats-server/v2/server"
)

const (
	AppAccountName = "TIO_APP"
	SysAccountName = "TIO_SYS"
)

type NatsServer struct {
	server *server.Server
	opts   config.NatsServerConfig
}

type brokerLogger struct{ *slog.Logger }

func (l brokerLogger) Warnf(format string, args ...any) {
	l.Warn(fmt.Sprintf(format, args...))
}

func (l brokerLogger) Errorf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if strings.Contains(msg, "Unable to add JetStream consumer") {
		metrics.MQTTConsumerCreateErrors.Inc()
	}
	l.Error(msg)
}

func (l brokerLogger) Fatalf(format string, args ...any) {
	// The embedding Tio process handles startup failures.
	l.Error(fmt.Sprintf(format, args...), "fatal", true)
}

func (brokerLogger) Noticef(string, ...any) {}
func (brokerLogger) Debugf(string, ...any)  {}
func (brokerLogger) Tracef(string, ...any)  {}

func StartNatsServer(cfg config.NatsServerConfig, authn server.Authentication) (*NatsServer, error) {
	opts, err := buildServerOptions(cfg, authn)
	if err != nil {
		return nil, fmt.Errorf("build server options: %w", err)
	}

	s, err := server.NewServer(opts)
	if err != nil {
		return nil, fmt.Errorf("create nats server: %w", err)
	}

	s.SetLogger(brokerLogger{slog.With("component", "nats")}, false, false)
	s.Start()

	if !s.ReadyForConnections(10 * time.Second) {
		s.Shutdown()
		s.WaitForShutdown()
		return nil, fmt.Errorf("nats server not ready for connections within timeout")
	}

	appAcc, err := s.LookupAccount(AppAccountName)
	if err != nil {
		s.Shutdown()
		s.WaitForShutdown()
		return nil, fmt.Errorf("lookup APP account: %w", err)
	}
	if err := appAcc.EnableJetStream(nil, nil); err != nil {
		s.Shutdown()
		s.WaitForShutdown()
		return nil, fmt.Errorf("enable JetStream on APP account: %w", err)
	}

	return &NatsServer{server: s, opts: cfg}, nil
}

func (s *NatsServer) Shutdown() {
	s.server.Shutdown()
	s.server.WaitForShutdown()
}

func (s *NatsServer) IsRunning() bool {
	return s.server.Running()
}

func (s *NatsServer) ClientURL() string {
	return s.server.ClientURL()
}

func (s *NatsServer) MqttPort() int {
	v, err := s.server.Varz(nil)
	if err != nil {
		return 0
	}
	return v.MQTT.Port
}

func (s *NatsServer) WsPort() int {
	v, err := s.server.Varz(nil)
	if err != nil {
		return 0
	}
	return v.Websocket.Port
}

func (s *NatsServer) Server() *server.Server {
	return s.server
}

func (s *NatsServer) logStartup() {
	v, err := s.server.Varz(nil)
	if err != nil {
		slog.Error("Read NATS startup information", "error", err)
		return
	}
	addr := func(host string, port int) string {
		if port <= 0 {
			return "disabled"
		}
		return net.JoinHostPort(host, strconv.Itoa(port))
	}
	monitor := "disabled"
	if a := s.server.MonitorAddr(); a != nil {
		monitor = a.String()
	}
	cluster := "disabled"
	if a := s.server.ClusterAddr(); a != nil {
		cluster = a.String()
	}
	slog.Info("NATS ready",
		"node", v.Name,
		"mqtt", addr(v.MQTT.Host, v.MQTT.Port), "mqttTLS", !tlsConfigEmpty(s.opts.MqttTLS),
		"websocket", addr(v.Websocket.Host, v.Websocket.Port), "websocketTLS", !v.Websocket.NoTLS && v.Websocket.Port > 0,
		"nats", addr(v.Host, v.Port), "natsTLS", v.TLSRequired,
		"monitor", monitor,
		"storeDir", s.server.StoreDir(),
		"clusterEnabled", s.server.ClusterAddr() != nil, "cluster", cluster)
}

func buildServerOptions(cfg config.NatsServerConfig, authn server.Authentication) (*server.Options, error) {
	opts := &server.Options{
		ServerName:         cfg.ServerName,
		Port:               cfg.Port,
		HTTPPort:           cfg.MonitorPort,
		JetStream:          true,
		NoJetStreamStrict:  true,
		JetStreamMaxMemory: cfg.JetStreamMaxMemory,
		JetStreamMaxStore:  cfg.JetStreamMaxStore,
		JetStreamLimits:    server.JSLimitOpts{DefaultMaxConsumers: cfg.JetStreamDefaultMaxConsumers},
		StoreDir:           cfg.StoreDir,
		NoLog:              true,
		NoSigs:             true,
	}

	isClusterMode := cfg.ClusterPort != 0 || len(cfg.Routes) > 0

	if isClusterMode {
		opts.Cluster = server.ClusterOpts{
			Name:      cfg.ClusterName,
			Port:      cfg.ClusterPort,
			Advertise: cfg.ClusterAdvertise,
		}

		if cfg.ClusterUser != "" {
			opts.Cluster.Username = cfg.ClusterUser
			opts.Cluster.Password = cfg.ClusterPassword
		}

		if len(cfg.Routes) > 0 {
			routes, err := parseRoutes(cfg.Routes, cfg.ClusterUser, cfg.ClusterPassword)
			if err != nil {
				return nil, fmt.Errorf("parse routes: %w", err)
			}
			opts.Routes = routes
		}

		if !tlsConfigEmpty(cfg.RouteTLS) {
			tlsCfg, err := buildTLSConfig(cfg.RouteTLS)
			if err != nil {
				return nil, fmt.Errorf("build route TLS config: %w", err)
			}
			opts.Cluster.TLSConfig = tlsCfg
		}
	}

	if cfg.MqttPort != 0 {
		opts.MQTT = server.MQTTOpts{
			Port:                  cfg.MqttPort,
			StreamReplicas:        cfg.MqttStreamReplicas,
			ConsumerMemoryStorage: cfg.MqttConsumerMemoryStorage,
			DowngradeSubToQoS0:    cfg.MqttDowngradeSubToQos0,
		}
	}

	if cfg.WsPort != 0 {
		wsOpts := server.WebsocketOpts{
			Port: cfg.WsPort,
		}
		if !tlsConfigEmpty(cfg.WebsocketTLS) {
			tlsCfg, err := buildTLSConfig(cfg.WebsocketTLS)
			if err != nil {
				return nil, fmt.Errorf("build WebSocket TLS config: %w", err)
			}
			wsOpts.TLSConfig = tlsCfg
		} else {
			// nats-server requires either TLS or NoTLS=true for WebSocket
			wsOpts.NoTLS = true
		}
		opts.Websocket = wsOpts
	}

	if !tlsConfigEmpty(cfg.ClientTLS) {
		tlsCfg, err := buildTLSConfig(cfg.ClientTLS)
		if err != nil {
			return nil, fmt.Errorf("build client TLS config: %w", err)
		}
		opts.TLSConfig = tlsCfg
		opts.TLS = true
	}

	if !tlsConfigEmpty(cfg.MqttTLS) {
		tlsCfg, err := buildTLSConfig(cfg.MqttTLS)
		if err != nil {
			return nil, fmt.Errorf("build MQTT TLS config: %w", err)
		}
		opts.MQTT.TLSConfig = tlsCfg
		opts.MQTT.TLSMap = cfg.MqttTLS.RequireClientCert
		opts.MQTT.TLSTimeout = 5.0
	}

	if !tlsConfigEmpty(cfg.WebsocketTLS) {
		tlsCfg, err := buildTLSConfig(cfg.WebsocketTLS)
		if err != nil {
			return nil, fmt.Errorf("build WebSocket TLS config: %w", err)
		}
		opts.Websocket.TLSConfig = tlsCfg
	}

	appAccount := server.NewAccount(AppAccountName)
	sysAccount := server.NewAccount(SysAccountName)
	opts.Accounts = []*server.Account{appAccount, sysAccount}
	opts.SystemAccount = SysAccountName

	if authn != nil {
		opts.CustomClientAuthentication = authn
	}

	return opts, nil
}

func parseRoutes(routes []string, clusterUser, clusterPassword string) ([]*url.URL, error) {
	var urls []*url.URL
	for _, r := range routes {
		u, err := url.Parse(r)
		if err != nil {
			return nil, fmt.Errorf("parse route %q: %w", r, err)
		}
		if clusterUser != "" && u.User == nil {
			u.User = url.UserPassword(clusterUser, clusterPassword)
		}
		urls = append(urls, u)
	}
	return urls, nil
}

func buildTLSConfig(cfg config.NatsTLSConfig) (*tls.Config, error) {
	reloader, err := newCertReloader(cfg.CertFile, cfg.KeyFile, defaultTLSCertCheckInterval)
	if err != nil {
		return nil, err
	}

	tlsCfg := &tls.Config{
		GetCertificate: reloader.GetCertificate,
		MinVersion:     tls.VersionTLS12,
	}

	if cfg.CAFile != "" {
		caCert, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("failed to parse CA certificate")
		}
		tlsCfg.ClientCAs = pool
		if cfg.RequireClientCert {
			tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
		} else {
			tlsCfg.ClientAuth = tls.VerifyClientCertIfGiven
		}
	}

	return tlsCfg, nil
}

func buildClientTLSConfig(cfg config.NatsTLSClientConfig) (*tls.Config, error) {
	tlsCfg := &tls.Config{}

	if cfg.CAFile != "" {
		caCert, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("failed to parse CA certificate")
		}
		tlsCfg.RootCAs = pool
	}

	if cfg.CertFile != "" && cfg.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client key pair: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}

	return tlsCfg, nil
}

func tlsConfigEmpty(cfg config.NatsTLSConfig) bool {
	return cfg.CertFile == "" || cfg.KeyFile == ""
}

func buildMqttPublisherTLSConfig(cfg config.NatsTLSConfig) (*tls.Config, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		// The publisher only dials the MQTT listener on 127.0.0.1 in this
		// process, so the peer identity is implied by loopback.
		InsecureSkipVerify: true,
	}

	if cfg.CAFile != "" {
		caCert, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("failed to parse CA certificate")
		}
		tlsCfg.RootCAs = pool
	}

	if cfg.CertFile != "" && cfg.KeyFile != "" {
		reloader, err := newCertReloader(cfg.CertFile, cfg.KeyFile, defaultTLSCertCheckInterval)
		if err != nil {
			return nil, fmt.Errorf("load client cert/key: %w", err)
		}
		tlsCfg.GetClientCertificate = reloader.GetClientCertificate
	}

	return tlsCfg, nil
}
