package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/vhco-pro/crossplane-cd-action/internal/cd"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: crossplane-cd package|publish|cleanup")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := cd.Run(ctx, os.Args[1], cd.ConfigFromEnv(os.Getenv), cd.ExecRunner{})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "crossplane-cd:", err)
		os.Exit(1)
	}
}
