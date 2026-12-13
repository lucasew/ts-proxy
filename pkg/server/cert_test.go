package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeCertPairer struct {
	domain  string
	err     error
	calls   int
	certPEM []byte
	keyPEM  []byte
}

func (f *fakeCertPairer) CertPairWithValidity(_ context.Context, domain string, _ time.Duration) ([]byte, []byte, error) {
	f.domain = domain
	f.calls++
	return f.certPEM, f.keyPEM, f.err
}

// testCertPair builds a self-signed PEM pair for domain that expires after
// valid. A negative valid produces an already expired pair.
func testCertPair(t *testing.T, domain string, valid time.Duration) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    time.Now().Add(-2 * time.Hour),
		NotAfter:     time.Now().Add(valid),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// newFakePairer returns a pairer that hands out a valid self-signed pair.
func newFakePairer(t *testing.T, domain string) *fakeCertPairer {
	t.Helper()
	certPEM, keyPEM := testCertPair(t, domain, time.Hour)
	return &fakeCertPairer{certPEM: certPEM, keyPEM: keyPEM}
}

func TestWarmCertificateUsesNodeDomain(t *testing.T) {
	issuer := newFakePairer(t, "web.example.ts.net")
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

	srv.warmCertificate(t.Context(), newFakePairer(t, "web.example.ts.net"), "web.example.ts.net")
	state, at = srv.Certificate()
	require.Equal(t, CertReady, state)
	require.False(t, at.IsZero())

	failing := NewServer("api", Options{Hostname: "api"})
	failing.warmCertificate(t.Context(), &fakeCertPairer{err: errors.New("acme unavailable")}, "api.example.ts.net")
	state, _ = failing.Certificate()
	require.Equal(t, CertFailed, state)
}

func TestHandshakeReusesCachedPair(t *testing.T) {
	const domain = "web.example.ts.net"
	issuer := newFakePairer(t, domain)
	srv := NewServer("web", Options{Hostname: "web"})
	srv.warmCertificate(t.Context(), issuer, domain)
	require.Equal(t, 1, issuer.calls)

	cert, err := srv.handshakeCertificate(t.Context(), issuer, domain)
	require.NoError(t, err)
	require.NotNil(t, cert)
	require.NotNil(t, cert.Leaf)
	require.Equal(t, domain, cert.Leaf.DNSNames[0])
	require.Equal(t, 1, issuer.calls, "handshake must not fetch again")
}

func TestHandshakeFailsFastWithoutCertificate(t *testing.T) {
	issuer := &fakeCertPairer{err: errors.New("acme unavailable")}
	srv := NewServer("web", Options{Hostname: "web"})
	start := time.Now()
	_, err := srv.handshakeCertificate(t.Context(), issuer, "web.example.ts.net")
	require.ErrorContains(t, err, "acme unavailable")
	require.Less(t, time.Since(start), certHandshakeWait/2)
}

func TestExpiredPairDoesNotReachHandshake(t *testing.T) {
	certPEM, keyPEM := testCertPair(t, "web.example.ts.net", -time.Hour)
	expired := &fakeCertPairer{certPEM: certPEM, keyPEM: keyPEM}
	srv := NewServer("web", Options{Hostname: "web"})

	// tailscaled returns an expired pair: keep it out of the handshake path.
	_, err := srv.fetchCertificateOnce(t.Context(), expired, "web.example.ts.net")
	require.Error(t, err)
	require.Nil(t, srv.cachedCertificate())

	// A later fetch with a valid pair wins.
	srv.warmCertificate(t.Context(), newFakePairer(t, "web.example.ts.net"), "web.example.ts.net")
	require.NotNil(t, srv.cachedCertificate())
	require.Equal(t, CertReady, mustCertState(t, srv))
}

func TestFailedRefreshKeepsServingPair(t *testing.T) {
	const domain = "web.example.ts.net"
	srv := NewServer("web", Options{Hostname: "web"})
	srv.warmCertificate(t.Context(), newFakePairer(t, domain), domain)

	_, err := srv.fetchCertificateOnce(t.Context(), &fakeCertPairer{err: errors.New("acme unavailable")}, domain)
	require.Error(t, err)
	require.Equal(t, CertReady, mustCertState(t, srv), "a failed refresh keeps the previous result")
	require.NotNil(t, srv.cachedCertificate())
}

func rateLimitError(at time.Time) error {
	return fmt.Errorf("429 urn:ietf:params:acme:error:rateLimited: too many certificates (5) already issued for this exact set of identifiers in the last 168h0m0s, retry after %s: see https://letsencrypt.org/docs/rate-limits/",
		at.UTC().Format("2006-01-02 15:04:05 MST"))
}

