// Command server serves the Space API or runs database migrations.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/orpheus-agents/orpheus-space/internal/config"
	"github.com/orpheus-agents/orpheus-space/internal/core"
	"github.com/orpheus-agents/orpheus-space/internal/httpserver"
	"github.com/orpheus-agents/orpheus-space/internal/migrate"
	"github.com/orpheus-agents/orpheus-space/internal/store"
	"github.com/orpheus-agents/orpheus-space/internal/store/db"
	"github.com/orpheus-agents/orpheus-space/internal/worker"
)

func main() { os.Exit(mainCode()) }

func mainCode() int {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		logCommandFailure(err)
		return 1
	}
	return 0
}
func run(ctx context.Context, args []string) error {
	command := "serve"
	if len(args) > 0 {
		command = args[0]
	}
	switch command {
	case "healthcheck":
		host := os.Getenv("ORPHEUS_SYSTEM_HOST")
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		port := os.Getenv("ORPHEUS_SYSTEM_PORT")
		if port == "" {
			port = "9100"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/ready", nil)
		if err != nil {
			return err
		}
		client := http.Client{Timeout: 3 * time.Second}
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != 200 {
			return errors.New("service is not ready")
		}
		return nil
	case "migrate":
		dir := os.Getenv("ORPHEUS_MIGRATIONS_DIR")
		if dir == "" {
			dir = "migrations"
		}
		sub := "up"
		if len(args) > 1 {
			sub = args[1]
		}
		dsn := os.Getenv("DATABASE_URL")
		if dsn == "" {
			return errors.New("DATABASE_URL is required")
		}
		return migrate.Run(ctx, dsn, sub, dir)
	case "worker":
		cfg, err := config.LoadWorker()
		if err != nil {
			return fail("configuration", err.Error(), err)
		}
		return runWorker(ctx, cfg)
	case "serve":
		if len(args) > 1 {
			return errors.New("unexpected serve arguments")
		}
		cfg, err := config.Load()
		if err != nil {
			return fail("configuration", err.Error(), err)
		}
		return serve(ctx, cfg)
	default:
		return errors.New("use serve, worker, migrate or healthcheck")
	}
}
func serve(ctx context.Context, cfg config.Config) error {
	poolConfig, err := config.DatabasePoolConfig(cfg.DatabaseURL)
	if err != nil {
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return err
	}
	defer pool.Close()
	migrationDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = migrationDB.Close() }()
	provider, err := migrate.Provider(migrationDB, cfg.MigrationsDir)
	if err != nil {
		return err
	}
	if os.Getenv("ORPHEUS_LEGACY_VIEWER_DATABASE_URL") != "" {
		bounded, stop := context.WithTimeout(ctx, 10*time.Second)
		ready := migrate.Ready(bounded, provider)
		stop()
		if ready != nil {
			return fail("migrations", "legacy viewer requires all migrations before startup", ready)
		}
	}
	var coreClient httpserver.CoreReader
	if cfg.CoreURL != "" {
		client, err := core.New(cfg.CoreURL, cfg.CoreAPIKey)
		if err != nil {
			return err
		}
		coreClient = client
	}
	storage := &store.Store{Pool: pool, DefaultProfile: cfg.Execution.Agent.Profile, DefaultTemplate: cfg.Execution.Sandbox.Template, Catalog: coreClient}
	handler, err := httpserver.Handler(&httpserver.Server{Store: storage, Config: cfg, Core: coreClient})
	if err != nil {
		return err
	}
	probes := http.NewServeMux()
	probes.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})
	probes.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		bounded, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if ctx.Err() != nil || migrate.Ready(bounded, provider) != nil {
			w.WriteHeader(503)
			_, _ = io.WriteString(w, `{"status":"unavailable"}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})
	apiListener, err := net.Listen("tcp", cfg.APIAddress)
	if err != nil {
		return err
	}
	defer func() { _ = apiListener.Close() }()
	systemListener, err := net.Listen("tcp", cfg.SystemAddress)
	if err != nil {
		return err
	}
	defer func() { _ = systemListener.Close() }()
	servers := []*http.Server{{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}, {Handler: probes, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}}
	failures := make(chan error, 4)
	if address := os.Getenv("ORPHEUS_PRIVATE_SCHEDULES_ADDRESS"); address != "" {
		privatePools, privateListener, privateServer, err := openPrivate(ctx, cfg, storage, address, coreClient)
		if err != nil {
			return fail("private_schedules", "cannot open private schedule listener", err)
		}
		for _, pool := range privatePools {
			defer pool.Close()
		}
		defer func() { _ = privateListener.Close() }()
		servers = append(servers, privateServer)
		go func() { failures <- privateServer.ServeTLS(privateListener, "", "") }()
	}
	if address := os.Getenv("ORPHEUS_PRIVATE_VIEWER_ADDRESS"); address != "" {
		closeViewer, viewerListener, viewerServer, err := openPrivateViewer(ctx, cfg, storage, address)
		if err != nil {
			return fail("private_viewer", "cannot open private viewer listener", err)
		}
		defer closeViewer()
		defer func() { _ = viewerListener.Close() }()
		servers = append(servers, viewerServer)
		go func() { failures <- viewerServer.ServeTLS(viewerListener, "", "") }()
	}
	go func() { failures <- servers[0].Serve(apiListener) }()
	go func() { failures <- servers[1].Serve(systemListener) }()
	stopCleanup := startBrowserAuthCleanup(ctx, pool, "serve", privateExecutionEnabled())
	slog.Info("Space API started", "address", cfg.APIAddress, "auth_mode", cfg.Auth.Mode)
	var cause error
	select {
	case <-ctx.Done():
	case cause = <-failures:
	}
	stopCleanup()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, server := range servers {
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			if cause == nil {
				cause = err
			}
		}
	}
	if errors.Is(cause, http.ErrServerClosed) {
		return nil
	}
	return cause
}

func runWorker(ctx context.Context, cfg config.Config) (result error) {
	defer func() {
		if ctx.Err() != nil && (errors.Is(result, ctx.Err()) || errors.Is(result, context.Cause(ctx))) {
			result = nil
		}
	}()
	privateExecution := privateExecutionEnabled()
	if privateExecution {
		if err := config.ValidatePrivateWorkerEndpoint(cfg.PrivateWorkerURL, cfg.PrivateWorkerAPIKey, cfg.CoreAPIKey); err != nil {
			return fail("configuration", err.Error(), err)
		}
	}
	pc, err := config.DatabasePoolConfig(cfg.DatabaseURL)
	if err != nil {
		return fail("database", "invalid database configuration", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return fail("database", "cannot initialize database pool", err)
	}
	defer pool.Close()
	database := stdlib.OpenDBFromPool(pool)
	defer func() { _ = database.Close() }()
	provider, err := migrate.Provider(database, cfg.MigrationsDir)
	if err != nil {
		return fail("migrations", "cannot initialize migrations", err)
	}
	if err = migrate.Ready(ctx, provider); err != nil {
		return fail("migrations", "cannot check database migrations", err)
	}
	client, err := core.New(cfg.CoreURL, cfg.CoreAPIKey)
	if err != nil {
		return fail("core_client", "cannot initialize core client", err)
	}
	storage := &store.Store{Pool: pool, PrivateExecution: privateExecution, PrivateEpoch: cfg.RevisionEpoch}
	var privateCore worker.Core
	if storage.PrivateExecution {
		if cfg.RevisionEpoch == "" {
			return errors.New("private schedule execution requires a revision epoch")
		}
		if err = storage.CheckRole(ctx, "space_private_worker"); err != nil {
			return fail("private_schedules", "database writer fence is not ready", err)
		}
		var privateClient *core.Client
		privateClient, err = core.New(cfg.PrivateWorkerURL, cfg.PrivateWorkerAPIKey)
		if err != nil {
			return fail("core_client", "cannot initialize private core client", err)
		}
		privateCore = privateClient
	}
	w := &worker.Worker{Store: storage, Core: client, PrivateCore: privateCore, Build: worker.Builder(cfg), Poll: cfg.WorkerPoll}
	workerCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	listener, err := net.Listen("tcp", cfg.SystemAddress)
	if err != nil {
		return fail("probes", "cannot listen for worker probes", err)
	}
	// Publish leadership only after acquisition; probes also check the physical
	// connection so readiness drops immediately on leadership loss.
	var active atomic.Pointer[worker.Lease]
	probes := http.NewServeMux()
	probes.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})
	probes.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		bounded, stop := context.WithTimeout(r.Context(), 2*time.Second)
		defer stop()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		lease := active.Load()
		if workerCtx.Err() != nil || lease == nil || lease.Check(bounded) != nil || migrate.Ready(bounded, provider) != nil {
			w.WriteHeader(503)
			_, _ = io.WriteString(w, `{"status":"unavailable"}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})
	system := &http.Server{Handler: probes, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		cancel(fail("probes", "worker probe server stopped", system.Serve(listener)))
	}()
	defer func() {
		cancel(nil)
		_ = system.Close()
		<-serverDone
	}()
	lease, err := worker.Acquire(workerCtx, pc.ConnConfig)
	if err != nil {
		if workerCtx.Err() != nil {
			return context.Cause(workerCtx)
		}
		return fail("leadership", "cannot acquire worker lock", err)
	}
	defer lease.Close()
	stopCleanup := startBrowserAuthCleanup(workerCtx, pool, "worker", privateExecution)
	defer stopCleanup()
	active.Store(lease)
	defer active.Store(nil)
	err = w.Run(workerCtx, lease)
	if workerCtx.Err() != nil {
		return context.Cause(workerCtx)
	}
	if err != nil {
		return fail("scheduler", "worker execution failed", err)
	}
	return nil
}

