package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/d-kuro/kirocc/internal/auth"
	"github.com/d-kuro/kirocc/internal/config"
	"github.com/d-kuro/kirocc/internal/kirocatalog"
	"github.com/d-kuro/kirocc/internal/kiroclient"
	"github.com/d-kuro/kirocc/internal/logging"
	"github.com/d-kuro/kirocc/internal/models"
	"github.com/d-kuro/kirocc/internal/server"
	"github.com/d-kuro/kirocc/internal/tokencount"
	"github.com/d-kuro/kirocc/internal/tracing"
	"github.com/d-kuro/kirocc/internal/websearch"
)

// version is what -version prints and what the "kirocc listening" line records.
// Release builds replace it through GoReleaser's default -X main.version.
// go build and go install leave "dev", so a checkout binary is distinct from a tag.
var version = "dev"

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	cfg, showVersion, err := parseFlags(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	// Before env overrides, validation, credentials, and Listen, so the invoked
	// binary can be identified while another process still holds the port.
	if showVersion {
		fmt.Println(versionLine())
		return nil
	}
	if err := config.ApplyEnvOverrides(&cfg); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	logHandler, logCloser := logging.NewHandler(cfg.Debug, cfg.LogFile)
	slog.SetDefault(slog.New(logHandler))
	if cfg.LogFile.Path != "" {
		slog.Info("file logging enabled", "path", cfg.LogFile.Path)
	}

	var otelShutdown func(context.Context) error
	if cfg.OTel {
		shutdown, err := tracing.Init(ctx)
		if err != nil {
			return fmt.Errorf("otel init: %w", err)
		}
		otelShutdown = shutdown
		slog.Info("OpenTelemetry tracing enabled", "body_limit", cfg.OTelBodyLimit)
	}

	authMgr := auth.NewAuthManager(cfg.DBPath, auth.WithAPIKey(cfg.KiroAPIKey, cfg.KiroAPIRegion))
	if authMgr.UsesAPIKey() {
		// Say so up front: with a key there is no database read and no refresh,
		// so the usual "credentials loaded" line never appears and its absence
		// would otherwise look like a failure.
		slog.Info("using Kiro API key", "auth_type", auth.AuthTypeAPIKey, "db_read", false)
	}
	if cfg.KiroAPIRegion != "" {
		slog.Info("Kiro API region pinned", "region", cfg.KiroAPIRegion)
	}
	// Built before the listener so a bad provider or missing key is a startup
	// error rather than a failed search mid-session.
	webSearch, err := websearch.New(cfg.WebSearch)
	if err != nil {
		return fmt.Errorf("web search: %w", err)
	}
	if webSearch != nil {
		slog.Info("web search enabled", "provider", webSearch.Name(), "max_results", cfg.WebSearch.MaxResults)
	}

	kiroClient := buildKiroClient(authMgr, cfg)
	srv := buildServer(authMgr, kiroClient, cfg, webSearch)

	if cfg.ModelDiscovery {
		go discoverModels(ctx, authMgr, cfg.KiroAPIRegion)
	}

	// Eagerly initialize tiktoken so the first API request doesn't block on BPE data fetch.
	go tokencount.Preload()

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	if cfg.APIKey == "" && !isLoopback(cfg.Host) {
		slog.Warn("server is binding to a non-loopback address without an API key — all endpoints are unauthenticated",
			"host", cfg.Host)
	}
	slog.Info("kirocc listening", "version", version, "addr", "http://"+addr)
	slog.Info("set ANTHROPIC_BASE_URL to use with Claude Code", "url", "http://"+addr)

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout is intentionally not set: this server streams SSE responses
		// that can last minutes. A fixed WriteTimeout would kill long-running streams.
		// Slowloris is mitigated by ReadHeaderTimeout on the request side.
	}

	done := awaitShutdown(httpSrv, otelShutdown, logCloser)

	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("server: %w", err)
	}
	<-done
	return nil
}

