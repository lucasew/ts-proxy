// Package statestore persists each tsnet node's state in a pluggable backend.
package statestore

import (
	"context"
	"fmt"

	"github.com/lewtec/lewkit/x/cmd"
	"github.com/lucasew/ts-proxy/pkg/config"
	"tailscale.com/ipn"
)

// Store returns the state store for one server key.
type Store func(key string) (ipn.StateStore, error)

// Arg is the --state-store argument. Parse accepts the URL, Open prepares the
// backend, and Value returns a store keyed by the server slug.
type Arg struct {
	raw     string
	backend backend
	set     bool
}

// Parse stores the raw state_store URL. The URL is validated again by Open,
// where state_dir is available to resolve the file default.
func (a *Arg) Parse(raw string) error {
	if _, _, err := config.ParseStateStore(raw, ""); err != nil {
		return err
	}
	a.raw = raw
	return nil
}

// Raw is the URL passed to Parse.
func (a *Arg) Raw() string { return a.raw }

// MarkSet records that the flag or env supplied this value.
func (a *Arg) MarkSet() { a.set = true }

// ArgSet reports that the flag or env supplied this value.
func (a *Arg) ArgSet() bool { return a.set }

// Open resolves the URL and opens the selected backend. stateDir is the
// default file location and stays the local tsnet runtime directory.
func (a *Arg) Open(ctx context.Context, stateDir string) error {
	if a.backend != nil {
		return fmt.Errorf("state store is already open")
	}
	kind, location, err := config.ParseStateStore(a.raw, stateDir)
	if err != nil {
		return err
	}
	backend, err := open(ctx, kind, location)
	if err != nil {
		return err
	}
	a.backend = backend
	return nil
}

// Value returns the keyed store factory. It is nil before Open.
func (a *Arg) Value() Store {
	if a.backend == nil {
		return nil
	}
	return a.backend.Store
}

// Close releases the backend. It is safe to call more than once.
func (a *Arg) Close() error {
	if a.backend == nil {
		return nil
	}
	return a.backend.Close()
}

// backend opens the persisted state for one server slug and closes the shared
// resources it holds.
type backend interface {
	Store(server string) (ipn.StateStore, error)
	Close() error
}

// open creates the backend selected by kind. location is a directory for the
// file backend and a postgres URL for the postgres backend.
func open(ctx context.Context, kind config.StateStoreKind, location string) (backend, error) {
	switch kind {
	case config.StateStoreFile:
		return newFileBackend(location)
	case config.StateStorePostgres:
		return openPostgresBackend(ctx, location)
	default:
		return nil, fmt.Errorf("unknown state store %q", kind)
	}
}

var _ cmd.Arg[Store] = (*Arg)(nil)
