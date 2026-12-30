// Command overstock-api runs the Overstock API and its maintenance commands.
package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/term"

	"github.com/GuiRuizz/overstock-api/internal/erp"
	"github.com/GuiRuizz/overstock-api/internal/photos"
	"github.com/GuiRuizz/overstock-api/internal/server"
	"github.com/GuiRuizz/overstock-api/migrations"
)

const usage = `Usage: overstock-api <command>

Commands:
  serve                                    Run the API
  migrate                                  Apply pending database migrations
  superadmin <username> <display name>     Create the superadmin, or replace the name and password of
                                           the one there is
  create-admin <company> <username> <display name>
                                           Add an administrator to a company that has no active one

The last two ask for the password, or read it from standard input.`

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
	case "superadmin":
		err = withPassword(ctx, os.Args[2:], 2, func(db *pgxpool.Pool, args []string, password string) error {
			return server.SetSuperadmin(ctx, db, args[0], args[1], password)
		})
	case "create-admin":
		err = withPassword(ctx, os.Args[2:], 3, func(db *pgxpool.Pool, args []string, password string) error {
			return server.CreateAdmin(ctx, db, args[0], args[1], args[2], password)
		})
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
	return server.OpenDB(ctx, url)
}

func withPassword(ctx context.Context, args []string, count int, run func(*pgxpool.Pool, []string, string) error) error {
	if len(args) != count {
		return fmt.Errorf("this command needs %d arguments:\n%s", count, usage)
	}
	password, err := readPassword()
	if err != nil {
		return err
	}
	db, err := connect(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := run(db, args, password); err != nil {
		return err
	}
	slog.Info("saved", "username", args[count-2])
	return nil
}

func readPassword() (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && err != io.EOF {
			return "", err
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	var typed [2]string
	for i, prompt := range []string{"Password: ", "Repeat the password: "} {
		fmt.Fprint(os.Stderr, prompt)
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		typed[i] = string(b)
	}
	if typed[0] != typed[1] {
		return "", errors.New("the passwords differ")
	}
	return typed[0], nil
}

func cleanUpHourly(ctx context.Context, db *pgxpool.Pool) {
	for {
		if err := server.Cleanup(ctx, db); err != nil && ctx.Err() == nil {
			slog.Error("cleanup failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}

// photoStore returns nil if no storage is set.
func photoStore() (server.PhotoStore, error) {
	endpoint := os.Getenv("S3_ENDPOINT")
	if endpoint == "" {
		slog.Warn("no photo storage: photos cannot be saved or shown")
		return nil, nil
	}
	accessKey, err := requiredEnv("S3_ACCESS_KEY")
	if err != nil {
		return nil, err
	}
	secretKey, err := requiredEnv("S3_SECRET_KEY")
	if err != nil {
		return nil, err
	}
	return photos.New(endpoint, accessKey, secretKey, envOr("S3_BUCKET", "overstock"))
}

func serve(ctx context.Context) error {
	db, err := connect(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	interval, err := time.ParseDuration(envOr("SYNC_INTERVAL", "5m"))
	if err != nil || interval <= 0 {
		return errors.New("SYNC_INTERVAL must be a duration above zero, such as 5m")
	}
	var source erp.Source
	if path := os.Getenv("ERP_FAKE_FILE"); path != "" {
		source = &erp.Fake{Path: path}
		slog.Warn("the fake ERP is active: products and stock are made up", "file", path)
	}
	credentialsKey, err := base64.StdEncoding.DecodeString(os.Getenv("ERP_CREDENTIALS_KEY"))
	if err != nil {
		return errors.New("ERP_CREDENTIALS_KEY must be Base64")
	}
	if len(credentialsKey) == 0 {
		slog.Warn("no ERP_CREDENTIALS_KEY: companies cannot connect an ERP")
	}
	syncer, err := server.NewSyncer(db, source, credentialsKey, interval)
	if err != nil {
		return err
	}
	store, err := photoStore()
	if err != nil {
		return err
	}
	handler, err := server.New(db, syncer, store, envOr("MINIMUM_APP_VERSION", "1.0.0"))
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

	go cleanUpHourly(ctx, db)
	go syncer.Run(ctx)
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
