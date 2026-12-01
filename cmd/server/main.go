package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"verifiedpoc/internal/api"
	"verifiedpoc/internal/provider"
	"verifiedpoc/internal/store"
	"verifiedpoc/internal/verify"
	"verifiedpoc/internal/worker"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	addr := ":" + env("PORT", "8080")
	workers, _ := strconv.Atoi(env("WORKERS", "4"))

	// Swap provider.NewMock for a real aggregator client here.
	prov := provider.NewMock(300 * time.Millisecond)
	engine := verify.New(prov, verify.DefaultConfig())
	st := store.NewMemory()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool := worker.New(st, engine, 1000)
	pool.Start(ctx, workers)

	srv := &http.Server{
		Addr:              addr,
		Handler:           api.New(st, pool).Routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		slog.Info("listening", "addr", addr, "workers", workers)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
	pool.Wait()
	slog.Info("stopped")
}
