package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/eugene-ruby/container-runner/internal/runner"
)

func main() {
	if e := run(); e != nil {
		slog.Error(e.Error())
		os.Exit(1)
	}
}
func run() error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("container-runner requires native Linux")
	}
	config, e := runner.LoadConfig()
	if e != nil {
		return e
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: config.LogLevel}))
	slog.SetDefault(logger)
	lock, e := runner.AcquireLock(runner.LockPath)
	if e != nil {
		return fmt.Errorf("cannot acquire singleton lock (another Runner may be running)")
	}
	defer lock.Close()
	store, e := runner.OpenStore(config.DatabasePath)
	if e != nil {
		return fmt.Errorf("cannot open or migrate SQLite")
	}
	defer store.DB.Close()
	engine, e := runner.NewDocker()
	if e != nil {
		return fmt.Errorf("cannot configure Docker client: %w", e)
	}
	defer engine.Client.Close()
	service := runner.NewService(store, engine)
	startup, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if e = engine.Health(startup); e != nil {
		return fmt.Errorf("Docker Engine is unavailable or is not Linux")
	}
	if e = service.Reconcile(startup); e != nil {
		return fmt.Errorf("startup reconciliation failed")
	}
	if e = service.Retain(startup, config.RetentionDays); e != nil {
		return fmt.Errorf("startup retention failed")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	server := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", config.Port), Handler: runner.NewAPI(service, config.APIKey, logger), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 130 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384, BaseContext: func(net.Listener) context.Context { return ctx }}
	listener, e := net.Listen("tcp4", server.Addr)
	if e != nil {
		return fmt.Errorf("cannot bind HTTP loopback port")
	}
	retentionDone := make(chan struct{})
	go func() {
		defer close(retentionDone)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if e := service.Retain(ctx, config.RetentionDays); e != nil && !errors.Is(e, context.Canceled) {
					logger.Error("retention failed")
				}
			}
		}
	}()
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	logger.Info("runner listening", "address", server.Addr)
	select {
	case <-ctx.Done():
	case e = <-served:
		stop()
	}
	shutdown, done := context.WithTimeout(context.Background(), 20*time.Second)
	defer done()
	if err := server.Shutdown(shutdown); err != nil {
		_ = server.Close()
	}
	<-retentionDone
	if e != nil && !errors.Is(e, http.ErrServerClosed) {
		return fmt.Errorf("HTTP server stopped unexpectedly")
	}
	return nil
}
