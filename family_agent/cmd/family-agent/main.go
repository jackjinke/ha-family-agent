package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/memory"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/node"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/scheduler"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/hubapi"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/nodelink"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/web"
)

const supervisorURL = "http://supervisor/core"

func main() {
	configDir := flag.String("config-dir", "", "household YAML directory (defaults to Supervisor config_dir, FAMILY_AGENT_CONFIG_DIR, then /config)")
	optionsPath := flag.String("options", "/data/options.json", "Supervisor options JSON path")
	listenAddr := flag.String("listen", config.ResolveEnvSecret("FAMILY_AGENT_LISTEN", ":8099"), "HTTP listen address")
	checkConfig := flag.Bool("check-config", false, "validate household YAML bundle and HAGuard schemas, then exit")
	flag.Parse()

	if *checkConfig {
		dir := cmp.Or(*configDir, config.ResolveEnvSecret("FAMILY_AGENT_CONFIG_DIR", "/config"))
		cfg, err := config.LoadBundle(dir)
		if err != nil {
			slog.Error("invalid household configuration", "error", err)
			os.Exit(1)
		}
		if _, err := tools.NewHAGuard(cfg.HAPolicy, homebus.NewMemHome()); err != nil {
			slog.Error("invalid HAGuard policy", "error", err)
			os.Exit(1)
		}
		fmt.Printf("OK: household=%q nodes=%d members=%d approved_scripts=%d lan_tls=%v\n",
			cfg.Hub.Household.Name, len(cfg.Nodes.Nodes), len(cfg.Members.Members), len(cfg.HAPolicy.ApprovedScripts), cfg.Hub.LANServer.Enabled)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, *optionsPath, *configDir, *listenAddr)
	stop()
	if err != nil {
		slog.Error("family agent stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, optionsPath, configDir, listenAddr string) (err error) {
	opts, err := config.LoadSupervisorOptions(optionsPath)
	if err != nil {
		return fmt.Errorf("load Supervisor options: %w", err)
	}
	if err := configureLogging(opts.LogLevel); err != nil {
		return err
	}
	configDir = cmp.Or(configDir, opts.ConfigDir, config.ResolveEnvSecret("FAMILY_AGENT_CONFIG_DIR", "/config"))
	cfg, err := config.LoadBundle(configDir)
	if err != nil {
		return fmt.Errorf("load household configuration: %w", err)
	}
	hub := cfg.Hub
	tz, err := time.LoadLocation(hub.Household.Timezone)
	if err != nil {
		return fmt.Errorf("load household timezone: %w", err)
	}

	haURL := cmp.Or(optionSecret(opts.HAUrl, hub.HomeAssistant.URLEnv), supervisorURL)
	haToken := optionSecret(opts.HAToken, hub.HomeAssistant.TokenEnv)
	// Never send Supervisor credentials to a separately configured Core endpoint.
	if haToken == "" && strings.TrimRight(haURL, "/") == supervisorURL {
		haToken = config.ResolveEnvSecret("SUPERVISOR_TOKEN", "")
	}
	bus := homebus.NewSupervisorBus(haURL, haToken, nil)
	guard, err := tools.NewHAGuard(cfg.HAPolicy, bus)
	if err != nil {
		return fmt.Errorf("initialize Home Assistant guard: %w", err)
	}

	db, err := store.Open(hub.Storage.SQLitePath)
	if err != nil {
		return fmt.Errorf("open family agent store: %w", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close family agent store: %w", closeErr))
		}
	}()

	idResolver := identity.NewStoreResolver(db, cfg.Members)
	emb := idResolver.ConfigureVoiceprint(hub.Voiceprint)
	if closer, ok := emb.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}
	if warmer, ok := emb.(interface{ Warmup() }); ok {
		warmer.Warmup()
	}
	var wakeVerifier nodelink.WakeVerifier
	if hub.WakeVerify.Enabled {
		tr, ok := emb.(nodelink.WakeTranscriber)
		if !ok || !slices.Contains(hub.Voiceprint.Args, "--daemon") {
			return errors.New(`wake_verify requires voiceprint.adapter: "onnx_cmd" with --daemon`)
		}
		wakeVerifier, err = nodelink.NewPatternWakeVerifier(tr, bus, hub.WakeVerify)
		if err != nil {
			return fmt.Errorf("initialize wake verifier: %w", err)
		}
	}
	if err := idResolver.SeedFromConfig(ctx); err != nil {
		return fmt.Errorf("seed household members: %w", err)
	}
	nodeMgr := node.NewHubManager(db, bus, cfg.Nodes, tz)
	if err := nodeMgr.SeedFromConfig(ctx); err != nil {
		return fmt.Errorf("seed node topology: %w", err)
	}
	var initialMCP []*tools.MCPClient
	llmKey := optionSecret(opts.LLMApiKey, hub.LLM.APIKeyEnv)
	llmTimeout := time.Duration(hub.LLM.TimeoutSeconds) * time.Second
	llmClient := llm.NewResponsesClient(hub.LLM.BaseURL, llmKey, hub.LLM.Model, llmTimeout, nil)
	speechKey := optionSecret(opts.SpeechApiKey, hub.Speech.APIKeyEnv)
	var sp speech.Provider
	if strings.EqualFold(hub.Speech.Adapter, "streaming_ws") {
		sp = speech.NewStreamingWSProvider(hub.Speech, speechKey, hub.Storage.PlaceholderCacheDir, nil)
	} else {
		sp = speech.NewMiMoProviderWithCacheDir(hub.Speech, speechKey, nil, hub.Storage.PlaceholderCacheDir)
	}
	memStore := memory.NewSQLiteStore(db, llmClient, hub.Memory)
	defer func() {
		if closeErr := memStore.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("drain memory curation: %w", closeErr))
		}
	}()
	schedEngine := scheduler.NewSQLiteEngine(db, nodeMgr, bus, nil, tz)
	reg := tools.NewDefaultRegistry(db, guard, bus, memStore, schedEngine, tz, initialMCP)
	mcpMgr := tools.NewMCPManager(db, reg, hub.MCP.Servers, nil)
	if _, err := mcpMgr.Reload(ctx, true); err != nil {
		return err
	}
	turnEngine := brain.NewTurnEngine(db, memStore, reg, llmClient, sp, hub, tz)
	apiToken := optionSecret(opts.APIToken, "FAMILY_AGENT_API_TOKEN")
	if apiToken == "" {
		slog.Error("Hub API endpoints (/api/v1/turn/stream, /api/v1/nodes, etc.) return 401 until api_token or FAMILY_AGENT_API_TOKEN is configured; the HA Ingress UI remains accessible via the trusted Supervisor peer")
	}
	workersCtx, stopWorkers := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		stopWorkers()
		workers.Wait()
	}()
	collectorDir := ""
	if hub.Collector.Enabled {
		collectorDir = hub.Collector.Dir
	}
	collector := nodelink.NewCollector(workersCtx, db, collectorDir, cfg.Nodes.Nodes)
	defer func() {
		stopWorkers()
		collector.Wait()
	}()

	nodeToken := optionSecret(opts.NodeToken, cmp.Or(hub.LANServer.NodeTokenEnv, "FAMILY_AGENT_NODE_TOKEN"))
	var endpointer nodelink.EndpointDetector
	endpointEnabled := hub.Endpoint.Enabled == nil || *hub.Endpoint.Enabled
	if endpointEnabled && slices.Contains(hub.Voiceprint.Args, "--vad-model") && slices.Contains(hub.Voiceprint.Args, "--daemon") {
		if ep, ok := emb.(nodelink.EndpointDetector); ok {
			endpointer = ep
		}
	}
	nodeTokens := resolveNodeTokens(hub.LANServer, cfg.Nodes.Nodes, nodeToken)
	nlServer := nodelink.NewServer(nodelink.Deps{
		Collector:             collector,
		Nodes:                 nodeMgr,
		Identity:              idResolver,
		WakeVerifier:          wakeVerifier,
		Endpointer:            endpointer,
		EndpointSoftSilenceMS: hub.Endpoint.SoftSilenceMS,
		EndpointHardSilenceMS: hub.Endpoint.HardSilenceMS,
		Brain:                 turnEngine,
		Speech:                sp,
		Language:              hub.Household.Language,
		NodeTokens:            nodeTokens,
		RequireMTLS:           hub.LANServer.RequireMTLS,
	})
	schedEngine.SetAnnouncer(nlServer)

	apiServer := hubapi.NewServer(hubapi.Deps{
		DB:             db,
		Nodes:          nodeMgr,
		Identity:       idResolver,
		Memory:         memStore,
		Scheduler:      schedEngine,
		Brain:          turnEngine,
		Bus:            bus,
		MCP:            mcpMgr,
		APIToken:       apiToken,
		IngressUI:      web.NewHandler(),
		CollectorStats: func() any { return collector.Stats() },
	})

	var listenerConfig net.ListenConfig
	listener, err := listenerConfig.Listen(ctx, "tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen on %q: %w", listenAddr, err)
	}
	workers.Go(func() {
		warmCtx, cancel := context.WithTimeout(workersCtx, time.Minute)
		defer cancel()
		if err := sp.WarmPlaceholders(warmCtx); err != nil && workersCtx.Err() == nil {
			slog.WarnContext(workersCtx, "could not warm speech placeholder cache", "error", err)
		}
	})
	workers.Go(func() {
		if err := schedEngine.Run(workersCtx); err != nil && workersCtx.Err() == nil {
			slog.ErrorContext(workersCtx, "scheduler stopped", "error", err)
		}
	})

	// LAN TLS server serving nodelink (/ws/node and /upload/wake) with TLS 1.2+ and optional mTLS.
	var (
		lanServer   *http.Server
		lanListener net.Listener
	)
	if hub.LANServer.Enabled {
		tlsCfg, tlsErr := nodelink.LoadTLSConfig(hub.LANServer.CertFile, hub.LANServer.KeyFile, hub.LANServer.ClientCAFile)
		if tlsErr != nil {
			return fmt.Errorf("configure LAN TLS server: %w", tlsErr)
		}
		lanAddr := cmp.Or(opts.LANListenAddr, hub.LANServer.ListenAddr, ":8443")
		rawLn, lnErr := listenerConfig.Listen(ctx, "tcp", lanAddr)
		if lnErr != nil {
			return fmt.Errorf("listen LAN TLS on %q: %w", lanAddr, lnErr)
		}
		lanListener = tls.NewListener(rawLn, tlsCfg)
		lanServer = &http.Server{
			Handler:           nlServer.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       2 * time.Minute,
		}
		if bs := nodelink.NewBootstrapper(nlServer, cfg.Nodes.Nodes); bs != nil {
			workers.Go(func() {
				bs.Run(workersCtx)
			})
		}
	}

	// Let requests finish during Shutdown; cancel them only if the grace period expires.
	requestCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	server := &http.Server{
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       time.Minute,
		BaseContext:       func(net.Listener) context.Context { return requestCtx },
		// No WriteTimeout: SSE streams may stay open while tools run.
	}
	shutdown := make(chan error, 1)
	go func() {
		<-workersCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var errs error
		if err := server.Shutdown(shutdownCtx); err != nil {
			cancelRequests()
			errs = errors.Join(errs, fmt.Errorf("shut down HTTP server: %w", err), server.Close())
		}
		if lanServer != nil {
			if err := lanServer.Shutdown(shutdownCtx); err != nil {
				errs = errors.Join(errs, fmt.Errorf("shut down LAN TLS server: %w", err), lanServer.Close())
			}
		}
		shutdown <- errs
	}()

	lanErrCh := make(chan error, 1)
	if lanServer != nil {
		slog.InfoContext(ctx, "family agent LAN TLS server listening", "address", lanListener.Addr().String())
		go func() {
			if err := lanServer.Serve(lanListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				lanErrCh <- fmt.Errorf("serve LAN TLS: %w", err)
				stopWorkers()
				return
			}
			lanErrCh <- nil
		}()
	} else {
		lanErrCh <- nil
	}

	slog.InfoContext(ctx, "family agent listening", "address", listener.Addr().String())
	serveErr := server.Serve(listener)
	stopWorkers()
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	} else if serveErr != nil {
		serveErr = fmt.Errorf("serve HTTP: %w", serveErr)
	}
	return errors.Join(serveErr, <-lanErrCh, <-shutdown)
}

