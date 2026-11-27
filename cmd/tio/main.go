package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"ruff.io/tio/auth"
	"ruff.io/tio/metrics"
	"ruff.io/tio/ntp"
	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/pkg/protocol"
	"ruff.io/tio/rule"

	"ruff.io/tio"
	"ruff.io/tio/api"
	"ruff.io/tio/broker"
	"ruff.io/tio/connector"
	natsConn "ruff.io/tio/connector/nats"
	rabbitmqConn "ruff.io/tio/connector/rabbitmq"

	restfulspec "github.com/emicklei/go-restful-openapi/v2"
	"github.com/emicklei/go-restful/v3"
	"gorm.io/gorm"
	"ruff.io/tio/config"
	"ruff.io/tio/db/mysql"
	"ruff.io/tio/db/sqlite"

	"ruff.io/tio/shadow"
	shadowWire "ruff.io/tio/shadow/wire"

	ruleApi "ruff.io/tio/rule/api"
	shadowApi "ruff.io/tio/shadow/api"
	"ruff.io/tio/thing"
	thingApi "ruff.io/tio/thing/api"
	thingWire "ruff.io/tio/thing/wire"
)

var (
	Version   = ""
	GitCommit = ""
)

const (
	// stopWaitTime leaves room for NATS drain, MQTT quiesce and server close
	// inside a 5s SIGTERM budget.
	stopWaitTime = time.Second * 3
)

