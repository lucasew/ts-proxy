package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"tailscale.com/ipn"
)

// memStateStore is an in-memory ipn.StateStore for cert cache tests.
type memStateStore struct {
	mu sync.Mutex
	m  map[ipn.StateKey][]byte
}

func newMemStateStore() *memStateStore {
	return &memStateStore{m: map[ipn.StateKey][]byte{}}
}

func (s *memStateStore) ReadState(id ipn.StateKey) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.m[id]
	if !ok {
		return nil, ipn.ErrStateNotExist
	}
	return value, nil
}

func (s *memStateStore) WriteState(id ipn.StateKey, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if value == nil {
		delete(s.m, id)
		return nil
	}
	s.m[id] = value
	return nil
}

func writeCertFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0700))
	for name, value := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(value), 0600))
	}
}

func readCertFiles(t *testing.T, dir string, names []string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range names {
		value, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		out[name] = string(value)
	}
	return out
}

func TestCertCacheRoundTrip(t *testing.T) {
	domain := "node.example.ts.net"
	store := newMemStateStore()
	stateDir := t.TempDir()
	cache := newCertCache(store, stateDir)

	names := certFileNames(domain)
	files := map[string]string{
		names[0]: "account-key",
		names[1]: "certificate",
		names[2]: "private-key",
	}
	writeCertFiles(t, cache.dir, files)
	// Temporary files from atomic writes are not part of the cache.
	require.NoError(t, os.WriteFile(filepath.Join(cache.dir, names[2]+".tmp1"), []byte("partial"), 0600))

	require.NoError(t, cache.save())
	require.NotContains(t, store.m, certStateKey(names[2]+".tmp1"))

	// A fresh container starts with an empty runtime directory.
	fresh := newCertCache(store, t.TempDir())
	require.NoError(t, fresh.restore(domain))
	require.Equal(t, files, readCertFiles(t, fresh.dir, names))
}

func TestCertCacheRestoreKeepsNewerLocalFiles(t *testing.T) {
	domain := "node.example.ts.net"
	store := newMemStateStore()
	cache := newCertCache(store, t.TempDir())
	names := certFileNames(domain)

	writeCertFiles(t, cache.dir, map[string]string{
		names[0]: "persisted-account",
		names[1]: "persisted-cert",
		names[2]: "persisted-key",
	})
	require.NoError(t, cache.save())

	writeCertFiles(t, cache.dir, map[string]string{
		names[1]: "local-cert",
		names[2]: "local-key",
	})
	require.NoError(t, cache.restore(domain))

	require.Equal(t, "persisted-account", string(mustRead(t, cache.dir, names[0])))
	require.Equal(t, "local-cert", string(mustRead(t, cache.dir, names[1])))
	require.Equal(t, "local-key", string(mustRead(t, cache.dir, names[2])))
}

func TestCertCacheEmptyState(t *testing.T) {
	cache := newCertCache(newMemStateStore(), t.TempDir())

	// No cert directory yet: save is a no-op.
	require.NoError(t, cache.save())

	// No persisted files: restore creates the directory and leaves it empty.
	require.NoError(t, cache.restore("node.example.ts.net"))
	entries, err := os.ReadDir(cache.dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestCertFileNamesWildcard(t *testing.T) {
	require.Equal(t, []string{
		"acme-account.key.pem",
		"wildcard_.example.ts.net.crt",
		"wildcard_.example.ts.net.key",
	}, certFileNames("*.example.ts.net"))
}

type fakeCertPairer struct {
	domain string
	err    error
}

func (f *fakeCertPairer) CertPairWithValidity(_ context.Context, domain string, _ time.Duration) ([]byte, []byte, error) {
	f.domain = domain
	return []byte("cert"), []byte("key"), f.err
}

func TestWarmCertificateUsesNodeDomain(t *testing.T) {
	issuer := new(fakeCertPairer)
	srv := NewServer("web", Options{Hostname: "web"})
	srv.warmCertificate(t.Context(), issuer, "web.example.ts.net")
	require.Equal(t, "web.example.ts.net", issuer.domain)
}

func TestWarmCertificateFailureDoesNotPanic(t *testing.T) {
	issuer := &fakeCertPairer{err: errors.New("acme unavailable")}
	srv := NewServer("web", Options{Hostname: "web"})
	srv.warmCertificate(t.Context(), issuer, "web.example.ts.net")
	require.Equal(t, "web.example.ts.net", issuer.domain)
}

func mustRead(t *testing.T, dir, name string) []byte {
	t.Helper()
	value, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return value
}
