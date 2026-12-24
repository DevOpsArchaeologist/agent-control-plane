// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Command agentgw is an agent control plane gateway: it proxies LLM, MCP and
// A2A traffic and governs each agent run (budgets, loops, policy, audit).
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
	"syscall"
	"time"

	"agentgw/internal/admin"
	"agentgw/internal/config"
	"agentgw/internal/gateway"
	"agentgw/internal/governor"
	"agentgw/internal/ledger"
	"agentgw/internal/otlp"
	"agentgw/internal/registry"
	"agentgw/internal/router"
	"agentgw/internal/runctx"

	"github.com/redis/go-redis/v9"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "agentgw:", err)
		os.Exit(1)
	}
}

func run() error {
	cfgPath := flag.String("config", "agentgw.yaml", "path to config file")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("version", version)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	auth, err := runctx.NewAuthenticator(cfg)
	if err != nil {
		return err
	}
	var redisClient *redis.Client
	if cfg.State.Redis != nil {
		rawURL := os.Getenv(cfg.State.Redis.URLEnv)
		if rawURL == "" {
			return fmt.Errorf("state.redis.url_env %q is empty", cfg.State.Redis.URLEnv)
		}
		opts, err := redis.ParseURL(rawURL)
		if err != nil {
			return fmt.Errorf("state.redis.url_env %q is not a valid Redis URL", cfg.State.Redis.URLEnv)
		}
		redisClient = redis.NewClient(opts)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err = redisClient.Ping(ctx).Err()
		cancel()
		if err != nil {
			_ = redisClient.Close()
			return fmt.Errorf("connect to shared Redis state: %w", err)
		}
		defer func() {
			if err := redisClient.Close(); err != nil {
				log.Warn("Redis close", "err", err)
			}
		}()
	}

	var agentRegistry *registry.PostgresStore
	if cfg.AgentRegistry.DatabaseURLEnv != "" {
		dsn := os.Getenv(cfg.AgentRegistry.DatabaseURLEnv)
		if dsn == "" {
			return fmt.Errorf("agent_registry.database_url_env %q is empty", cfg.AgentRegistry.DatabaseURLEnv)
		}
		dbCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		agentRegistry, err = registry.OpenPostgres(dbCtx, dsn)
		cancel()
		if err != nil {
			return fmt.Errorf("initialize agent registry: %w", err)
		}
		defer func() {
			if err := agentRegistry.Close(); err != nil {
				log.Warn("agent registry close", "err", err)
			}
		}()
	}

	var sink ledger.Sink = &ledger.StdoutSink{}
	if p := cfg.Ledger.Path; p != "" && p != "stdout" {
		if sink, err = ledger.NewFileSink(p); err != nil {
			return fmt.Errorf("open ledger: %w", err)
		}
	}
	if o := cfg.Ledger.OTLP; o != nil {
		sink = ledger.Multi(sink, otlp.New(o, nil))
		log.Info("exporting ledger over OTLP", "endpoint", o.Endpoint, "logs", o.LogsOn(), "traces", o.TracesOn())
	}
	led := ledger.New(sink)
	defer func() {
		if err := led.Close(); err != nil {
			log.Warn("ledger close", "err", err)
		}
	}()

	token := ""
	if cfg.AdminTokenEnv != "" {
		token = os.Getenv(cfg.AdminTokenEnv)
	}
	if token == "" && !isLoopback(cfg.AdminListen) {
		return fmt.Errorf("admin_listen %q is not loopback; set admin_token_env to a non-empty variable", cfg.AdminListen)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	gov := governor.New(cfg)
	if redisClient != nil {
		gov = governor.NewRedis(cfg, redisClient, log)
	}
	rt := router.New(cfg)
	rt.Start(ctx, log)

	var gwServer *gateway.Server
	if redisClient != nil {
		gwServer, err = gateway.NewWithRedis(cfg, auth, gov, led, rt, log, redisClient)
	} else {
		gwServer, err = gateway.New(cfg, auth, gov, led, rt, log)
	}
	if err != nil {
		return fmt.Errorf("initialize gateway: %w", err)
	}
	defer gwServer.Close()
	gw := &http.Server{
		Addr:              cfg.Listen,
		Handler:           gwServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	adminServer := admin.New(gov, led, token).WithToolPins(gwServer.ToolPins()).
		WithQuotas(gwServer.Quotas()).WithModelActivity(gwServer.ModelActivity()).
		WithAuthorization(gwServer.Authorization())
	if agentRegistry != nil {
		adminServer.WithRegistry(agentRegistry, cfg.AgentRegistry.TenantID)
	}
	adm := &http.Server{
		Addr:              cfg.AdminListen,
		Handler:           adminServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	servers := []*http.Server{gw, adm}
	if cfg.MetricsListen != "" {
		servers = append(servers, &http.Server{
			Addr:              cfg.MetricsListen,
			Handler:           adminServer.MetricsHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		})
	}

	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				ids, err := gov.Sweep()
				if err != nil {
					log.Error("sweep run state", "err", err)
					continue
				}
				for _, id := range ids {
					led.Forget(id)
				}
			}
		}
	}()

	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func(srv *http.Server) {
			log.Info("listening", "addr", srv.Addr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}(srv)
	}

	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(sctx)
	}
	return nil
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
