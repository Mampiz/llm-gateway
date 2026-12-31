// Command gateway runs the LLM gateway HTTP server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Mampiz/llm-gateway/internal/audit"
	"github.com/Mampiz/llm-gateway/internal/auth"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Mampiz/llm-gateway/internal/budget"
	"github.com/Mampiz/llm-gateway/internal/cache"
	"github.com/Mampiz/llm-gateway/internal/config"
	"github.com/Mampiz/llm-gateway/internal/metrics"
	"github.com/Mampiz/llm-gateway/internal/policy"
	"github.com/Mampiz/llm-gateway/internal/provider"
	"github.com/Mampiz/llm-gateway/internal/provider/anthropic"
	"github.com/Mampiz/llm-gateway/internal/provider/azure"
	"github.com/Mampiz/llm-gateway/internal/provider/mock"
	"github.com/Mampiz/llm-gateway/internal/provider/openai"
	"github.com/Mampiz/llm-gateway/internal/ratelimit"
	"github.com/Mampiz/llm-gateway/internal/server"
)

// shutdownGrace is how long in-flight requests get after the drain signal.
// Streams are told to wind up first, so this only has to cover the tail.
const shutdownGrace = 20 * time.Second

// version is stamped at build time with -ldflags "-X main.version=...".
// It stays "dev" for local builds.
var version = "dev"

