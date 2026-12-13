package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"golang.org/x/sync/singleflight"
	"tailscale.com/client/local"

	"github.com/lucasew/ts-proxy/pkg/tsproxy"
)

// certPairer is the part of *local.Client used to fetch the node certificate.
type certPairer interface {
	CertPairWithValidity(ctx context.Context, domain string, minValidity time.Duration) (certPEM, keyPEM []byte, err error)
}

// Certificate fetch errors, tabled so callers can match them with errors.Is.
var (
	// ErrCertificateRateLimited reports that the CA asked for a wait before
	// the next certificate issuance attempt.
	ErrCertificateRateLimited = errors.New("certificate issuance rate-limited")
	// ErrCertificateEmpty reports that the fetch returned no pair.
	ErrCertificateEmpty = errors.New("certificate fetch returned no pair")
	// ErrCertificateExpiring reports that a fetched pair expires too soon.
	ErrCertificateExpiring = errors.New("certificate expires too soon")
)

// CertState is the node certificate lifecycle reported on the status page.
type CertState string

const (
	// CertPending means a fetch is in flight and no pair is cached yet.
	CertPending CertState = "pending"
	// CertReady means the cache holds a usable pair.
	CertReady CertState = "ready"
	// CertFailed means the last fetch failed and no usable pair is left. A
	// later handshake retries, so this is a hint, not a hard failure.
	CertFailed CertState = "failed"
)

// certPair is one usable node certificate and when it expires.
type certPair struct {
	cert     *tls.Certificate
	notAfter time.Time
}

// certStatus is the last certificate fetch result. It is stored behind a
// pointer so a handshake and the status page read it without locking. The pair
// it carries answers handshakes directly, so a TLS connection never calls back
// into tailscaled for a certificate.
type certStatus struct {
	state   CertState
	at      time.Time
	pair    *certPair
	errMsg  string
	retryAt time.Time
}

const (
	// certWarmTimeout bounds one certificate fetch. Issuance can wait for DNS
	// propagation, which is slower than the HTTP read header timeout.
	certWarmTimeout = 5 * time.Minute
	// certHandshakeWait bounds how long a handshake waits for the fetch in
	// flight. It stays under the HTTP read header timeout, so a cold start
	// fails fast instead of hanging the connection for a minute.
	certHandshakeWait = 10 * time.Second
	// certExpiryMargin keeps a pair that is about to expire out of handshakes.
	certExpiryMargin = time.Minute
	// certRefreshInterval matches tsnet's Serve refresh loop. ts-proxy owns the
	// listener, so that loop never starts and this one pokes the certificate so
	// an idle node still renews before expiry.
	certRefreshInterval = time.Hour
)

// Certificate returns the node certificate lifecycle and when it last changed.
// The state is empty for a server that never fetched a certificate.
func (s *Server) Certificate() (CertState, time.Time) {
	if cur := s.cert.Load(); cur != nil {
		return cur.state, cur.at
	}
	return "", time.Time{}
}

// CertificateFailure returns the last certificate fetch error and the CA's
// retry time, if the last failure asked us to wait before issuing again.
func (s *Server) CertificateFailure() (string, time.Time) {
	if cur := s.cert.Load(); cur != nil {
		return cur.errMsg, cur.retryAt
	}
	return "", time.Time{}
}

// cachedCertificate returns the pair a handshake may serve, or nil when there
// is none or it is about to expire.
func (s *Server) cachedCertificate() *tls.Certificate {
	cur := s.cert.Load()
	if cur == nil || cur.pair == nil {
		return nil
	}
	if time.Now().Add(certExpiryMargin).After(cur.pair.notAfter) {
		return nil
	}
	return cur.pair.cert
}

