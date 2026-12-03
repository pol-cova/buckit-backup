package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/pol-cova/buckit-backup/internal/buckit"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := buckit.Command(version).ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "buckit:", err)
		os.Exit(1)
	}
}
