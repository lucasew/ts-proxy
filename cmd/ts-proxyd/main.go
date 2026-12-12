package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/lewtec/lewkit/x/cmd"
	"github.com/lucasew/ts-proxy/pkg/statestore"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	app, err := cmd.Parse[cmd.App[root]](verboseArgs(os.Args[1:])...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if err := app.Run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// verboseArgs prepends lewkit's verbosity flag when TS_PROXY_VERBOSE is set.
// lewkit's -v/--verbose has no env tag, so a container or service manager can
// only raise the log level by changing the argument list. The value is the
// count -v would take, and a command-line -v still adds to it.
func verboseArgs(args []string) []string {
	value := os.Getenv("TS_PROXY_VERBOSE")
	if value == "" {
		return args
	}
	return append([]string{"--verbose", value}, args...)
}

type root struct {
	Flags  cliFlags   `flatten:"" ctx:"cli"`
	Server *serverCmd `cmd:"server"`
	Config *configCmd `cmd:"config"`
}

func (root) Description() string {
	return "Expose each configured server on a tailnet."
}

type cliFlags struct {
	ConfigFile cmd.StringArg    `long:"config" help:"config file (default: ./ts-proxy.yaml, then the user config directory, then /etc/ts-proxy/)" default:""`
	State      statestore.State `long:"state" help:"state backend: folder, file:PATH, or postgres:// URL" env:"TS_PROXY_STATE" default:""`
	StopOnFail cmd.Flag         `long:"stop-on-fail" help:"stop all servers if any one fails" env:"TS_PROXY_STOP_ON_FAIL"`
	// default matches config.DefaultStatusListen. A struct tag cannot name the const.
	StatusListen cmd.AddrArg `long:"status-listen" help:"status page and /health listen address" env:"TS_PROXY_STATUS_LISTEN" default:"127.0.0.1:8090"`
}