// setCertificate records a fetch result. A nil pair keeps the previous one,
// because a failed refresh does not invalidate a certificate that still works.
func (s *Server) setCertificate(state CertState, pair *certPair) {
	next := certStatus{state: state, at: time.Now(), pair: pair}
	if pair == nil {
		if cur := s.cert.Load(); cur != nil {
			next.pair = cur.pair
		}
	}
	s.cert.Store(&next)
	s.publishStatus()
}

// handshakeCertificate is the tls.Config.GetCertificate callback. tsnet's own
// callback asks tailscaled on every handshake and caps that call at a minute,
// so a slow ACME order leaves clients hanging. Here the background fetch owns
// issuance: a handshake either reuses its pair or fails fast.
func (s *Server) handshakeCertificate(ctx context.Context, issuer certPairer, domain string) (*tls.Certificate, error) {
	if cert := s.cachedCertificate(); cert != nil {
		return cert, nil
	}
	wait, cancel := context.WithTimeout(ctx, certHandshakeWait)
	defer cancel()
	select {
	case res := <-s.startCertFetch(ctx, issuer, domain):
		if res.Err != nil {
			return nil, fmt.Errorf("certificate for %s: %w", domain, res.Err)
		}
		cert, ok := res.Val.(*tls.Certificate)
		if !ok || cert == nil {
			return nil, fmt.Errorf("certificate for %s: %w", domain, ErrCertificateEmpty)
		}
		return cert, nil
	case <-wait.Done():
		return nil, fmt.Errorf("certificate for %s not ready: %w", domain, wait.Err())
	}
}

// fetchCertificateOnce joins the fetch in flight, or starts one, and waits for
// the result.
func (s *Server) fetchCertificateOnce(ctx context.Context, issuer certPairer, domain string) (*tls.Certificate, error) {
	res := <-s.startCertFetch(ctx, issuer, domain)
	if res.Err != nil {
		return nil, res.Err
	}
	cert, ok := res.Val.(*tls.Certificate)
	if !ok || cert == nil {
		return nil, fmt.Errorf("certificate for %s: %w", domain, ErrCertificateEmpty)
	}
	return cert, nil
}

// startCertFetch coalesces concurrent fetches for one domain, so the warm-up,
// the hourly refresh, and any handshake share a single issuance. While the CA's
// retry window is open, no fetch starts: issuance would only be rejected again
// and consumes a fresh attempt every handshake.
func (s *Server) startCertFetch(ctx context.Context, issuer certPairer, domain string) <-chan singleflight.Result {
	return s.certFlight.DoChan(domain, func() (any, error) {
		if err := s.certRetryGate(); err != nil {
			return nil, err
		}
		cert, err := s.fetchCertificate(ctx, issuer, domain)
		if err != nil {
			return nil, err
		}
		return cert, nil
	})
}

// certRetryGate reports an error while the CA's retry window from the last
// rate limit is still open.
func (s *Server) certRetryGate() error {
	cur := s.cert.Load()
	if cur == nil || cur.retryAt.IsZero() {
		return nil
	}
	wait := time.Until(cur.retryAt)
	if wait <= 0 {
		return nil
	}
	return fmt.Errorf("%w until %s (in %s)", ErrCertificateRateLimited,
		cur.retryAt.UTC().Format(time.RFC3339), wait.Round(time.Second))
}

// fetchCertificate asks tailscaled for the node certificate with the ACME-style
// minimum validity of zero, records the result, and returns the usable pair.
// If the cached certificate is still valid, tailscaled returns it and starts an
// asynchronous renewal when one is due; if it has expired, tailscaled renews
// synchronously under the timeout.
func (s *Server) fetchCertificate(ctx context.Context, issuer certPairer, domain string) (*tls.Certificate, error) {
	if s.cachedCertificate() == nil {
		s.setCertificate(CertPending, nil)
	}
	ctx, cancel := context.WithTimeout(ctx, certWarmTimeout)
	defer cancel()
	certPEM, keyPEM, err := issuer.CertPairWithValidity(ctx, domain, 0)
	if err != nil {
		s.reportCertificateFailure(err)
		return nil, err
	}
	pair, err := newCertPair(certPEM, keyPEM)
	if err != nil {
		s.reportCertificateFailure(err)
		return nil, err
	}
	if time.Now().Add(certExpiryMargin).After(pair.notAfter) {
		err := fmt.Errorf("certificate for %s: %w at %s", domain, ErrCertificateExpiring, pair.notAfter.Format(time.RFC3339))
		s.reportCertificateFailure(err)
		return nil, err
	}
	s.setCertificate(CertReady, pair)
	return pair.cert, nil
}

