package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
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

	natsConnector, err := natsConn.NewConnector(
		cfg.Connector.Nats,
		deviceCodec,
		cfg.Protocol.Mode,
		natsConn.WithPresenceRetained(cfg.Connector.PresenceRetained),
	)
	if err != nil {
		log.Fatalf("Create NATS connector error: %v", err)
	}
	if cfg.Connector.PresenceRetained {
		slog.Warn("connector.presenceRetained is deprecated and scheduled for removal; migrate subscribers to $iothub/events/things/{thingId}/presence and HTTP API")
	}
	var conn connector.Connector = natsConnector

	shadowSvc := shadowWire.InitSvc(dbConn, natsConnector, cfg.Shadow)
	thingSvc := thingWire.InitSvc(ctx, dbConn, shadowSvc, natsConnector)

	provisionSvc := thing.NewProvision(thingSvc, cfg.ProvisionSecret)
	if cfg.ProvisionSecret == "" {
		provisionSvc = nil
	}
	authzFn := auth.AuthzMqttClient(ctx, cfg.Connector.Nats.SuperUsers, thingSvc, provisionSvc,
		cfg.Auth.AllowPasswordBootstrap)

	if err := natsConnector.ConfigureAuth(authzFn, thingSvc); err != nil {
		log.Fatalf("Configure NATS auth error: %v", err)
	}
	const (
		presenceDBQueueCap   = 65536
		presenceDBBatchSize  = 200
		presenceDBFlushDelay = 20 * time.Millisecond
	)
	presenceDBCh := make(chan connector.ClientInfo, presenceDBQueueCap)
	go func() {
		batch := make([]connector.ClientInfo, 0, presenceDBBatchSize)
		flush := func() {
			if len(batch) == 0 {
				return
			}
			shadowSvc.HandleLocalPresenceBatch(ctx, batch)
			clear(batch)
			batch = batch[:0]
		}
		timer := time.NewTimer(presenceDBFlushDelay)
		if !timer.Stop() {
			<-timer.C
		}
		defer timer.Stop()
		timerActive := false

		for {
			select {
			case <-ctx.Done():
				return
			case ci := <-presenceDBCh:
				batch = append(batch, ci)
				if len(batch) >= presenceDBBatchSize {
					if timerActive && !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timerActive = false
					flush()
				} else if !timerActive {
					timer.Reset(presenceDBFlushDelay)
					timerActive = true
				}
			case <-timer.C:
				timerActive = false
				flush()
			}
		}
	}()
	var presenceDBDrops atomic.Int64
	natsConnector.OnLocalPresence(func(ci connector.ClientInfo) {
		select {
		case presenceDBCh <- ci:
		case <-ctx.Done():
		default:
			metrics.InternalQueueDropped.WithLabelValues("presence_db").Inc()
			if n := presenceDBDrops.Add(1); n == 1 || n%100 == 0 {
				slog.Warn("presence DB batch queue full, dropping update", "thingId", ci.ClientId, "dropped", n)
			}
		}
	})
	if err := natsConnector.Start(ctx); err != nil {
		log.Fatalf("NATS connector start error: %v", err)
	}
	brokerMonitor := broker.New(natsConnector.MonitorServer(), natsConnector.JetStream(), broker.Options{
		ServerDefaultMaxConsumers: cfg.Connector.Nats.EffectiveDefaultMaxConsumers(),
		ClusterVarz:               natsConnector,
		ClusterConnz:              natsConnector,
		External:                  natsConnector.IsExternal(),
	})
	brokerMonitor.Start(ctx)
	if cfg.Connector.NatsConfigFile != "" {
		slog.Info("NATS configuration", "file", cfg.Connector.NatsConfigFile)
	} else {
		slog.Info("NATS configuration", "source", "embedded defaults")
	}
	defer func() {
		if err := natsConnector.Shutdown(); err != nil {
			slog.Error("NATS connector shutdown error", "error", err)
		}
	}()

	shadowSvc.Init(ctx)

	ruleMgr := rule.NewRuleMgr()
	ruleMgr.Boot(ctx, shadowSvc, natsConnector)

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
	httpCon.Add(api.MQTTBrokerService(natsConnector.CloseAll, thingSvc, brokerMonitor).Filter(api.LoggingMiddleware).Filter(azf))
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

const mysqlMigrateLockName = "tio_auto_migrate"
const mysqlMigrateLockTimeoutSec = 60

func autoMigrate(conn *gorm.DB) {
	if err := autoMigrateDB(conn); err != nil {
		log.Fatalf("auto migrate db error: %v", err)
	}
	time.Sleep(time.Millisecond * 100)
}

func autoMigrateDB(conn *gorm.DB) error {
	if conn.Dialector.Name() == "mysql" {
		// Serialize schema migration across simultaneously starting cluster nodes
		// using a session-scoped MySQL advisory lock on a single pinned connection.
		return runAutoMigrateWithLock(
			conn,
			"SELECT GET_LOCK(?, ?)",
			[]any{mysqlMigrateLockName, mysqlMigrateLockTimeoutSec},
			"SELECT RELEASE_LOCK(?)",
			[]any{mysqlMigrateLockName},
		)
	}
	return runAutoMigrateModels(conn)
}

func runAutoMigrateModels(tx *gorm.DB) error {
	return tx.AutoMigrate(
		&thing.Entity{},
		&shadow.Entity{},
		&shadow.ConnStatusEntity{},
	)
}

func runAutoMigrateWithLock(conn *gorm.DB, acquireSQL string, acquireArgs []any, releaseSQL string, releaseArgs []any) error {
	return conn.Connection(func(tx *gorm.DB) error {
		// Connection passes a single-use *gorm.DB (clone == 0). Without NewDB,
		// Scan(&locked) mutates tx.Statement.Table to "null_int64" and pollutes
		// subsequent AutoMigrate calls on tx. NewDB (clone == 1) gives each call
		// a clean Statement while keeping the same pinned *sql.Conn.
		tx = tx.Session(&gorm.Session{NewDB: true})
		var locked sql.NullInt64
		if err := tx.Raw(acquireSQL, acquireArgs...).Scan(&locked).Error; err != nil {
			return fmt.Errorf("acquire mysql migration lock: %w", err)
		}
		if !locked.Valid || locked.Int64 != 1 {
			return fmt.Errorf("timed out acquiring mysql migration lock %q", mysqlMigrateLockName)
		}
		defer func() {
			if err := tx.Exec(releaseSQL, releaseArgs...).Error; err != nil {
				slog.Warn("release mysql migration lock", "error", err)
			}
		}()
		return runAutoMigrateModels(tx)
	})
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