// Only the public API keeps the legacy database role during private execution.
// In ordinary mode the worker starts cleanup only after acquiring leadership.
func startBrowserAuthCleanup(ctx context.Context, pool db.DBTX, command string, privateExecution bool) func() {
	owner := "worker"
	if privateExecution {
		owner = "serve"
	}
	if command != owner {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { store.CleanupBrowserAuth(ctx, db.New(pool)) })
	return func() {
		cancel()
		wg.Wait()
	}
}

// This is an operator attestation, not a way to discover or change the Core
// audience. Do not enable until Core read isolation and Provider/Box data
// and delivery scope are verified for every admitted binding.
func privateExecutionEnabled() bool {
	return os.Getenv("ORPHEUS_PRIVATE_EXECUTION_VERIFIED") == "true"
}

func openPrivate(ctx context.Context, cfg config.Config, public *store.Store, address string, coreClient httpserver.CoreReader) ([]*pgxpool.Pool, net.Listener, *http.Server, error) {
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if cfg.RevisionEpoch == "" {
		return nil, nil, nil, errors.New("private schedules require a revision epoch")
	}
	if err := public.CheckRole(bounded, ""); err != nil {
		return nil, nil, nil, err
	}
	dsn := os.Getenv("ORPHEUS_PRIVATE_SCHEDULES_DATABASE_URL")
	if dsn == "" {
		return nil, nil, nil, errors.New("private schedule database URL is required")
	}
	pc, err := config.DatabasePoolConfig(dsn)
	if err != nil {
		return nil, nil, nil, errors.New("invalid private schedule database configuration")
	}
	cert, err := tls.LoadX509KeyPair(os.Getenv("ORPHEUS_PRIVATE_SCHEDULES_CERT"), os.Getenv("ORPHEUS_PRIVATE_SCHEDULES_KEY"))
	if err != nil {
		return nil, nil, nil, errors.New("invalid private listener server key pair")
	}
	readerPins, readerDSN := os.Getenv("ORPHEUS_PRIVATE_RECEIPT_READER_PINS"), os.Getenv("ORPHEUS_PRIVATE_RECEIPT_READER_DATABASE_URL")
	if (readerPins == "") != (readerDSN == "") {
		return nil, nil, nil, errors.New("private receipt reader requires both pins and read-only database URL")
	}
	peers, err := httpserver.PrivateTLSWithReaders(cert, os.Getenv("ORPHEUS_PRIVATE_GATEWAY_WORKSPACE_PINS"), readerPins)
	if err != nil {
		return nil, nil, nil, err
	}
	pool, err := pgxpool.NewWithConfig(bounded, pc)
	if err != nil {
		return nil, nil, nil, errors.New("cannot initialize private schedule database pool")
	}
	private := *public
	private.Pool, private.PrivateExecution = pool, privateExecutionEnabled()
	if err := private.CheckRole(bounded, "space_private_api"); err != nil {
		pool.Close()
		return nil, nil, nil, err
	}
	pools := []*pgxpool.Pool{pool}
	var reader *store.Store
	if readerPins != "" {
		readerConfig, err := config.DatabasePoolConfig(readerDSN)
		if err != nil {
			pool.Close()
			return nil, nil, nil, errors.New("invalid private receipt reader database configuration")
		}
		writerIdentity, err := store.ReceiptIdentity(bounded, pool)
		if err != nil {
			pool.Close()
			return nil, nil, nil, errors.New("private receipt database identity unavailable")
		}
		// Check each acquired physical connection, not one representative pool
		// connection: a failover or proxy reconnect must never serve stale data.
		readerConfig.PrepareConn = store.ReceiptReaderAcquireGuard(writerIdentity)
		readerPool, err := pgxpool.NewWithConfig(bounded, readerConfig)
		if err != nil {
			pool.Close()
			return nil, nil, nil, errors.New("cannot initialize private receipt reader database pool")
		}
		readerStore := *public
		readerStore.Pool = readerPool
		if err := readerStore.CheckPrivateReceiptReaderRole(bounded); err != nil {
			readerPool.Close()
			pool.Close()
			return nil, nil, nil, err
		}
		if err := store.SameReceiptDatabase(bounded, &private, &readerStore); err != nil {
			readerPool.Close()
			pool.Close()
			return nil, nil, nil, err
		}
		reader = &readerStore
		pools = append(pools, readerPool)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		for _, p := range pools {
			p.Close()
		}
		return nil, nil, nil, err
	}
	server := &http.Server{
		Handler: httpserver.PrivateHandlerWithReader(&private, reader, cfg.RevisionEpoch, peers, coreClient), TLSConfig: peers.TLS,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 35 * time.Second,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384,
	}
	return pools, listener, server, nil
}

