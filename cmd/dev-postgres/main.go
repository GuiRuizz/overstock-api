// Command dev-postgres runs a local PostgreSQL for development until it is interrupted.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"

	"github.com/GuiRuizz/overstock-api/internal/devdb"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	cache, err := os.UserCacheDir()
	if err != nil {
		log.Fatal(err)
	}
	dir := filepath.Join(cache, "overstock-dev-postgres")
	stop, err := devdb.Start(ctx, dir)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("PostgreSQL is running on localhost:%d, with its data in %s. Press Ctrl+C to stop.\n", devdb.Port, dir)
	<-ctx.Done()
	if err := stop(); err != nil {
		log.Fatal(err)
	}
}
