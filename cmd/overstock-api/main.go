// Command overstock-api runs the Overstock API and its maintenance commands.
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

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GuiRuizz/overstock-api/internal/server"
	"github.com/GuiRuizz/overstock-api/migrations"
)

const usage = `Usage: overstock-api <command>

Commands:
  serve      Run the API
  migrate    Apply pending database migrations`

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	command := ""
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	var err error
	switch command {
	case "serve":
		err = serve(ctx)
	case "migrate":
		err = migrate(ctx)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		slog.Error("command failed", "command", command, "error", err)
		os.Exit(1)
	}
}

func requiredEnv(name string) (string, error) {
	value := os.Getenv(name)
	if value == "" {
		return "", fmt.Errorf("environment variable %s is not set", name)
	}
	return value, nil
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func migrate(ctx context.Context) error {
	url, err := requiredEnv("MIGRATION_DATABASE_URL")
	if err != nil {
		return err
	}
	applied, err := migrations.Up(ctx, url)
	if err != nil {
		return err
	}
	slog.Info("database is current", "applied", applied)
	return nil
}

func connect(ctx context.Context) (*pgxpool.Pool, error) {
	url, err := requiredEnv("DATABASE_URL")
	if err != nil {
		return nil, err
	}
	return pgxpool.New(ctx, url)
}

func serve(ctx context.Context) error {
	db, err := connect(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	handler, err := server.New(db, envOr("MINIMUM_APP_VERSION", "1.0.0"))
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              envOr("HTTP_ADDR", "127.0.0.1:8090"),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("listening", "address", srv.Addr)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-failed; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
