package statestore

import (
	"fmt"
	"log/slog"
	"path/filepath"

	"tailscale.com/ipn"
	"tailscale.com/ipn/store"
	"tailscale.com/types/logger"
)

// fileBackend keeps one tailscaled.state file per server under root.
type fileBackend struct {
	root string
}

func newFileBackend(root string) (*fileBackend, error) {
	if root == "" {
		return nil, fmt.Errorf("file state store path is empty")
	}
	return &fileBackend{root: root}, nil
}

func (b *fileBackend) Store(server string) (ipn.StateStore, error) {
	path := filepath.Join(b.root, server, "tailscaled.state")
	st, err := store.NewFileStore(storeLogf, path)
	if err != nil {
		return nil, fmt.Errorf("open file state %s: %w", path, err)
	}
	return st, nil
}

func (b *fileBackend) Close() error { return nil }

// storeLogf adapts the tailscale state store logger to slog.
func storeLogf(format string, args ...any) {
	slog.Debug(fmt.Sprintf(format, args...))
}

var _ logger.Logf = storeLogf