func initLogger(cfg struct {
	Level string `json:"level,omitzero"`
}) {
	l, ok := map[string]slog.Level{
		"DEBUG": slog.LevelDebug,
		"INFO":  slog.LevelInfo,
		"WARN":  slog.LevelWarn,
		"ERROR": slog.LevelError,
	}[strings.ToUpper(cfg.Level)]
	if !ok {
		panic("Wrong log level config: " + cfg.Level)
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
	slog.SetDefault(logger)
}

func main() {
	config.Version = Version
	config.GitCommit = GitCommit

	cfg := config.ReadConfig()

	initLogger(cfg.Log)

	slog.Info("Starting Tio", "version", Version, "gitCommit", GitCommit)
	slog.Info("Config",
		"apiPort", cfg.API.Port,
		"dbType", cfg.DB.Typ,
		"pprofEnabled", cfg.Pprof.Enabled)

	ctx, cancel := context.WithCancel(context.Background())
	config.GlobalCtxCancel = cancel
	go func() {
		if sig := signalHandler(ctx); sig != nil {
			cancel()
			slog.Info("Tio shutdown by signal", "signal", sig)
		}
	}()

	if cfg.Pprof.Enabled {
		go func() {
			api.StartPprofApiServer(ctx, cfg.Pprof.Port)
		}()
	}

	dbConn := newDb(cfg)
	if cfg.DB.Typ == config.DBMySQL {
		// Migrations use a separate DSN without readTimeout, so DDL cannot hit it.
		migrateConn := newMigrationDb(cfg)
		autoMigrate(migrateConn)
		if sqlDB, err := migrateConn.DB(); err == nil {
			_ = sqlDB.Close()
		}
	} else {
		// One connection only: a second :memory: database would be empty.
		autoMigrate(dbConn)
	}

	if err := cfg.Protocol.Validate(); err != nil {
		log.Fatalf("Invalid protocol config: %v", err)
	}
	deviceCodec, err := codec.New(cfg.Protocol.DefaultEncoding)
	if err != nil {
		log.Fatalf("Create codec error: %v", err)
	}

	var (
		conn            connector.Connector
		natsConnector   *natsConn.Connector
		rabbitConnector *rabbitmqConn.Connector
		closeAll        func(string) error
		shutdown        func() error
		superUsers      []config.UserPassword
	)
	switch cfg.Connector.Typ {
	case config.ConnectorNats:
		c, err := natsConn.NewConnector(cfg.Connector.Nats, deviceCodec, cfg.Protocol.Mode)
		if err != nil {
			log.Fatalf("Create NATS connector error: %v", err)
		}
		natsConnector, conn = c, c
		closeAll, shutdown = c.CloseAll, c.Shutdown
		superUsers = cfg.Connector.Nats.SuperUsers
	case config.ConnectorRabbitMQ:
		c, err := rabbitmqConn.NewConnector(cfg.Connector.RabbitMQ, deviceCodec, cfg.Protocol.Mode)
		if err != nil {
			log.Fatalf("Create RabbitMQ connector error: %v", err)
		}
		rabbitConnector, conn = c, c
		closeAll, shutdown = c.CloseAll, c.Shutdown
		superUsers = cfg.Connector.RabbitMQ.SuperUsers
	default:
		log.Fatalf("Unknown connector type: %v", cfg.Connector.Typ)
	}

	shadowSvc := shadowWire.InitSvc(dbConn, conn, cfg.Shadow)
	thingSvc := thingWire.InitSvc(ctx, dbConn, shadowSvc, conn)

	provisionSvc := thing.NewProvision(thingSvc, cfg.ProvisionSecret)
	if cfg.ProvisionSecret == "" {
		provisionSvc = nil
	}
	authzFn := auth.AuthzMqttClient(ctx, superUsers, thingSvc, provisionSvc,
		cfg.Auth.AllowPasswordBootstrap)
	presenceHandler := func(ci connector.ClientInfo) {
		go shadowSvc.HandleLocalPresence(ctx, ci)
	}

	var brokerMonitor api.BrokerMonitor
	switch {
	case natsConnector != nil:
		if err := natsConnector.ConfigureAuth(authzFn, thingSvc); err != nil {
			log.Fatalf("Configure NATS auth error: %v", err)
		}
		natsConnector.OnLocalPresence(presenceHandler)
		if err := natsConnector.Start(ctx); err != nil {
			log.Fatalf("NATS connector start error: %v", err)
		}
		bm := broker.New(natsConnector.Server().Server(), natsConnector.JetStream(), broker.Options{
			ServerDefaultMaxConsumers: cfg.Connector.Nats.Server.JetStreamDefaultMaxConsumers,
		})
		bm.Start(ctx)
		brokerMonitor = bm
		if cfg.Connector.NatsConfigFile != "" {
			slog.Info("NATS configuration", "file", cfg.Connector.NatsConfigFile)
		} else {
			slog.Info("NATS configuration", "source", "embedded defaults")
		}
	case rabbitConnector != nil:
		if err := rabbitConnector.ConfigureAuth(authzFn, auth.TopicAcl(thingSvc, superUsers, cfg.Protocol.Mode)); err != nil {
			log.Fatalf("Configure RabbitMQ auth error: %v", err)
		}
		rabbitConnector.OnLocalPresence(presenceHandler)
		startRabbitMQAuthSvr(ctx, cfg.Connector.RabbitMQ, rabbitConnector.AuthHandler())
		if err := rabbitConnector.Start(ctx); err != nil {
			log.Fatalf("RabbitMQ connector start error: %v", err)
		}
	}
	defer func() {
		if err := shutdown(); err != nil {
			slog.Error("Connector shutdown error", "error", err)
		}
	}()

	shadowSvc.Init(ctx)

	ruleMgr := rule.NewRuleMgr()
	ruleMgr.Boot(ctx, shadowSvc, conn)

	var methodHandler shadow.MethodHandler
	profiles := thing.DeviceProfiles{Service: thingSvc, DefaultCodec: cfg.Protocol.DefaultEncoding, Mode: cfg.Protocol.Mode}
	legacyMethodHandler := shadow.NewMethodHandler(conn, deviceCodec, profiles)
	shadowStateHandler := shadow.NewShadowHandler(conn, deviceCodec, profiles)
	ntpHandler := ntp.NewNtpHandler(conn, deviceCodec, profiles)
	var simpleHandler *protocol.SimpleHandler
	if cfg.Protocol.Mode != "legacy" {
		simpleHandler, err = protocol.NewSimpleHandler(conn, deviceCodec, shadowSvc, profiles)
		if err != nil {
			log.Fatalf("Create simple handler error: %v", err)
		}
		defer simpleHandler.Stop()
		if err := simpleHandler.Start(ctx); err != nil {
			log.Fatalf("Start simple handler error: %v", err)
		}
		slog.Info("Simple protocol handler started")
	}
	if cfg.Protocol.Mode != "simple" {
		if err := legacyMethodHandler.InitMethodHandler(ctx); err != nil {
			log.Fatalf("Init method handler error: %v", err)
		}
		if err := ntpHandler.InitNtpHandler(ctx); err != nil {
			log.Fatalf("Init ntp handler error: %v", err)
		}

		if err := shadow.Link(ctx, shadowStateHandler, shadowSvc, cfg.Shadow); err != nil {
			log.Fatalf("Link shadow service to connector error %v", err)
		}
		slog.Info("Legacy protocol handlers started")
	}
	switch cfg.Protocol.Mode {
	case "legacy":
		methodHandler = legacyMethodHandler
	case "simple", "dual":
		methodHandler = &protocol.MethodRouter{Profiles: profiles, Legacy: legacyMethodHandler, Simple: simpleHandler}
	}

	httpCon := restful.NewContainer()

	tio.RouteSwagger(httpCon)
	tio.RouteWeb(httpCon)
	azf := api.BasicAuthMiddleware(cfg.API.BasicAuth.Name, cfg.API.BasicAuth.Password)
	thingWs := thingApi.Service(ctx, thingSvc)
	shadowApi.Service(ctx, thingWs, shadowSvc, thingSvc, methodHandler)
	thingWs.Filter(metrics.Middleware).
		Filter(api.LoggingMiddleware).
		Filter(azf)
	cfgWs := config.Service(ctx, cfg).Filter(azf)

	ruleWs := ruleApi.Service(ctx, ruleMgr).
		Filter(api.LoggingMiddleware).Filter(azf)

	metricsWs := metrics.Service()

	httpCon.Add(thingWs)
	httpCon.Add(api.MQTTBrokerService(closeAll, thingSvc, brokerMonitor).Filter(api.LoggingMiddleware).Filter(azf))
	httpCon.Add(cfgWs)
	httpCon.Add(ruleWs)
	httpCon.Add(metricsWs)
	httpCon.Add(restfulspec.NewOpenAPIService(api.OpenapiConfig(httpCon)))
	if cfg.API.Cors {
		httpCon.Filter(restful.OPTIONSFilter())
	}
	httpCon.Filter(api.BodyLimitMiddleware())
	startHttpSvr(ctx, cfg, httpCon)
}

func startHttpSvr(ctx context.Context, cfg config.Config, container *restful.Container) {
	addr := fmt.Sprintf(":%d", cfg.API.Port)
	server := &http.Server{
		Addr:              addr,
		Handler:           container,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      360 * time.Second, // direct method calls may wait up to 300s
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error)
	go func() {
		slog.Info("Http listening", "addr", addr)

		slog.Info("Open http", "url", fmt.Sprintf("http://127.0.0.1%s", addr), "user", cfg.API.BasicAuth.Name)
		errCh <- server.ListenAndServe()
	}()
	select {
	case <-ctx.Done():
		ctxShutdown, cancelShutdown := context.WithTimeout(ctx, stopWaitTime)
		defer cancelShutdown()
		if err := server.Shutdown(ctxShutdown); err != nil {
			slog.Error("Http server error occurred during shutdown", "addr", addr, "error", err)
		}
		slog.Info("Http server shutdown", "addr", addr)
	case err := <-errCh:
		slog.Error("Http server exit cause", "error", err)
	}
}

func autoMigrate(conn *gorm.DB) {
	err := conn.AutoMigrate(
		&thing.Entity{},
		&shadow.Entity{},
		&shadow.ConnStatusEntity{},
	)
	if err != nil {
		log.Fatalf("auto migrate db error: %v", err)
	}
	time.Sleep(time.Millisecond * 100)
}

func newDb(cfg config.Config) *gorm.DB {
	switch cfg.DB.Typ {
	case config.DBMySQL:
		return newMysqlDB(cfg.DB.Mysql)
	case config.DBSqlite:
		return newSqliteDB(cfg.DB.Sqlite)
	default:
		log.Fatalf("Unknown database type: %v", cfg.DB.Typ)
	}
	return nil
}

// newMigrationDb drops readTimeout for MySQL: DDL such as ALTER TABLE can take
// longer than a normal read, and failing it would stop startup.
func newMigrationDb(cfg config.Config) *gorm.DB {
	conn, err := mysql.ConnectForMigration(cfg.DB.Mysql)
	if err != nil {
		log.Fatal(err.Error())
	}
	return conn
}

func newSqliteDB(cfg sqlite.Config) *gorm.DB {
	db, err := sqlite.Connect(cfg)
	if err != nil {
		log.Fatal(err.Error())
	}
	return db
}

func newMysqlDB(cfg mysql.Config) *gorm.DB {
	conn, err := mysql.Connect(cfg)
	if err != nil {
		log.Fatal(err.Error())
	}
	return conn
}

func signalHandler(ctx context.Context) error {
	c := make(chan os.Signal, 2)
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM, syscall.SIGABRT)
	select {
	case sig := <-c:
		return fmt.Errorf("%s", sig)
	case <-ctx.Done():
		return nil
	}
}

func startRabbitMQAuthSvr(ctx context.Context, cfg config.RabbitMQConfig, h *rabbitmqConn.AuthHandler) {
	addr := cfg.AuthListen
	if addr == "" {
		addr = ":18080"
	}
	prefix := cfg.AuthPathPrefix
	if prefix == "" {
		prefix = "/auth"
	}
	mux := http.NewServeMux()
	h.Register(mux, prefix)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		slog.Info("RabbitMQ auth listening", "addr", addr, "prefix", prefix)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("RabbitMQ auth server error", "error", err)
		}
	}()
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
}