func parseFlags(args []string) (config.Config, bool, error) {
	fs := flag.NewFlagSet("kirocc", flag.ContinueOnError)
	var cfg config.Config
	var showVersion bool
	fs.BoolVar(&showVersion, "version", false, "print version and exit; kirocc version does the same")
	fs.IntVar(&cfg.Port, "port", 3456, "listen port")
	fs.StringVar(&cfg.Host, "host", "127.0.0.1", "bind host")
	fs.StringVar(&cfg.DBPath, "db", config.DefaultDBPath(), "kiro-cli SQLite DB path")
	fs.StringVar(&cfg.APIKey, "api-key", "", "optional API key for authentication")
	fs.StringVar(&cfg.KiroAPIKey, "kiro-api-key", "", "Kiro API key (ksk_...) to use instead of the kiro-cli database credential; also KIRO_API_KEY")
	fs.StringVar(&cfg.KiroAPIRegion, "kiro-api-region", "", "region for Kiro API endpoints (runtime.<region>.kiro.dev); overrides the credential's region; also KIRO_API_REGION")
	fs.BoolVar(&cfg.ModelDiscovery, "model-discovery", true, "fetch Kiro's model catalog at startup so new models resolve without a kirocc update; also KIROCC_MODEL_DISCOVERY")
	fs.StringVar(&cfg.WebSearch.Provider, "web-search-provider", "",
		"run Claude Code's WebSearch in-proxy via this search API ("+strings.Join(websearch.Providers, "|")+"); empty disables it; also KIROCC_WEB_SEARCH_PROVIDER")
	fs.StringVar(&cfg.WebSearch.APIKey, "web-search-api-key", "",
		"API key for -web-search-provider; also KIROCC_WEB_SEARCH_API_KEY")
	fs.StringVar(&cfg.WebSearch.URL, "web-search-url", "",
		"endpoint for -web-search-provider custom: POST {\"q\":…} answering {\"results\":[…]}; also KIROCC_WEB_SEARCH_URL")
	fs.IntVar(&cfg.WebSearch.MaxResults, "web-search-max-results", websearch.DefaultMaxResults,
		"results per search; also KIROCC_WEB_SEARCH_MAX_RESULTS")
	fs.BoolVar(&cfg.Debug, "debug", false, "enable debug logging with OTel JSON Lines output")
	fs.BoolVar(&cfg.OTel, "otel", false, "enable OpenTelemetry tracing (OTLP HTTP exporter)")
	fs.BoolVar(&cfg.PromoteOnThinking, "promote-on-thinking", false, "let thinking deltas open the output gate early so reasoning streams progressively (disables transparent retry of thinking-only turns); also KIROCC_PROMOTE_ON_THINKING")
	fs.IntVar(&cfg.OTelBodyLimit, "otel-body-limit", config.DefaultOTelBodyLimit, "max bytes of request body to capture in OTel spans (0 = unlimited)")
	fs.Int64Var(&cfg.MaxRequestBody, "max-request-body", config.DefaultMaxRequestBody, "max bytes of a client request body (0 = unlimited); also KIROCC_MAX_REQUEST_BODY")
	fs.DurationVar(&cfg.KeepAliveInterval, "keepalive-interval", config.DefaultKeepAliveInterval, "SSE idle keep-alive interval (0 = disabled)")
	fs.DurationVar(&cfg.ResponseHeaderTimeout, "response-header-timeout", kiroclient.DefaultResponseHeaderTimeout, "max wait for Kiro response headers (0 = no limit); also KIROCC_RESPONSE_HEADER_TIMEOUT")
	fs.StringVar(&cfg.LogFile.Path, "log-file", "", "write logs to file with rotation (for agent debugging)")
	fs.IntVar(&cfg.LogFile.MaxSize, "log-max-size", logging.DefaultLogMaxSize, "max log file size in MB before rotation")
	fs.IntVar(&cfg.LogFile.MaxBackups, "log-max-backups", logging.DefaultLogMaxBackups, "max number of old log files to retain")
	fs.IntVar(&cfg.LogFile.MaxAge, "log-max-age", logging.DefaultLogMaxAge, "max days to retain old log files")
	fs.BoolVar(&cfg.LogFile.Compress, "log-compress", false, "compress rotated log files with gzip")
	fs.BoolVar(&cfg.LogFile.Console, "log-console", false, "also write logs to console when -log-file is set")
	if err := fs.Parse(args); err != nil {
		return cfg, false, err
	}
	if !showVersion && versionCommand(args) {
		showVersion = true
	}
	return cfg, showVersion, nil
}

func versionLine() string {
	return "kirocc " + version
}

// versionCommand is the kiro-cli form `kirocc version`. Only a sole argument
// counts, so a listen command that also carries a positional still starts.
func versionCommand(args []string) bool {
	return len(args) == 1 && args[0] == "version"
}