func configureLogging(value string) error {
	var level slog.Level
	switch strings.ToLower(value) {
	case "debug":
		level = slog.LevelDebug
	case "", "info":
		level = slog.LevelInfo
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		return fmt.Errorf("invalid Supervisor log_level %q (want debug, info, warn, or error)", value)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
	return nil
}

func optionSecret(option, envName string) string {
	if option != "" {
		return option
	}
	return config.ResolveEnvSecret(envName, "")
}

// resolveNodeTokens builds the per-node credential map from explicit config, env vars,
// and (for single-node households only) the add-on's shared node_token option.
func resolveNodeTokens(lan config.LANServerConfig, nodes []config.NodeConfig, singleNodeFallback string) map[string]string {
	out := make(map[string]string, len(lan.NodeTokens)+len(lan.NodeTokenEnvs)+1)
	for id, tok := range lan.NodeTokens {
		if strings.TrimSpace(id) != "" && strings.TrimSpace(tok) != "" {
			out[strings.TrimSpace(id)] = strings.TrimSpace(tok)
		}
	}
	for id, envName := range lan.NodeTokenEnvs {
		if tok := strings.TrimSpace(os.Getenv(strings.TrimSpace(envName))); tok != "" && strings.TrimSpace(id) != "" {
			out[strings.TrimSpace(id)] = tok
		}
	}
	if singleNodeFallback != "" && len(nodes) == 1 {
		soleID := strings.TrimSpace(nodes[0].NodeID)
		if soleID != "" && out[soleID] == "" {
			out[soleID] = singleNodeFallback
		}
	}
	return out
}
