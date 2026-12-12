package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tailscale.com/ipn"
)

const (
	// certDirName is where tsnet keeps cached certificates under Server.Dir.
	certDirName = "certs"
	// acmeAccountKeyName is tsnet's ACME account key file. Restoring it lets a
	// restarted node reuse its account instead of registering a new one.
	acmeAccountKeyName = "acme-account.key.pem"
	// certStatePrefix namespaces mirrored certificate files inside the tsnet
	// state store so they cannot collide with tsnet's own keys.
	certStatePrefix = "tsproxy:certs:"
)

// certPairer is the part of *local.Client used to warm a TLS certificate.
type certPairer interface {
	CertPairWithValidity(ctx context.Context, domain string, minValidity time.Duration) (certPEM, keyPEM []byte, err error)
}

// certCache mirrors tsnet's local certificate directory into the persisted
// state store. tsnet only stores certificates in the state store when it
// detects a Kubernetes environment; everywhere else it writes files under
// Dir/certs, which is ephemeral when Dir lives in a container filesystem.
type certCache struct {
	store ipn.StateStore
	dir   string
}

func newCertCache(store ipn.StateStore, stateDir string) *certCache {
	return &certCache{
		store: store,
		dir:   filepath.Join(stateDir, certDirName),
	}
}

// certFileNames lists the files tsnet keeps for one certificate domain.
// tsnet replaces a leading "*." with "wildcard_."; see
// feature/acme/certstore.go in tailscale.com.
func certFileNames(domain string) []string {
	name := strings.Replace(domain, "*.", "wildcard_.", 1)
	return []string{
		acmeAccountKeyName,
		name + ".crt",
		name + ".key",
	}
}

// restore writes persisted certificate files back into the local cert
// directory so tsnet sees them as cached and does not issue a new certificate.
// Existing local files win: they are never older than the persisted copy.
func (c *certCache) restore(domain string) error {
	if domain == "" {
		return nil
	}
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		return fmt.Errorf("create cert dir %s: %w", c.dir, err)
	}
	for _, name := range certFileNames(domain) {
		path := filepath.Join(c.dir, name)
		if _, err := os.Stat(path); err == nil {
			continue
		}
		value, err := c.store.ReadState(certStateKey(name))
		if errors.Is(err, ipn.ErrStateNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read cached %s: %w", name, err)
		}
		if err := os.WriteFile(path, value, 0600); err != nil {
			return fmt.Errorf("restore %s: %w", name, err)
		}
	}
	return nil
}

// save copies every cached certificate file into the state store. It is safe
// to call while tsnet writes: tsnet writes each file through an atomic rename.
func (c *certCache) save() error {
	entries, err := os.ReadDir(c.dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read cert dir %s: %w", c.dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !cachedCertFileName(entry.Name()) {
			continue
		}
		value, err := os.ReadFile(filepath.Join(c.dir, entry.Name()))
		if err != nil {
			return fmt.Errorf("read cert file %s: %w", entry.Name(), err)
		}
		if err := ipn.WriteState(c.store, certStateKey(entry.Name()), value); err != nil {
			return fmt.Errorf("save cert file %s: %w", entry.Name(), err)
		}
	}
	return nil
}

func certStateKey(name string) ipn.StateKey {
	return ipn.StateKey(certStatePrefix + name)
}

// cachedCertFileName reports whether tsnet may write this file in certs/.
// Other names are temporary files and are not mirrored.
func cachedCertFileName(name string) bool {
	return name == acmeAccountKeyName ||
		strings.HasSuffix(name, ".crt") ||
		strings.HasSuffix(name, ".key")
}