func buildKiroClient(authMgr *auth.AuthManager, cfg config.Config) kiroclient.Client {
	clientOpts := []kiroclient.HTTPClientOption{
		kiroclient.WithTokenCounter(tokencount.CountPayload),
		kiroclient.WithTokenRefresher(func(ctx context.Context) (string, error) {
			// Invalidate cache so GetToken re-reads from DB and refreshes
			// instead of returning the same rejected token.
			authMgr.InvalidateCache()
			creds, err := authMgr.GetToken(ctx)
			if err != nil {
				return "", err
			}
			return creds.AccessToken, nil
		}),
	}
	if authMgr.UsesAPIKey() {
		clientOpts = append(clientOpts, kiroclient.WithAPIKeyAuth())
	}
	if cfg.KiroAPIRegion != "" {
		clientOpts = append(clientOpts, kiroclient.WithRegion(cfg.KiroAPIRegion))
	}
	clientOpts = append(clientOpts, kiroclient.WithResponseHeaderTimeout(cfg.ResponseHeaderTimeout))
	if cfg.OTel {
		clientOpts = append(clientOpts, kiroclient.WithOTel(cfg.OTelBodyLimit))
	}
	return kiroclient.NewHTTPClient(clientOpts...)
}

// modelDiscoveryTimeout bounds the startup catalog fetch. Generous, because it
// runs in the background and a slow answer costs nothing.
const modelDiscoveryTimeout = 20 * time.Second

// discoverModels installs Kiro's advertised model catalog as a fallback layer
// behind the built-in mapping table, so a model Kiro launches after this build
// resolves with the right context window and effort enum instead of falling
// through to pass-through defaults. Best-effort: every failure path leaves the
// built-in tables untouched.
//
// It runs in the background because it needs a credential, and blocking startup
// on a network round trip would delay the listener for no benefit — the built-in
// table already covers every model shipped with this build.
func discoverModels(ctx context.Context, authMgr *auth.AuthManager, regionOverride string) {
	ctx, cancel := context.WithTimeout(ctx, modelDiscoveryTimeout)
	defer cancel()

	creds, err := authMgr.GetToken(ctx)
	if err != nil {
		slog.Debug("model discovery skipped: no credentials", "err", err)
		return
	}
	if creds.ProfileARN == "" {
		// API keys carry no profile ARN, and the API rejects a request without
		// one. Nothing to do but keep the built-in table.
		slog.Debug("model discovery skipped: credential has no profile ARN", "auth_type", creds.AuthType)
		return
	}
	region := creds.Region
	if regionOverride != "" {
		region = regionOverride
	}

	catalog, err := kirocatalog.New().List(ctx, kirocatalog.Request{
		Token:      creds.AccessToken,
		Region:     region,
		ProfileARN: creds.ProfileARN,
	})
	if err != nil {
		slog.Warn("model discovery failed, using built-in model table", "region", region, "err", err)
		return
	}

	entries := make([]models.CatalogModel, 0, len(catalog))
	for _, m := range catalog {
		entries = append(entries, models.CatalogModel{
			ID:             m.ID,
			MaxInputTokens: m.MaxInputTokens,
			EffortEnum:     m.EffortEnum,
		})
	}
	added := models.SetCatalog(entries)
	slog.Info("model catalog discovered",
		"region", region, "advertised", len(catalog), "new_models", added)
}

func buildServer(authMgr *auth.AuthManager, client kiroclient.Client, cfg config.Config, webSearch websearch.Provider) *server.Server {
	opts := []server.ServerOption{
		server.WithKeepAliveInterval(cfg.KeepAliveInterval),
		server.WithPromoteOnThinking(cfg.PromoteOnThinking),
		server.WithMaxRequestBody(cfg.MaxRequestBody),
	}
	if webSearch != nil {
		opts = append(opts, server.WithWebSearch(webSearch, cfg.WebSearch.MaxResults))
	}
	if cfg.OTel {
		opts = append(opts, server.WithOTel(cfg.OTelBodyLimit))
	}
	if cfg.Debug {
		opts = append(opts, server.WithCapture(true))
	}
	return server.New(authMgr, cfg.APIKey, client, opts...)
}

func isLoopback(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// awaitShutdown registers a SIGINT/SIGTERM handler that gracefully stops the
// HTTP server, flushes OTel spans, and closes the log file. Returns a channel
// that closes when shutdown is complete.
func awaitShutdown(httpSrv *http.Server, otelShutdown func(context.Context) error, logCloser interface{ Close() error }) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		sig := <-sigCh
		slog.Info("shutting down", "signal", sig.String())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(ctx); err != nil {
			slog.Error("shutdown error", "err", err)
		}
		if otelShutdown != nil {
			if err := otelShutdown(ctx); err != nil {
				slog.Error("otel shutdown error", "err", err)
			}
		}
		if err := logCloser.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "log close error: %v\n", err)
		}
		close(done)
	}()
	return done
}