func openPrivateViewer(ctx context.Context, cfg config.Config, public *store.Store, address string) (func(), net.Listener, *http.Server, error) {
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if cfg.RevisionEpoch == "" {
		return nil, nil, nil, errors.New("private viewer requires a revision epoch")
	}
	if err := public.CheckRole(bounded, ""); err != nil {
		return nil, nil, nil, err
	}
	dsn := os.Getenv("ORPHEUS_PRIVATE_VIEWER_DATABASE_URL")
	if dsn == "" {
		return nil, nil, nil, errors.New("private viewer database URL is required")
	}
	pc, err := config.DatabasePoolConfig(dsn)
	if err != nil {
		return nil, nil, nil, errors.New("invalid private viewer database configuration")
	}
	cert, err := tls.LoadX509KeyPair(os.Getenv("ORPHEUS_PRIVATE_VIEWER_CERT"), os.Getenv("ORPHEUS_PRIVATE_VIEWER_KEY"))
	if err != nil {
		return nil, nil, nil, errors.New("invalid private viewer server key pair")
	}
	peers, err := httpserver.PrivateViewerTLS(cert, os.Getenv("ORPHEUS_PRIVATE_VIEWER_ENROLLMENT"), os.Getenv("ORPHEUS_PRIVATE_GATEWAY_WORKSPACE_PINS"))
	if err != nil {
		return nil, nil, nil, err
	}
	pool, err := pgxpool.NewWithConfig(bounded, pc)
	if err != nil {
		return nil, nil, nil, errors.New("cannot initialize private viewer database pool")
	}
	viewer := &store.Store{Pool: pool}
	if err := viewer.CheckPrivateViewerRole(bounded); err != nil {
		pool.Close()
		return nil, nil, nil, err
	}
	var legacy *store.Store
	if dsn := os.Getenv("ORPHEUS_LEGACY_VIEWER_DATABASE_URL"); dsn != "" {
		legacy, err = openLegacyViewerStore(bounded, public, dsn)
		if err != nil {
			pool.Close()
			return nil, nil, nil, err
		}
	}
	cleanup := func() {
		if legacy != nil {
			legacy.Pool.Close()
		}
		pool.Close()
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	server := &http.Server{
		Handler: httpserver.PrivateViewerHandlerWithLegacy(viewer, legacy, cfg.RevisionEpoch, peers), TLSConfig: peers.TLS, Protocols: protocols,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384,
	}
	return cleanup, listener, server, nil
}

func openLegacyViewerStore(ctx context.Context, public *store.Store, dsn string) (*store.Store, error) {
	pc, err := config.DatabasePoolConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid legacy viewer database configuration")
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, errors.New("cannot initialize legacy viewer database pool")
	}
	legacy := &store.Store{Pool: pool}
	if err := public.VerifySameDatabase(ctx, legacy); err != nil {
		pool.Close()
		return nil, err
	}
	if err := legacy.CheckLegacyViewerRole(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return legacy, nil
}
