// Package statestore persists each tsnet node's state in a pluggable backend.
package statestore

import (
	"context"
	"encoding"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/lewtec/lewkit/x/cmd"
	"tailscale.com/ipn"
)

// Sentinel errors for the state backend.
var (
	// ErrInvalidState is returned when state is not a folder, file:PATH, or
	// postgres URL.
	ErrInvalidState = errors.New("state must be a folder, file:PATH, or postgres URL")
	// ErrStateRequired is returned when a config with servers has no state.
	ErrStateRequired = errors.New("state is required")
	// ErrStateNotOpen is returned when a store is requested before Open.
	ErrStateNotOpen = errors.New("state is not open")
)

// Kind identifies the backend that persists tsnet node state.
type Kind string

const (
	KindFile     Kind = "file"
	KindPostgres Kind = "postgres"
)

// Store returns the state store for one server key.
type Store func(key string) (ipn.StateStore, error)

// State is the instance-wide state backend. Its zero value is unset.
//
// It is a lewkit command argument (Parse/MarkSet/Value) and an
// encoding.Text(Un)Marshaler, so YAML and flags both fill the same typed value.
// Parse accepts a folder, file:PATH, or postgres:// URL. There is no default:
// a config with servers must set it.
type State struct {
	raw      string
	kind     Kind
	location string
	backend  backend
	set      bool
}

// Parse records the state value and validates its shape. An empty string is
// accepted as unset; Open and Validate reject it later.
func (s *State) Parse(raw string) error {
	raw = strings.TrimSpace(raw)
	kind, location, err := parseState(raw)
	if err != nil {
		return err
	}
	s.raw = raw
	s.kind = kind
	s.location = location
	return nil
}

// UnmarshalText makes YAML feed the typed value directly.
func (s *State) UnmarshalText(text []byte) error {
	return s.Parse(string(text))
}

// MarshalText prints the canonical state value.
func (s State) MarshalText() ([]byte, error) {
	return []byte(s.String()), nil
}

// String returns the canonical value: file:PATH for the file backend, the
// URL for postgres, and empty when unset.
func (s State) String() string {
	switch s.kind {
	case KindFile:
		return "file:" + s.location
	case KindPostgres:
		return s.location
	default:
		return ""
	}
}

// Raw is the value passed to Parse.
func (s *State) Raw() string { return s.raw }

// Kind returns the selected backend kind. It is empty when state is unset.
func (s State) Kind() Kind { return s.kind }

// IsSet reports whether a state value was supplied.
func (s *State) IsSet() bool { return s.raw != "" }

// MarkSet records that the flag or environment supplied this value.
func (s *State) MarkSet() { s.set = true }

// ArgSet reports that the flag or environment supplied this value.
func (s *State) ArgSet() bool { return s.set }

// Validate checks that state is set and well-formed.
func (s *State) Validate() error {
	if s.raw == "" {
		return ErrStateRequired
	}
	_, _, err := parseState(s.raw)
	return err
}

// Open prepares the selected backend.
func (s *State) Open(ctx context.Context) error {
	if s.backend != nil {
		return fmt.Errorf("state is already open")
	}
	if s.raw == "" {
		return ErrStateRequired
	}
	b, err := open(ctx, s.kind, s.location)
	if err != nil {
		return err
	}
	s.backend = b
	return nil
}

// Store returns the state store for one server key.
func (s *State) Store(key string) (ipn.StateStore, error) {
	if s.backend == nil {
		return nil, ErrStateNotOpen
	}
	return s.backend.Store(key)
}

// Value returns the keyed store factory. It is nil before Open.
func (s *State) Value() Store {
	if s.backend == nil {
		return nil
	}
	return s.Store
}

// Dir returns the local tsnet directory for one server key. The file backend
// keeps it under the state root. The postgres backend keeps local runtime
// files in the user config directory because the state itself lives remotely.
func (s *State) Dir(key string) string {
	switch s.kind {
	case KindFile:
		return filepath.Join(s.location, key)
	case KindPostgres:
		base, err := os.UserConfigDir()
		if err != nil || base == "" {
			base = os.TempDir()
		}
		return filepath.Join(base, "ts-proxy", key)
	default:
		return ""
	}
}

// Close releases the backend. It is safe to call more than once.
func (s *State) Close() error {
	if s.backend == nil {
		return nil
	}
	return s.backend.Close()
}

// parseState resolves a state value into a backend kind and location.
//
// A bare path and a file:PATH URL select the file backend. postgres:// and
// postgresql:// select the postgres backend. An empty value is unset.
func parseState(raw string) (Kind, string, error) {
	if raw == "" {
		return "", "", nil
	}

	switch {
	case strings.HasPrefix(raw, "postgres://"), strings.HasPrefix(raw, "postgresql://"):
		return KindPostgres, raw, nil
	case strings.HasPrefix(raw, "file:"):
		u, err := url.Parse(raw)
		if err != nil {
			return "", "", fmt.Errorf("%w: %q", ErrInvalidState, raw)
		}
		path := u.Path
		if u.Opaque != "" {
			path = u.Opaque
		} else if u.Host != "" {
			path = u.Host + u.Path
		}
		if path == "" {
			return "", "", fmt.Errorf("%w: empty file path", ErrInvalidState)
		}
		return KindFile, path, nil
	case strings.Contains(raw, "://"):
		return "", "", fmt.Errorf("%w: %q", ErrInvalidState, raw)
	default:
		return KindFile, raw, nil
	}
}

// backend opens the persisted state for one server slug and closes the shared
// resources it holds.
type backend interface {
	Store(server string) (ipn.StateStore, error)
	Close() error
}

// open creates the backend selected by kind. location is a directory for the
// file backend and a postgres URL for the postgres backend.
func open(ctx context.Context, kind Kind, location string) (backend, error) {
	switch kind {
	case KindFile:
		return newFileBackend(location)
	case KindPostgres:
		return openPostgresBackend(ctx, location)
	default:
		return nil, fmt.Errorf("unknown state backend %q", kind)
	}
}

var (
	_ cmd.Arg[Store]           = (*State)(nil)
	_ encoding.TextUnmarshaler = (*State)(nil)
	_ encoding.TextMarshaler   = State{}
)
