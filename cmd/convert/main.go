package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Janne6565/convert-backend/internal/api"
	"github.com/Janne6565/convert-backend/internal/config"
	"github.com/Janne6565/convert-backend/internal/engine"
	"github.com/Janne6565/convert-backend/internal/queue"
	"github.com/Janne6565/convert-backend/internal/store"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == engine.SandboxCommand {
		fmt.Fprintln(os.Stderr, engine.Sandbox(os.Args[2:]))
		os.Exit(126)
	}
	if err := serve(); err != nil {
		slog.Error("convert stopped", "error", err)
		os.Exit(1)
	}
}

func serve() error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	db, err := store.Open(filepath.Join(cfg.DataDir, "convert.db"))
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	q := &queue.Queue{
		Store: db, DataDir: cfg.DataDir, MinFreeBytes: cfg.MinFreeBytes, Retention: cfg.Retention,
		HeavySlots: cfg.HeavySlots, LightSlots: cfg.LightSlots, Log: log,
	}
	server := &api.Server{Store: db, Queue: q, Retention: cfg.Retention, DevUser: cfg.DevUser, Log: log}
	q.Changed = server.Notify
	if err := q.Init(); err != nil {
		return err
	}
	if cfg.DevUser != "" {
		log.Warn("everybody is signed in", "as", cfg.DevUser)
	}

	failed := make(chan error, 2)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := q.Run(ctx); err != nil {
			failed <- err
		}
	}()
	// No read or write timeout: chunks, downloads and the event stream may all take long.
	srv := &http.Server{
		Addr: cfg.ListenAddr, Handler: server.Handler(),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	go func() { failed <- srv.ListenAndServe() }()
	log.Info("listening", "addr", cfg.ListenAddr)

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdown)
	<-stopped
	return err
}
