// Command slopensearch serves the OpenSearch REST API (see internal/httpapi).
// Configuration comes from CLI flags (--host, --port, --data-dir, -Epath.data=...,
// --in-memory, --pprof-addr) and environment variables (HOST, PORT, SLOP_DATA_DIR,
// SLOP_IN_MEMORY, SLOP_PPROF_ADDR, SLOP_LOG_LEVEL, SLOP_LOG_FORMAT).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"slopensearch/internal/cluster"
	"slopensearch/internal/httpapi"
)

type config struct {
	host        string
	port        string
	dataDir     string
	inMemory    bool
	pprofAddr   string
	memoryLimit string
}

func parseConfig(args []string) config {
	cfg := config{
		host:        os.Getenv("HOST"),
		port:        os.Getenv("PORT"),
		dataDir:     os.Getenv("SLOP_DATA_DIR"),
		pprofAddr:   strings.TrimSpace(os.Getenv("SLOP_PPROF_ADDR")),
		memoryLimit: strings.TrimSpace(os.Getenv("SLOP_MEMORY_LIMIT")),
	}
	if v := strings.TrimSpace(os.Getenv("SLOP_IN_MEMORY")); v != "" {
		if on, err := strconv.ParseBool(v); err == nil && on {
			cfg.inMemory = true
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--in-memory":
			cfg.inMemory = true
		case strings.HasPrefix(a, "--data-dir="):
			cfg.dataDir = strings.TrimPrefix(a, "--data-dir=")
		case strings.HasPrefix(a, "-Epath.data="):
			cfg.dataDir = strings.TrimPrefix(a, "-Epath.data=")
		case a == "--data-dir" && i+1 < len(args):
			i++
			cfg.dataDir = args[i]
		case strings.HasPrefix(a, "--host="):
			cfg.host = strings.TrimPrefix(a, "--host=")
		case a == "--host" && i+1 < len(args):
			i++
			cfg.host = args[i]
		case strings.HasPrefix(a, "--port="):
			cfg.port = strings.TrimPrefix(a, "--port=")
		case a == "--port" && i+1 < len(args):
			i++
			cfg.port = args[i]
		case strings.HasPrefix(a, "--pprof-addr="):
			cfg.pprofAddr = strings.TrimPrefix(a, "--pprof-addr=")
		case a == "--pprof-addr" && i+1 < len(args):
			i++
			cfg.pprofAddr = args[i]
		case strings.HasPrefix(a, "--memory-limit="):
			cfg.memoryLimit = strings.TrimPrefix(a, "--memory-limit=")
		case a == "--memory-limit" && i+1 < len(args):
			i++
			cfg.memoryLimit = args[i]
		}
	}
	if cfg.host == "" {
		cfg.host = "127.0.0.1"
	}
	if cfg.port == "" {
		cfg.port = "9200"
	}
	if cfg.inMemory {
		cfg.dataDir = ""
	} else if cfg.dataDir == "" {
		cfg.dataDir = "data"
	}
	return cfg
}

func newLogger() *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SLOP_LOG_LEVEL"))) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("SLOP_LOG_FORMAT")), "json") {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}

func main() {
	logger := newLogger()
	slog.SetDefault(logger)

	cfg := parseConfig(os.Args[1:])
	addr := net.JoinHostPort(cfg.host, cfg.port)
	tlsConfig, err := loadTLSConfig(os.Getenv("SLOP_TLS_CERT_FILE"), os.Getenv("SLOP_TLS_KEY_FILE"), os.Getenv("SLOP_TLS_CLIENT_CA_FILE"))
	if err != nil {
		logger.Error("invalid TLS configuration", "err", err)
		os.Exit(1)
	}
	security, err := loadSecurity(os.Getenv("SLOP_AUTH_FILE"), tlsConfig != nil)
	if err != nil {
		logger.Error("invalid authentication configuration", "err", err)
		os.Exit(1)
	}
	var memLimit uint64
	var memDisabled bool
	if cfg.memoryLimit != "" {
		var err error
		memLimit, memDisabled, err = httpapi.ParseMemoryLimit(cfg.memoryLimit)
		if err != nil {
			logger.Error("invalid memory limit", "value", cfg.memoryLimit, "err", err)
			os.Exit(1)
		}
	}
	if soft := httpapi.ConfigureRuntimeMemoryLimit(memLimit, memDisabled); soft > 0 {
		logger.Info("configured Go runtime memory limit", "gomemlimit_bytes", soft)
	}
	server := httpapi.NewServer()
	if cfg.memoryLimit != "" {
		server.SetMemoryLimit(memLimit, memDisabled)
	}
	if err := server.OpenPersistence(cfg.dataDir); err != nil {
		logger.Error("failed to open persistence", "dir", cfg.dataDir, "err", err)
		os.Exit(1)
	}
	cm, err := cluster.New(cluster.ConfigFromEnv(addr, cfg.dataDir, cfg.inMemory))
	if err != nil {
		logger.Error("failed to initialize cluster", "err", err)
		os.Exit(1)
	}
	cm.SetLocalHandler(server)
	if err := cm.Start(); err != nil {
		logger.Error("failed to start cluster transport", "err", err)
		os.Exit(1)
	}
	defer cm.Stop()
	server.SetCluster(cm)
	if cfg.pprofAddr != "" {
		go func() {
			logger.Info("pprof listening", "addr", cfg.pprofAddr)
			if err := http.ListenAndServe(cfg.pprofAddr, nil); err != nil {
				logger.Warn("pprof server stopped", "err", err)
			}
		}()
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           security.wrap(server),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		TLSConfig:         tlsConfig,
	}
	fmt.Println("slopensearch (go) listening on " + addr + server.PersistenceDescription())
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Error("failed to listen", "addr", addr, "err", err)
		os.Exit(1)
	}
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		var err error
		if tlsConfig != nil {
			err = srv.ServeTLS(ln, "", "")
		} else {
			err = srv.Serve(httpapi.NewListener(ln))
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	select {
	case err := <-serveErr:
		if err != nil {
			logger.Error("server error", "err", err)
			os.Exit(1)
		}
	case <-sigCtx.Done():
		logger.Info("shutdown signal received, draining connections")
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			logger.Error("shutdown error", "err", err)
			os.Exit(1)
		}
		if err := server.FlushPersistence(); err != nil {
			logger.Error("persistence flush error", "err", err)
			os.Exit(1)
		}
	}
}