func main() {
	// A tiny escape hatch so issuing a key needs no other tooling installed.
	if len(os.Args) > 1 && os.Args[1] == "-genkey" {
		key, err := auth.Generate()
		if err != nil {
			slog.Error("fatal", "error", err)
			os.Exit(1)
		}
		fmt.Println(key)
		return
	}

	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

// run exists so every exit path can return an error instead of calling
// os.Exit deep inside the program, which would skip deferred cleanup.
func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := newLogger(cfg.LogLevel)

	// A short budget for the dependencies that must be reachable at startup.
	ctxStartup, cancelStartup := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelStartup()

	reg, err := buildRegistry(cfg)
	if err != nil {
		return err
	}

	var keys auth.Store
	var rules *policy.Policy
	if cfg.AuthDisabled {
		logger.Warn("client authentication is DISABLED: anyone who can reach this port can spend the budget")
	} else {
		store, err := auth.NewStaticStore(cfg.APIKeys)
		if err != nil {
			return fmt.Errorf("loading API keys: %w", err)
		}
		keys = store
		logger.Info("client authentication enabled", "keys", keys.Len())

		if cfg.PolicyFile != "" {
			if rules, err = policy.Load(cfg.PolicyFile, store.Names()); err != nil {
				return fmt.Errorf("loading the policy: %w", err)
			}
			logger.Info("policy enabled", "teams", len(rules.Teams))
		}
	}

	limiter, err := buildLimiter(ctxStartup, cfg, logger)
	if err != nil {
		return err
	}
	if limiter != nil {
		defer func() { _ = limiter.Close() }()
	}

	ledger, err := buildLedger(ctxStartup, cfg, rules, logger)
	if err != nil {
		return err
	}
	defer func() { _ = ledger.Close() }()

	var trail *audit.Log
	if cfg.AuditLog != "" {
		if trail, err = audit.Open(cfg.AuditLog); err != nil {
			return fmt.Errorf("opening the audit log: %w", err)
		}
		defer func() { _ = trail.Close() }()
	}

	fallbacks, err := provider.ParseFallbacks(cfg.FallbackModels)
	if err != nil {
		return fmt.Errorf("parsing GATEWAY_FALLBACK_MODELS: %w", err)
	}
	if len(fallbacks) > 0 {
		logger.Info("automatic fallback enabled", "chains", len(fallbacks))
	}

	// A dedicated registry rather than the default one: the process publishes
	// what it chooses to, not whatever any dependency happened to register.
	promReg := prometheus.NewRegistry()
	promReg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	m := metrics.New(promReg)
	metricsHandler := promhttp.HandlerFor(promReg, promhttp.HandlerOpts{})

	responses, err := buildCache(ctxStartup, cfg, logger)
	if err != nil {
		return err
	}
	if responses != nil {
		defer func() { _ = responses.Close() }()
	}

	gw := server.New(reg, logger, cfg.RequestTimeout, version).
		WithAuth(keys).
		WithPolicy(rules, ledger).
		WithAudit(trail).
		WithCache(responses, cfg.CacheTTL, cfg.CacheScope).
		WithMetrics(m, metricsHandler).
		WithRateLimiter(limiter).
		WithFallback(fallbacks,
			provider.RetryPolicy{
				Attempts:  cfg.RetryAttempts,
				BaseDelay: cfg.RetryBaseDelay,
				MaxDelay:  5 * time.Second,
			},
			provider.BreakerConfig{
				Threshold: cfg.BreakerThreshold,
				Cooldown:  cfg.BreakerCooldown,
			}).
		WithStreamTimings(cfg.StreamIdleTimeout, cfg.StreamHeartbeat).
		WithStreamMaxDuration(cfg.StreamMaxDuration)

	if rules != nil {
		promReg.MustRegister(metrics.Budgets(gw.Budgets))
	}

	srv := &http.Server{
		Addr:    cfg.Addr,
		Handler: gw.Handler(),

		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout is deliberately left at zero. It caps the time from the
		// end of the request headers to the end of the response, which would
		// cut long completions short and make SSE streaming impossible in
		// phase 3. Per-request deadlines live on the context instead.
	}

	// signal.NotifyContext gives a context that is cancelled on SIGINT/SIGTERM,
	// which is how a container tells us it is about to be stopped.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// ListenAndServe blocks, so it runs in its own goroutine and reports its
	// outcome through a buffered channel. The buffer of 1 matters: if main
	// returns via the shutdown path instead, nobody ever receives from this
	// channel, and an unbuffered send would block that goroutine forever.
	errCh := make(chan error, 1)
	go func() {
		logger.Info("gateway listening", "addr", cfg.Addr, "providers", reg.Names(), "version", version)
		errCh <- srv.ListenAndServe()
	}()

	// Wait for whichever happens first: the server dying, or a shutdown signal.
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining connections")
	}

	// Tell in-flight streamed answers to wind up before waiting on them. A
	// stream can legitimately run for minutes, so without this the grace
	// period below would always expire and every stream would be cut
	// mid-frame with no explanation.
	gw.Drain()

	// Shutdown stops accepting new connections and waits for in-flight
	// handlers to finish, up to this grace period.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		// The deadline passing is not a failure of the process: it means some
		// connection outlived the grace period. Close it and exit cleanly, or
		// an orchestrator reads a normal rolling deploy as a crash.
		logger.Warn("shutdown grace period expired, closing remaining connections", "error", err)
		_ = srv.Close()
		return nil
	}
	logger.Info("gateway stopped cleanly")
	return nil
}

// buildLedger picks where the spending of the teams is counted. Without a budget
// nothing reads it, so it stays in this process.
func buildLedger(ctx context.Context, cfg *config.Config, rules *policy.Policy, logger *slog.Logger) (*budget.Ledger, error) {
	if rules == nil || !rules.HasBudgets() {
		return budget.NewMemory(), nil
	}
	if cfg.RedisURL == "" {
		logger.Warn("budgets are in-process: each instance has its own, and a restart starts them from zero")
		return budget.NewMemory(), nil
	}
	ledger, err := budget.NewRedis(ctx, cfg.RedisURL)
	if err != nil {
		return nil, fmt.Errorf("connecting the budgets: %w", err)
	}
	return ledger, nil
}

