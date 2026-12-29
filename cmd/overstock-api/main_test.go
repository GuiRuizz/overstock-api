package main

import (
	"context"
	"testing"
	"time"
)

func TestServeStopsCleanly(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://nobody@127.0.0.1:1/none")
	t.Setenv("HTTP_ADDR", "127.0.0.1:0")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := serve(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestServeNeedsADatabaseURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	if err := serve(t.Context()); err == nil {
		t.Fatal("serve started without DATABASE_URL")
	}
}
