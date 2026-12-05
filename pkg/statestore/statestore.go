// Package statestore persists each tsnet node's state in a pluggable backend.
package statestore

import (
	"context"
	"fmt"

	"github.com/lucasew/ts-proxy/pkg/config"
	"tailscale.com/ipn"
)

// Backend opens the persisted state for one server slug and closes the shared
// resources it holds.
type Backend interface {
	// Store returns the state store for a server slug. State keys are
	// namespaced by the slug so one backend can serve every server.
	Store(server string) (ipn.StateStore, error)
	// Close releases the backend. It is safe to call more than once.
	Close() error
}

// Open creates the backend selected by kind. location is a directory for the
// file backend and a postgres URL for the postgres backend.
func Open(ctx context.Context, kind config.StateStoreKind, location string) (Backend, error) {
	switch kind {
	case config.StateStoreFile:
		return newFileBackend(location)
	case config.StateStorePostgres:
		return openPostgresBackend(ctx, location)
	default:
		return nil, fmt.Errorf("unknown state store %q", kind)
	}
}
