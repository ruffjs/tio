package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"ruff.io/tio"
	"ruff.io/tio/api"
	"ruff.io/tio/auth"
	natsbridge "ruff.io/tio/bridge/nats"
	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/connector/cluster"
	mqtthttp "ruff.io/tio/connector/mqtt"
	"ruff.io/tio/connector/mqtt/embed"
	mqttmon "ruff.io/tio/connector/mqtt/monitor"
	"ruff.io/tio/db/mysql"
	"ruff.io/tio/db/sqlite"
	"ruff.io/tio/metrics"
	"ruff.io/tio/ntp"
	"ruff.io/tio/pkg/codec"
	hist "ruff.io/tio/pkg/monitor"
	"ruff.io/tio/pkg/protocol"
	"ruff.io/tio/rule"
	ruleApi "ruff.io/tio/rule/api"
	"ruff.io/tio/shadow"
	shadowApi "ruff.io/tio/shadow/api"
	shadowWire "ruff.io/tio/shadow/wire"
	"ruff.io/tio/thing"
	thingApi "ruff.io/tio/thing/api"
	thingWire "ruff.io/tio/thing/wire"

	restfulspec "github.com/emicklei/go-restful-openapi/v2"
	"github.com/emicklei/go-restful/v3"
	"gorm.io/gorm"
)

var (
	Version   = ""
	GitCommit = ""
)

