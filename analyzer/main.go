// logs-analyze: has Claude review the newest collected day of the log archive
// every evening (or on demand) and shows the problems that were not resolved
// in its own small web UI.
//
// It reads the archive through the read-only mount and writes only to its
// own state directory (settings, reports, run history).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

type config struct {
	DataDir        string
	StateDir       string
	Listen         string
	BasePath       string // e.g. "/analyze" when a proxy routes that path here
	Title          string
	AuthFile       string
	WebUIURL       string // base URL of logs-webui, for links to the log files
	TrustedOrigins []string
	APIKeySet      bool
	GitHub         githubConfig
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig() (config, error) {
	cfg := config{
		DataDir:  envStr("LOGS_DATA_DIR", "/mnt/logs-ro"),
		StateDir: envStr("LOGS_ANALYZE_STATE_DIR", envStr("STATE_DIRECTORY", "/var/lib/logs-analyze")),
		Listen:   envStr("LOGS_ANALYZE_LISTEN", "127.0.0.1:8485"),
		BasePath: strings.TrimRight(os.Getenv("LOGS_ANALYZE_BASE_PATH"), "/"),
		Title:    envStr("LOGS_ANALYZE_TITLE", "Log review"),
		AuthFile: os.Getenv("LOGS_ANALYZE_BASIC_AUTH_FILE"),
		WebUIURL: strings.TrimRight(os.Getenv("LOGS_ANALYZE_WEBUI_URL"), "/"),
	}
	if cfg.BasePath != "" && (!strings.HasPrefix(cfg.BasePath, "/") || strings.ContainsAny(cfg.BasePath, " ?#\"'<>")) {
		return cfg, fmt.Errorf("LOGS_ANALYZE_BASE_PATH must start with / and contain no spaces or quotes, got %q", cfg.BasePath)
	}
	for _, o := range strings.Fields(strings.ReplaceAll(os.Getenv("LOGS_ANALYZE_TRUSTED_ORIGINS"), ",", " ")) {
		cfg.TrustedOrigins = append(cfg.TrustedOrigins, o)
	}
	cfg.APIKeySet = strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")) != ""
	gh, err := loadGitHubConfig()
	if err != nil {
		return cfg, err
	}
	cfg.GitHub = gh
	return cfg, nil
}

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	runDay := flag.String("run", "", "review this day (YYYY-MM-DD, or \"latest\") once, print the result and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	log.SetFlags(0) // journald adds timestamps

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	a, err := newApp(cfg, newClaudeClient())
	if err != nil {
		log.Fatalf("startup: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *runDay != "" {
		os.Exit(a.runOnce(ctx, *runDay))
	}

	go a.scheduler(ctx, 30*time.Second)

	h, err := a.handler()
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	go func() {
		<-ctx.Done()
		a.cancelRun()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	keyNote := "API key set"
	if !cfg.APIKeySet {
		keyNote = "no ANTHROPIC_API_KEY: reviews cannot run"
	}
	ghNote := "GitHub issues off"
	if cfg.GitHub.enabled() {
		ghNote = fmt.Sprintf("GitHub issues in %s from severity %s", cfg.GitHub.Repo, cfg.GitHub.MinSeverity)
	} else if cfg.GitHub.Repo != "" {
		ghNote = "GitHub issues off: LOGS_ANALYZE_GITHUB_REPO is set but LOGS_ANALYZE_GITHUB_TOKEN is empty"
	}
	log.Printf("logs-analyze %s listening on http://%s%s/ (data: %s, state: %s, %s, %s)",
		version, cfg.Listen, cfg.BasePath, cfg.DataDir, cfg.StateDir, keyNote, ghNote)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server: %v", err)
	}
}
