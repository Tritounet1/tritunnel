package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"tritunnel/internal/client"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := client.RunCLI(ctx, os.Args); err != nil {
		log.Fatal(err)
	}
}
