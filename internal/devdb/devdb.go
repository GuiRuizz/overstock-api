// Package devdb runs a local PostgreSQL without Docker, for development and tests.
package devdb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5"
)

// Port avoids 5432, which other programs on a development PC often use.
const Port = 54329

// Local only: the server listens on localhost and holds no real data.
const (
	superuserURL = "postgres://postgres:postgres@localhost:54329/postgres?sslmode=disable"
	OwnerURL     = "postgres://overstock_owner:dev@localhost:54329/overstock?sslmode=disable"
	APIURL       = "postgres://overstock_api:dev@localhost:54329/overstock?sslmode=disable"
)

// Start runs PostgreSQL with its files in dir, and creates the roles and an empty database if needed.
func Start(ctx context.Context, dir string) (stop func() error, err error) {
	pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V18).
		Port(Port).
		RuntimePath(filepath.Join(dir, "runtime")).
		DataPath(filepath.Join(dir, "data")).
		// The PC's own locale would make sorting differ between machines.
		Locale("C").
		Encoding("UTF8").
		Logger(os.Stderr))
	if err := pg.Start(); err != nil {
		return nil, fmt.Errorf("start PostgreSQL: %w", err)
	}
	if err := createDatabase(ctx); err != nil {
		return nil, errors.Join(err, pg.Stop())
	}
	return pg.Stop, nil
}

func createDatabase(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, superuserURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	var exists bool
	err = conn.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_database WHERE datname = 'overstock')").Scan(&exists)
	if err != nil || exists {
		return err
	}
	for _, sql := range []string{
		"CREATE ROLE overstock_owner LOGIN PASSWORD 'dev'",
		"CREATE ROLE overstock_api LOGIN PASSWORD 'dev'",
		"CREATE DATABASE overstock OWNER overstock_owner",
	} {
		if _, err := conn.Exec(ctx, sql); err != nil {
			return err
		}
	}
	return nil
}