// buildCache picks where completed answers live: Redis when one is
// configured, this process otherwise, and nowhere when the TTL is zero.
//
// The in-process one is merely unhelpful across replicas rather than wrong:
// they miss on each other's entries, which costs money, not correctness.
func buildCache(ctx context.Context, cfg *config.Config, logger *slog.Logger) (cache.Cache, error) {
	if cfg.CacheTTL <= 0 {
		return nil, nil
	}

	if cfg.RedisURL == "" {
		logger.Info("response cache is in-process",
			"ttl", cfg.CacheTTL, "scope", cfg.CacheScope, "max_entries", cfg.CacheMaxEntries)
		return cache.NewMemory(cfg.CacheMaxEntries), nil
	}

	c, err := cache.NewRedis(ctx, cfg.RedisURL)
	if err != nil {
		return nil, fmt.Errorf("connecting the response cache: %w", err)
	}
	logger.Info("response cache is shared through redis",
		"ttl", cfg.CacheTTL, "scope", cfg.CacheScope)
	return c, nil
}

// buildLimiter picks the rate limiter that matches the deployment: Redis when
// one is configured, in-process otherwise, and none at all when the rate is
// zero or less.
//
// The in-process one is correct for a single instance and wrong for several:
// three replicas each allowing the configured rate allow three times the
// intended limit. That is why a Redis URL is what turns the limit real.
func buildLimiter(ctx context.Context, cfg *config.Config, logger *slog.Logger) (ratelimit.Limiter, error) {
	if cfg.RateLimitRPS <= 0 {
		logger.Warn("rate limiting is disabled: any caller can spend the whole budget")
		return nil, nil
	}

	rlCfg := ratelimit.Config{Rate: cfg.RateLimitRPS, Burst: cfg.RateLimitBurst}

	if cfg.RedisURL == "" {
		logger.Warn("rate limiting is in-process: correct for one instance, too permissive for several",
			"rps", cfg.RateLimitRPS, "burst", cfg.RateLimitBurst)
		return ratelimit.NewMemory(rlCfg)
	}

	l, err := ratelimit.NewRedis(ctx, cfg.RedisURL, rlCfg)
	if err != nil {
		return nil, fmt.Errorf("connecting the rate limiter: %w", err)
	}
	logger.Info("rate limiting is distributed",
		"rps", cfg.RateLimitRPS, "burst", cfg.RateLimitBurst)
	return l, nil
}

// buildRegistry wires the providers that are configured and declares which
// model names route to each of them.
//
// The prefixes live here, in the composition root, rather than inside the
// registry or the provider packages: routing policy is a deployment decision,
// not something a vendor client should hardcode.
func buildRegistry(cfg *config.Config) (*provider.Registry, error) {
	reg := provider.NewRegistry()
	reg.Register(mock.New(), "mock-")

	if cfg.OpenAIAPIKey != "" {
		reg.Register(
			openai.New(cfg.OpenAIAPIKey, cfg.OpenAIBaseURL, nil),
			"gpt-", "o1-", "o3-", "o4-", "chatgpt-",
		)
	}

	if cfg.AnthropicAPIKey != "" {
		reg.Register(
			anthropic.New(cfg.AnthropicAPIKey, cfg.AnthropicBaseURL, cfg.AnthropicMaxTokens, nil),
			"claude-",
		)
	}

	if cfg.AzureEndpoint != "" {
		credential := azure.Key(cfg.AzureAPIKey)
		if cfg.AzureAPIKey == "" {
			id := cfg.AzureIdentity
			credential = (&azure.Identity{
				Authority: id.Authority, Tenant: id.Tenant, ClientID: id.ClientID,
				TokenFile: id.TokenFile, Scope: id.Scope, HTTP: http.DefaultClient,
			}).Authorize
		}
		resource, err := azure.New(cfg.AzureEndpoint, credential, nil)
		if err != nil {
			return nil, err
		}
		reg.Register(resource, azure.Prefix)
	}

	// GATEWAY_PROVIDER names the fallback for models that match no prefix.
	if err := reg.SetDefault(cfg.Provider); err != nil {
		return nil, fmt.Errorf("%w (is its API key set?)", err)
	}
	return reg, nil
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