func TestRateLimitFailureReportsErrorAndRetry(t *testing.T) {
	const domain = "web.example.ts.net"
	retryAt := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	srv := NewServer("web", Options{Hostname: "web"})
	srv.warmCertificate(t.Context(), &fakeCertPairer{err: rateLimitError(retryAt)}, domain)

	require.Equal(t, CertFailed, mustCertState(t, srv))
	msg, at := srv.CertificateFailure()
	require.Contains(t, msg, "too many certificates")
	require.True(t, retryAt.Equal(at), "retry at %s, want %s", at, retryAt)
}

func TestRateLimitGateSkipsIssuance(t *testing.T) {
	const domain = "web.example.ts.net"
	issuer := &fakeCertPairer{err: rateLimitError(time.Now().Add(time.Hour))}
	srv := NewServer("web", Options{Hostname: "web"})
	srv.warmCertificate(t.Context(), issuer, domain)
	require.Equal(t, 1, issuer.calls)

	_, err := srv.handshakeCertificate(t.Context(), issuer, domain)
	require.ErrorIs(t, err, ErrCertificateRateLimited)
	require.Equal(t, 1, issuer.calls, "a handshake must not retry while the window is open")

	_, err = srv.fetchCertificateOnce(t.Context(), issuer, domain)
	require.ErrorIs(t, err, ErrCertificateRateLimited)
	require.Equal(t, 1, issuer.calls, "a refresh must not retry while the window is open")
}

func TestExpiredRetryWindowAllowsFetch(t *testing.T) {
	const domain = "web.example.ts.net"
	issuer := &fakeCertPairer{err: rateLimitError(time.Now().Add(-time.Minute))}
	srv := NewServer("web", Options{Hostname: "web"})
	srv.warmCertificate(t.Context(), issuer, domain)
	require.Equal(t, 1, issuer.calls)
	require.Equal(t, CertFailed, mustCertState(t, srv))

	valid := newFakePairer(t, domain)
	cert, err := srv.fetchCertificateOnce(t.Context(), valid, domain)
	require.NoError(t, err)
	require.NotNil(t, cert)
	require.Equal(t, 1, valid.calls)
	require.Equal(t, CertReady, mustCertState(t, srv))

	msg, at := srv.CertificateFailure()
	require.Empty(t, msg)
	require.True(t, at.IsZero())
}

func TestRetryAtFromHeader(t *testing.T) {
	prev := rateLimitRetryAfter
	t.Cleanup(func() { rateLimitRetryAfter = prev })
	rateLimitRetryAfter = func(error) (time.Duration, bool) { return 90 * time.Minute, true }

	got := retryAtFromError(errors.New("429 Too Many Requests"))
	require.WithinDuration(t, time.Now().Add(90*time.Minute), got, time.Minute)
}

func TestRetryAtFallsBackToMessage(t *testing.T) {
	prev := rateLimitRetryAfter
	t.Cleanup(func() { rateLimitRetryAfter = prev })
	rateLimitRetryAfter = func(error) (time.Duration, bool) { return 0, true }

	at := time.Now().Add(3 * time.Hour).UTC().Truncate(time.Second)
	got := retryAtFromError(rateLimitError(at))
	require.True(t, at.Equal(got), "retry at %s, want %s", got, at)
}

func TestTLSListenerServesCachedPair(t *testing.T) {
	const domain = "web.example.ts.net"
	issuer := newFakePairer(t, domain)
	srv := NewServer("web", Options{Hostname: "web"})
	srv.warmCertificate(t.Context(), issuer, domain)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { reportClose(ln.Close(), "test listener") })
	tlsLn := tls.NewListener(ln, &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return srv.handshakeCertificate(t.Context(), issuer, domain)
	}})
	go func() {
		conn, err := tlsLn.Accept()
		if err != nil {
			return
		}
		if tc, ok := conn.(*tls.Conn); ok {
			_ = tc.Handshake()
		}
		_ = conn.Close()
	}()

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(issuer.certPEM))
	conn, err := tls.Dial("tcp", tlsLn.Addr().String(), &tls.Config{ServerName: domain, RootCAs: roots})
	require.NoError(t, err)
	defer func() { reportClose(conn.Close(), "test client") }()
	require.Equal(t, domain, conn.ConnectionState().PeerCertificates[0].DNSNames[0])
	require.Equal(t, 1, issuer.calls, "the listener serves the warmed pair")
}

func mustCertState(t *testing.T, srv *Server) CertState {
	t.Helper()
	state, _ := srv.Certificate()
	return state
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
