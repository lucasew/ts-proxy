package server

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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

func TestWarmCertificateReportsState(t *testing.T) {
	srv := NewServer("web", Options{Hostname: "web"})
	state, at := srv.Certificate()
	require.Equal(t, CertState(""), state, "no fetch yet")
	require.True(t, at.IsZero())

	srv.warmCertificate(t.Context(), new(fakeCertPairer), "web.example.ts.net")
	state, at = srv.Certificate()
	require.Equal(t, CertReady, state)
	require.False(t, at.IsZero())

	failing := NewServer("api", Options{Hostname: "api"})
	failing.warmCertificate(t.Context(), &fakeCertPairer{err: errors.New("acme unavailable")}, "api.example.ts.net")
	state, _ = failing.Certificate()
	require.Equal(t, CertFailed, state)
}

func TestMaintainCertificateStopsOnContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	srv := NewServer("web", Options{Hostname: "web"})
	require.NoError(t, srv.maintainCertificate(ctx, new(fakeCertPairer), "web.example.ts.net"))
}

func TestEnableStateStoreCerts(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	require.NoError(t, EnableStateStoreCerts())
	require.NotEmpty(t, os.Getenv("KUBERNETES_SERVICE_HOST"))
	require.NotEmpty(t, os.Getenv("KUBERNETES_SERVICE_PORT"))
}

func TestEnableStateStoreCertsKeepsExistingValues(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	require.NoError(t, EnableStateStoreCerts())
	require.Equal(t, "10.0.0.1", os.Getenv("KUBERNETES_SERVICE_HOST"))
}
