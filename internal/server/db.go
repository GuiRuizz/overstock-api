package server

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Transactions lock rows in this order, so they cannot block each other forever:
// warehouse, count, order, column, locations by ID, placements by ID.
// Layout and stock changes share the warehouse lock. A change of the stock settings takes it alone.

// OpenDB returns a connection pool that reads times in UTC, as the contract promises them.
func OpenDB(ctx context.Context, url string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	config.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		conn.TypeMap().RegisterType(&pgtype.Type{
			Name: "timestamptz", OID: pgtype.TimestamptzOID, Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC},
		})
		return nil
	}
	return pgxpool.NewWithConfig(ctx, config)
}

// querier is a connection pool or a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// inTx runs f in a transaction, and once more if PostgreSQL ended it to break a deadlock. So f must
// change nothing outside the database, except variables that it sets again each time.
func inTx(ctx context.Context, db *pgxpool.Pool, f func(pgx.Tx) error) error {
	err := pgx.BeginFunc(ctx, db, f)
	if e := (*pgconn.PgError)(nil); errors.As(err, &e) && e.Code == "40P01" {
		err = pgx.BeginFunc(ctx, db, f)
	}
	return err
}

func violates(err error, constraint string) bool {
	e := (*pgconn.PgError)(nil)
	return errors.As(err, &e) && e.ConstraintName == constraint
}
