package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/lewtec/lewkit/x/cmd"
	"github.com/lucasew/ts-proxy/pkg/server"
)

type serverCmd struct {
	DryRun cmd.Flag `long:"dry-run" help:"authenticate servers and display structure, then exit"`
}

func (serverCmd) Description() string {
	return "Start the proxy and supervise every configured server."
}

func (c *serverCmd) Run(ctx context.Context) error {
	flags, err := flagsFrom(ctx)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(flags)
	if err != nil {
		return err
	}
	if len(cfg.Servers) == 0 {
		return ErrNoServers
	}

	fmt.Fprint(os.Stderr, "Configured servers:\n")
	fmt.Fprint(os.Stderr, cfg.DisplayString())
	fmt.Fprintln(os.Stderr)

	storeArg := flags.StateStore
	if !storeArg.ArgSet() {
		if err := storeArg.Parse(cfg.StateStore); err != nil {
			return err
		}
	}
	if err := storeArg.Open(ctx, cfg.StateDir); err != nil {
		return fmt.Errorf("open state store: %w", err)
	}
	defer func() {
		if err := storeArg.Close(); err != nil {
			slog.Error("closing state store", "err", err)
		}
	}()

	sup := server.NewSupervisor(cfg, storeArg.Value())
	if c.DryRun.Value() {
		slog.Info("dry-run mode: authenticating servers...")
		defer sup.CloseAll()
		if err := sup.StartAll(ctx); err != nil {
			return fmt.Errorf("dry-run auth: %w", err)
		}
		fmt.Fprintln(os.Stderr)
		fmt.Fprint(os.Stderr, "Authenticated servers:\n")
		fmt.Fprint(os.Stderr, sup.DisplayAuthenticated())
		return nil
	}
	return sup.Run(ctx)
}