const (
	// stopWaitTime bounds HTTP graceful shutdown so in-flight requests can finish.
	stopWaitTime = time.Second * 10
	// presenceDrainTimeout bounds flushing coalesced disconnect events after MQTT broker closes.
	presenceDrainTimeout = time.Second * 10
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
		"natsEnabled", cfg.Nats.Enabled,
		"clusterEnabled", cfg.Cluster.Enabled,
		"clusterNodeId", cfg.Cluster.NodeID,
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

	brg, err := natsbridge.New(natsbridge.FromConfig(cfg.Nats), cfg.Connector.MqttBroker.SuperUsers)
	if err != nil {
		log.Fatalf("Create NATS bridge error: %v", err)
	}

	localBroker := embed.InitBroker(embed.Options{
		TcpPort:           cfg.Connector.MqttBroker.TcpPort,
		TcpSslPort:        cfg.Connector.MqttBroker.TcpSslPort,
		WsPort:            cfg.Connector.MqttBroker.WsPort,
		WssPort:           cfg.Connector.MqttBroker.WssPort,
		CertFile:          cfg.Connector.MqttBroker.CertFile,
		KeyFile:           cfg.Connector.MqttBroker.KeyFile,
		ClientCAFile:      cfg.Connector.MqttBroker.ClientCAFile,
		RequireClientCert: cfg.Connector.MqttBroker.RequireClientCert,
		Storage:           cfg.Connector.MqttBroker.Storage,
		Codec:             deviceCodec,
		ProtocolMode:      cfg.Protocol.Mode,
		PresenceTopics:    cfg.Connector.MqttBroker.PresenceTopics,
		Bridge:            brg,
	})

	type managedConnector interface {
		connector.Connector
		ConfigureAuth(embed.AuthzFn, embed.AclFn) error
		Prepare(context.Context) error
		Shutdown() error
		CloseAll(string) error
	}
	var conn managedConnector = localBroker
	var clusterConn *cluster.Connector
	if cfg.Cluster.Enabled {
		replicas := cfg.Cluster.PresenceReplicas
		if replicas <= 0 {
			replicas = max(cfg.Nats.JetStream.Replicas, 1)
		}
		nodeID := strings.TrimSpace(cfg.Cluster.NodeID)
		if cfg.Nats.Mode != "external" {
			nodeID = cmp.Or(nodeID, strings.TrimSpace(cfg.Nats.Server.ServerName))
		}
		clusterConn, err = cluster.New(localBroker, brg, cluster.Options{
			NodeID:            nodeID,
			PresenceReplicas:  replicas,
			KickTimeout:       cfg.Cluster.KickTimeout.Duration(),
			MethodRespTTL:     cfg.Cluster.MethodRespTTL.Duration(),
			BroadcastDownlink: cfg.Cluster.BroadcastDownlink,
			InitTimeout:       cfg.Nats.JetStream.InitTimeout.Duration(),
			HeartbeatInterval: cfg.Cluster.HeartbeatInterval.Duration(),
			LeaseTTL:          cfg.Cluster.LeaseTTL.Duration(),
			ReconcileInterval: cfg.Cluster.ReconcileInterval.Duration(),
			ReconcileWorkers:  cfg.Cluster.ReconcileWorkers,
		})
		if err != nil {
			log.Fatalf("Create cluster connector error: %v", err)
		}
		conn = clusterConn
	}

	shadowSvc := shadowWire.InitSvc(dbConn, conn, cfg.Shadow)
	thingSvc := thingWire.InitSvc(ctx, dbConn, shadowSvc, conn)
	if clusterConn != nil {
		wireClusterServices(ctx, clusterConn, shadowSvc, thingSvc)
	}

	provisionSvc := thing.NewProvision(thingSvc, cfg.ProvisionSecret)
	if cfg.ProvisionSecret == "" {
		provisionSvc = nil
	}
	authzFn := auth.AuthzMqttClient(ctx, cfg.Connector.MqttBroker.SuperUsers, thingSvc, provisionSvc,
		cfg.Auth.AllowPasswordBootstrap)
	aclFn := auth.TopicAcl(thingSvc, cfg.Connector.MqttBroker.SuperUsers, cfg.Protocol.Mode)
	if err := conn.ConfigureAuth(authzFn, aclFn); err != nil {
		log.Fatalf("Configure MQTT broker auth error: %v", err)
	}

	if ps, ok := shadowSvc.(interface{ SubmitLocalPresence(connector.ClientInfo) }); ok {
		conn.OnLocalPresence(ps.SubmitLocalPresence)
	} else {
		conn.OnLocalPresence(func(ci connector.ClientInfo) {
			go shadowSvc.HandleLocalPresence(ctx, ci)
		})
	}

	if err := brg.Start(ctx); err != nil {
		log.Fatalf("NATS bridge start error: %v", err)
	}

	presenceCtx, presenceCancel := context.WithCancel(context.Background())

	// Restore MQTT state now so inline subscriptions can replay retained messages.
	// Open the listeners after the subscriptions and presence batcher are ready.
	if err := conn.Prepare(ctx); err != nil {
		presenceCancel()
		log.Fatalf("MQTT broker prepare error: %v", err)
	}
	defer func() {
		// 1. Ingress first: stop MQTT listeners & disconnect devices so OnDisconnect events are emitted.
		if err := conn.Shutdown(); err != nil {
			slog.Error("MQTT broker shutdown error", "error", err)
		}
		// 2. Flush coalesced presence events to DB before closing the NATS egress bridge.
		if ps, ok := shadowSvc.(interface{ ShutdownPresence(context.Context) error }); ok {
			drainCtx, drainCancel := context.WithTimeout(context.Background(), presenceDrainTimeout)
			if err := ps.ShutdownPresence(drainCtx); err != nil {
				slog.Error("Presence batcher shutdown error", "error", err)
			}
			drainCancel()
		}
		presenceCancel()
		// 3. Drain remaining queued uplinks and final presence events to NATS.
		if err := brg.Shutdown(); err != nil {
			slog.Error("NATS bridge shutdown error", "error", err)
		}
	}()

	var natsMon *natsbridge.Monitor
	var bridgeMon *natsbridge.BridgeMonitor
	var brokerMonitor api.BrokerMonitor
	natsMode := cfg.Nats.Mode
	if natsMode == "" {
		natsMode = "embedded" // same default as bridge.Start
	}
	if cfg.Nats.Enabled && natsMode == "embedded" && brg.Server() != nil {
		natsMon = natsbridge.NewMonitor(brg.Server().Server(), brg.JetStream(), natsbridge.Options{
			History:                   24 * time.Hour,
			HistoryFile:               "data/monitor/nats.jsonl",
			ServerDefaultMaxConsumers: cfg.Nats.JetStream.DefaultMaxConsumers,
		})
		natsMon.Start(ctx)
		defer natsMon.Close()
		brokerMonitor = natsMon
	}
	if cfg.Nats.Enabled {
		bridgeMon = natsbridge.NewBridgeMonitor(brg, hist.Options{
			History:     24 * time.Hour,
			HistoryFile: "data/monitor/bridge.jsonl",
		})
		bridgeMon.Start(ctx)
		defer bridgeMon.Close()
	}

	mqttMon := mqttmon.New(localBroker.StatsInfo, hist.Options{
		History:     24 * time.Hour,
		HistoryFile: "data/monitor/mqtt.jsonl",
	})
	mqttMon.Start(ctx)
	defer mqttMon.Close() // flush before conn.Shutdown (defer LIFO)

	shadowSvc.Init(presenceCtx)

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

	if err := conn.Start(ctx); err != nil {
		log.Fatalf("MQTT broker start error: %v", err)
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
	httpCon.Add(api.MQTTBrokerService(conn.CloseAll, thingSvc, brokerMonitor).Filter(api.LoggingMiddleware).Filter(azf))
	httpCon.Add(mqtthttp.Service(ctx, localBroker, mqttMon).Filter(api.LoggingMiddleware).Filter(azf))
	httpCon.Add(api.NATSService(natsMon, bridgeMon).Filter(api.LoggingMiddleware).Filter(azf))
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

func wireClusterServices(ctx context.Context, cc *cluster.Connector, shadowSvc shadow.Service, thingSvc thing.Service) {
	if s, ok := shadowSvc.(interface {
		UpdateConnStatusBatchSync(context.Context, []connector.ClientInfo) error
	}); ok {
		cc.SetSyncPresenceWriter(s.UpdateConnStatusBatchSync)
	}
	if s, ok := shadowSvc.(interface{ SetCacheInvalidator(func(string)) }); ok {
		s.SetCacheInvalidator(func(thingID string) {
			cc.PublishCacheInvalidate("shadow", thingID, "")
		})
	}
	if t, ok := thingSvc.(interface{ SetCacheInvalidator(func(string, string)) }); ok {
		t.SetCacheInvalidator(func(thingID, gatewayThingID string) {
			cc.PublishCacheInvalidate("thing", thingID, gatewayThingID)
		})
	}
	cc.OnCacheInvalidate(func(scope, thingID, gatewayThingID string) {
		switch scope {
		case "shadow":
			if s, ok := shadowSvc.(interface{ InvalidateLocalCache(string) }); ok {
				s.InvalidateLocalCache(thingID)
			}
		case "thing":
			if t, ok := thingSvc.(interface{ InvalidateLocalCache(string, string) }); ok {
				t.InvalidateLocalCache(thingID, gatewayThingID)
			}
		case "all":
			if s, ok := shadowSvc.(interface{ InvalidateLocalCache(string) }); ok {
				s.InvalidateLocalCache(thingID)
			}
			if t, ok := thingSvc.(interface{ InvalidateLocalCache(string, string) }); ok {
				t.InvalidateLocalCache(thingID, gatewayThingID)
			}
		}
	})
	cc.SetGatewayLookup(func(thingID string) string {
		th, err := thingSvc.Get(ctx, thingID)
		if err != nil || th == nil {
			return ""
		}
		return th.GatewayThingId
	})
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
		ctxShutdown, cancelShutdown := context.WithTimeout(context.Background(), stopWaitTime)
		defer cancelShutdown()
		if err := server.Shutdown(ctxShutdown); err != nil {
			slog.Error("Http server error occurred during shutdown", "addr", addr, "error", err)
		}
		slog.Info("Http server shutdown", "addr", addr)
	case err := <-errCh:
		slog.Error("Http server exit cause", "error", err)
	}
}

const mysqlMigrateLockTimeoutSeconds = 30

// mysqlMigrateLockName returns a deterministic, schema-scoped MySQL advisory
// lock name that always satisfies MySQL's 64-character GET_LOCK name limit.
func mysqlMigrateLockName(schema string) string {
	sum := sha256.Sum256([]byte(schema))
	return fmt.Sprintf("tio_auto_migrate_%x", sum[:16])
}

// runWithMySQLMigrateLock serializes fn across nodes sharing the same MySQL
// schema while allowing independent schemas on the same MySQL server to run
// concurrently. DATABASE(), GET_LOCK, fn, and RELEASE_LOCK all execute on a
// single pinned SQL connection.
func runWithMySQLMigrateLock(conn *gorm.DB, timeoutSec int, fn func(*gorm.DB) error) error {
	return conn.Connection(func(tx *gorm.DB) (retErr error) {
		var schema string
		if sErr := tx.Raw("SELECT COALESCE(DATABASE(), '')").Scan(&schema).Error; sErr != nil {
			return fmt.Errorf("resolve current mysql schema for migrate lock: %w", sErr)
		}
		lockName := mysqlMigrateLockName(schema)
		var got *int
		if lErr := tx.Raw("SELECT GET_LOCK(?, ?)", lockName, timeoutSec).Scan(&got).Error; lErr != nil {
			return fmt.Errorf("acquire mysql migrate lock %q (schema %q): %w", lockName, schema, lErr)
		}
		if got == nil || *got != 1 {
			return fmt.Errorf("timeout acquiring mysql migrate lock %q (schema %q)", lockName, schema)
		}
		defer func() {
			var released *int
			relErr := tx.Raw("SELECT RELEASE_LOCK(?)", lockName).Scan(&released).Error
			if relErr != nil {
				slog.Warn("release mysql migrate lock failed", "schema", schema, "lock", lockName, "error", relErr)
				if retErr == nil {
					retErr = fmt.Errorf("release mysql migrate lock %q (schema %q): %w", lockName, schema, relErr)
				}
				return
			}
			if released == nil || *released != 1 {
				slog.Warn("release mysql migrate lock did not release owned lock",
					"schema", schema, "lock", lockName, "released", released)
				if retErr == nil {
					retErr = fmt.Errorf("mysql migrate lock %q (schema %q) was not held at release", lockName, schema)
				}
			}
		}()
		return fn(tx)
	})
}

func autoMigrate(conn *gorm.DB) {
	migrate := func(db *gorm.DB) error {
		return db.AutoMigrate(
			&thing.Entity{},
			&shadow.Entity{},
			&shadow.ConnStatusEntity{},
		)
	}

	var err error
	if conn.Dialector.Name() == "mysql" {
		// Serialize concurrent cold-start DDL across cluster nodes sharing the
		// same MySQL schema so GORM AutoMigrate does not race CREATE TABLE.
		err = runWithMySQLMigrateLock(conn, mysqlMigrateLockTimeoutSeconds, migrate)
	} else {
		err = migrate(conn)
	}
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
