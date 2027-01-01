// Command cubeherd runs the lightweight dashboard for itzg/minecraft-server.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works in minimal images without zoneinfo

	"cubeherd/internal/agent"
	"cubeherd/internal/api"
	"cubeherd/internal/config"
	"cubeherd/internal/docker"
	"cubeherd/internal/host"
	"cubeherd/internal/i18n"
	"cubeherd/internal/manager"
	"cubeherd/internal/migrate"
	"cubeherd/internal/node"
	"cubeherd/internal/nodes"
	"cubeherd/internal/server"
	"cubeherd/internal/sources"
	"cubeherd/internal/web"
)

// envBool reads a switch such as CUBEHERD_LOCAL; unset or unrecognised keeps def.
func envBool(key string, def bool) bool {
	switch strings.ToLower(os.Getenv(key)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// hardeningFromEnv reads the container profile for hosts that run other people's servers:
// CUBEHERD_HARDENED=true switches it on; CUBEHERD_RUNTIME, CUBEHERD_PIDS_LIMIT, CUBEHERD_LOG_MAX_MB and
// CUBEHERD_NOFILE tune it. It is the host's decision, so it is not part of the dashboard's settings.
func hardeningFromEnv() *server.Hardening {
	if !envBool("CUBEHERD_HARDENED", false) {
		return nil
	}
	n := func(key string) int {
		v, _ := strconv.Atoi(os.Getenv(key))
		return v
	}
	return &server.Hardening{Runtime: os.Getenv("CUBEHERD_RUNTIME"), PidsLimit: n("CUBEHERD_PIDS_LIMIT"), LogMaxMB: n("CUBEHERD_LOG_MAX_MB"), NoFile: n("CUBEHERD_NOFILE")}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("cubeherd: ")

	defData := "./cubeherd-data"
	if os.Geteuid() == 0 {
		defData = "/srv/cubeherd"
	}
	dataDir, err := filepath.Abs(env("CUBEHERD_DATA", defData))
	if err != nil {
		log.Fatal(err)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "agent":
			runAgent(dataDir)
			return
		case "user", "db":
			if err := runCLI(dataDir, os.Args[1:]); err != nil {
				log.Fatal(err)
			}
			return
		}
	}
	listen := env("CUBEHERD_LISTEN", ":8420")

	cfg, err := config.Load(dataDir)
	if err != nil {
		log.Fatalf("loading settings: %v", err)
	}
	if envBool("CUBEHERD_ACCOUNTS", false) && !cfg.Get().Accounts {
		if err := cfg.Update(func(s *config.Settings) { s.Accounts = true }); err != nil {
			log.Fatalf("saving settings: %v", err)
		}
	}
	src := sources.New(func() string { return cfg.Get().CFAPIKey })

	// The embedded local node manages the Docker host this process runs on. CUBEHERD_LOCAL=false turns it off
	// for a dashboard that only manages remote agents and needs no Docker socket.
	var local node.Node
	dockerHost := "none (local node off)"
	if envBool("CUBEHERD_LOCAL", true) {
		store, err := server.NewStore(dataDir)
		if err != nil {
			log.Fatalf("data directory: %v", err)
		}
		dc, err := docker.New()
		if err != nil {
			log.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := dc.Ping(ctx); err != nil {
			log.Printf("warning: Docker not reachable via %s: %v", dc.Host, err)
		}
		cancel()
		m := manager.New(dc, store, cfg, src)
		m.Hoster = &host.Reader{Docker: dc, DataDir: dataDir}
		m.Hardening = hardeningFromEnv()
		m.Lang = func() string {
			if l := cfg.Get().Language; i18n.Valid(l) {
				return l
			}
			return i18n.Source
		}
		schedCtx, stopSched := context.WithCancel(context.Background())
		defer stopSched()
		go m.RunScheduler(schedCtx)
		go m.RunQuota(schedCtx)
		startMetrics(m, cfg, dataDir)
		local, dockerHost = m, dc.Host
	}
	reg := nodes.New(cfg, local, web.Version)
	go reg.Refresh(context.Background(), false, 0) // hands the settings to the agents right away
	app, err := web.New(reg, src, cfg, dataDir, listen)
	if err != nil {
		log.Fatalf("Templates: %v", err)
	}

	if envBool("CUBEHERD_AUDIT_STDOUT", false) {
		app.SetAuditSink(func(b []byte) { _, _ = os.Stdout.Write(append(b, '\n')) })
	}
	// Servers may be locked by a move, so its record must not be ignored when it cannot be read.
	moves, err := migrate.New(app.MoveOptions(filepath.Join(dataDir, "migrations.json")))
	if err != nil {
		log.Fatalf("loading the moves of servers: %v. Repair the file or restore it from a backup: "+
			"without it, servers that are being moved stay locked", err)
	}
	app.Moves = moves
	moves.Resume()
	go app.RunMaintenance(context.Background())
	srv := &http.Server{
		Addr:              listen,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    128 << 10,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		log.Printf("dashboard on %s · data in %s · Docker via %s · %d remote node(s)", listen, dataDir, dockerHost, len(cfg.Get().Nodes))
		if cfg.Get().PasswordHash == "" {
			log.Printf("first start: set the password in the browser at /setup")
		}
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	if mgr, ok := local.(*manager.Manager); ok {
		mgr.CloseMetrics()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Both can take their time; running moves continue with the next start.
	closed := make(chan struct{})
	go func() { defer close(closed); moves.Close() }()
	_ = srv.Shutdown(ctx)
	<-closed
}

// runAgent serves the node API of this host to a dashboard: Docker access, server folders, backups
// and the scheduler stay here, the web UI does not. Clients must present the bearer token and pin the
// certificate fingerprint printed at startup.
func runAgent(dataDir string) {
	listen := env("CUBEHERD_AGENT_LISTEN", ":8421")
	cfg, err := config.Load(dataDir)
	if err != nil {
		log.Fatalf("loading settings: %v", err)
	}
	store, err := server.NewStore(dataDir)
	if err != nil {
		log.Fatalf("data directory: %v", err)
	}
	dc, err := docker.New()
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := dc.Ping(ctx); err != nil {
		log.Printf("warning: Docker not reachable via %s: %v", dc.Host, err)
	}
	cancel()

	m := manager.New(dc, store, cfg, sources.New(func() string { return cfg.Get().CFAPIKey }))
	m.Hoster = &host.Reader{Docker: dc, DataDir: dataDir}
	m.Hardening = hardeningFromEnv()
	m.Lang = func() string {
		if l := cfg.Get().Language; i18n.Valid(l) {
			return l
		}
		return i18n.Source
	}
	schedCtx, stopSched := context.WithCancel(context.Background())
	defer stopSched()
	go m.RunScheduler(schedCtx)
	go m.RunQuota(schedCtx)
	startMetrics(m, cfg, dataDir)
	defer m.CloseMetrics()

	stateDir := filepath.Join(dataDir, "agent")
	cert, err := agent.LoadOrCreateCert(stateDir)
	if err != nil {
		log.Fatalf("certificate: %v", err)
	}
	tok, generated, err := agent.LoadOrCreateToken(stateDir, os.Getenv("CUBEHERD_AGENT_TOKEN"))
	if err != nil {
		log.Fatalf("token: %v", err)
	}
	srv := agent.New(m, tok, web.Version, dataDir).Server(listen, cert)
	log.Printf("agent on %s · data in %s · Docker via %s", listen, dataDir, dc.Host)
	log.Printf("certificate fingerprint (pin this in the dashboard): %s", api.Fingerprint(cert.Certificate[0]))
	if generated != "" {
		log.Printf("generated token (shown once, only its hash is stored): %s", generated)
	}
	go func() {
		if err := srv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

// startMetrics points the manager at its statistics directory and starts the recorder when the setting says so.
// CUBEHERD_METRICS=true switches it on for setups without a dashboard that could push the setting.
func startMetrics(m *manager.Manager, cfg *config.Store, dataDir string) {
	m.MetricsDir = filepath.Join(dataDir, "metrics")
	if envBool("CUBEHERD_METRICS", false) && !cfg.Get().Metrics.Enabled {
		if err := cfg.Update(func(s *config.Settings) { s.Metrics.Enabled = true }); err != nil {
			log.Printf("statistics: saving the setting: %v", err)
		}
	}
	if mc := cfg.Get().Metrics; mc.Enabled {
		if err := m.ApplyMetrics(api.MetricsConfig{Enabled: true, Keep1mHours: mc.Keep1mHours, Keep5mDays: mc.Keep5mDays, Keep1hDays: mc.Keep1hDays, MaxMB: mc.MaxMB}); err != nil {
			log.Printf("statistics: %v", err)
		}
	}
}