// reportCertificateFailure surfaces a failed fetch only when no usable pair is
// left, so the status page keeps saying ready while a cached pair still serves.
// The error text is kept for the status page, and a rate-limit retry time is
// remembered so later fetches wait instead of asking the CA again.
func (s *Server) reportCertificateFailure(err error) {
	if s.cachedCertificate() != nil {
		return
	}
	next := certStatus{
		state:   CertFailed,
		at:      time.Now(),
		errMsg:  err.Error(),
		retryAt: retryAtFromError(err),
	}
	if cur := s.cert.Load(); cur != nil {
		next.pair = cur.pair
	}
	s.cert.Store(&next)
	s.publishStatus()
}

// rateLimitRetryAfter reads the Retry-After the local API preserved from the
// CA's ACME rate-limit response. Tests override it to simulate a header.
var rateLimitRetryAfter = local.RateLimitRetryAfter

// retryAfterPattern matches the "retry after 2026-12-13 13:38:16 UTC" text
// Let's Encrypt puts in its rate-limit message. The local API does not always
// keep a parseable Retry-After header, so the message is the fallback.
var retryAfterPattern = regexp.MustCompile(`retry after (\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?: [A-Za-z]{2,5})?)`)

// retryAtFromError returns the time before which issuance should not be
// retried, or the zero time when err did not ask for a wait.
func retryAtFromError(err error) time.Time {
	if wait, ok := rateLimitRetryAfter(err); ok && wait > 0 {
		return time.Now().Add(wait)
	}
	m := retryAfterPattern.FindStringSubmatch(err.Error())
	if m == nil {
		return time.Time{}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05 MST",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05",
	} {
		if at, err := time.Parse(layout, m[1]); err == nil {
			return at
		}
	}
	return time.Time{}
}

// newCertPair parses the PEM pair tailscaled returns and reads its expiry.
func newCertPair(certPEM, keyPEM []byte) (*certPair, error) {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse certificate pair: %w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("parse leaf certificate: %w", err)
	}
	cert.Leaf = leaf
	return &certPair{cert: &cert, notAfter: leaf.NotAfter}, nil
}

// warmCertificate fills the certificate cache in the background, so listeners
// bind before issuance finishes. A failure is logged but does not stop serving:
// a later handshake retries through the same coalesced fetch.
func (s *Server) warmCertificate(ctx context.Context, issuer certPairer, domain string) {
	start := time.Now()
	slog.Info("warming TLS certificate", "server", s.name, "domain", domain)
	if _, err := s.fetchCertificateOnce(ctx, issuer, domain); err != nil {
		tsproxy.ReportError(err, "context", "warm TLS certificate", "server", s.name, "domain", domain)
		return
	}
	slog.Info("TLS certificate ready",
		"server", s.name,
		"domain", domain,
		"took", time.Since(start).Round(time.Millisecond),
	)
}

// maintainCertificate keeps the certificate fresh for as long as the server
// runs.
func (s *Server) maintainCertificate(ctx context.Context, issuer certPairer, domain string) error {
	refresh := time.NewTicker(certRefreshInterval)
	defer refresh.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-refresh.C:
			if _, err := s.fetchCertificateOnce(ctx, issuer, domain); err != nil {
				tsproxy.ReportError(err, "context", "refresh TLS certificate", "server", s.name, "domain", domain)
			}
		}
	}
}
