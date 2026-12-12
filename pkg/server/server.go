package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/lewtec/lewkit/x/event"
	"github.com/lucasew/ts-proxy/pkg/config"
	"github.com/lucasew/ts-proxy/pkg/handler"
	"github.com/lucasew/ts-proxy/pkg/statestore"
	"github.com/lucasew/ts-proxy/pkg/tsproxy"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn"
	"tailscale.com/tsnet"
)

// Sentinel errors for Server lifecycle.
var (
	ErrNotStarted         = errors.New("server not started")
	ErrUnknownHandlerType = errors.New("unknown handler type")
)

// Options for creating a Server.
type Options struct {
	Hostname string
	StateDir string
	AuthKey  string
	Forward  string
	Handlers []config.HandlerConfig
	// Store returns the persisted tsnet state for a server key. Nil keeps
	// tsnet's default file store at StateDir/tailscaled.state. When set, tsnet
	// also keeps the TLS certificate and its ACME account key in this store
	// (see EnableStateStoreCerts).
	Store statestore.Store
}

// EnableStateStoreCerts makes tsnet keep the TLS certificate and its ACME
// account key in the configured Store instead of StateDir/certs.
//
// tsnet only takes that path when it detects Kubernetes, and the hostinfo
// package caches the environment type on first use, so this MUST run before
// any server starts. It is meant for the postgres backend, whose StateDir is
// ephemeral; the file backend keeps its persistent directory and does not need
// it. Side effect: the node reports Hostinfo.Env as "k8s".
func EnableStateStoreCerts() error {
	if os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
		if err := os.Setenv("KUBERNETES_SERVICE_HOST", "127.0.0.1"); err != nil {
			return err
		}
	}
	if os.Getenv("KUBERNETES_SERVICE_PORT") == "" {
		if err := os.Setenv("KUBERNETES_SERVICE_PORT", "443"); err != nil {
			return err
		}
	}
	return nil
}

// Server manages a single Tailscale node and its handlers.
type Server struct {
	name    string
	opts    Options
	sm      *StateMachine
	ts      currentTS
	bus     *event.Bus[struct{}]
	authURL atomic.Pointer[string]
	// certFlight coalesces certificate fetches for this node's domain.
	certFlight singleflight.Group
	// cert is the last certificate fetch result shown on the status page.
	cert atomic.Pointer[certStatus]
}

// NewServer creates a server from options.
func NewServer(name string, opts Options) *Server {
	return &Server{
		name: name,
		opts: opts,
		sm:   NewStateMachine(),
	}
}

// Name returns the server's slug name.
func (s *Server) Name() string {
	return s.name
}

// State returns the current lifecycle state.
func (s *Server) State() State {
	return s.sm.Current()
}

// FQDN returns the fully qualified domain name after authentication,
// falling back to the configured hostname.
func (s *Server) FQDN() string {
	if ts := s.ts.get(); ts != nil {
		for _, domain := range ts.CertDomains() {
			return domain
		}
	}
	return s.opts.Hostname
}

// mustTransition records a lifecycle change; invalid transitions are logged and ignored
// so callers keep working even if the state machine lags behind reality.
func (s *Server) mustTransition(to State) {
	if err := s.sm.Transition(to); err != nil {
		slog.Warn("state transition rejected", "server", s.name, "to", to, "current", s.sm.Current(), "err", err)
		return
	}
	s.publishStatus()
}

func (s *Server) publishStatus() {
	if s.bus != nil {
		s.bus.PublishKeep(struct{}{})
	}
}

// AuthURL is the Tailscale login link while this node still needs a user.
// It is empty once the node is authenticated, and before Tailscale has a link.
func (s *Server) AuthURL() string {
	if cur := s.authURL.Load(); cur != nil {
		return *cur
	}
	return ""
}

// Certificate returns the node certificate lifecycle and when it last changed.
// The state is empty for a server that never tried a TLS certificate.
func (s *Server) Certificate() (CertState, time.Time) {
	if cur := s.cert.Load(); cur != nil {
		return cur.state, cur.at
	}
	return "", time.Time{}
}

// setCertificate records a fetch result and wakes the status stream.
func (s *Server) setCertificate(state CertState) {
	s.cert.Store(&certStatus{state: state, at: time.Now()})
	s.publishStatus()
}

func (s *Server) setAuthURL(url string) {
	if cur := s.authURL.Load(); cur != nil && *cur == url {
		return
	}
	if url == "" && s.authURL.Load() == nil {
		return
	}
	s.authURL.Store(&url)
	s.publishStatus()
}

// collectAuthURL polls Tailscale until ctx ends and publishes when the login link changes.
// LocalClient waits until Start finishes, so this must not run on the status request path.
func (s *Server) collectAuthURL(ctx context.Context, ts *tsnet.Server) {
	lc, err := ts.LocalClient()
	if err != nil || ctx.Err() != nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		st, err := lc.Status(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil && st != nil {
			s.setAuthURL(st.AuthURL)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Start initializes the Tailscale node and authenticates.
func (s *Server) Start(ctx context.Context) error {
	s.mustTransition(StateStarting)

	if err := os.MkdirAll(s.opts.StateDir, 0700); err != nil {
		s.mustTransition(StateFailed)
		return fmt.Errorf("create state dir %s: %w", s.opts.StateDir, err)
	}

	state, err := s.openStateStore()
	if err != nil {
		s.mustTransition(StateFailed)
		return err
	}

	ts := &tsnet.Server{
		Hostname: s.opts.Hostname,
		Dir:      s.opts.StateDir,
		Store:    state,
		Logf:     s.tsnetLogf,
	}
	if s.opts.AuthKey != "" {
		ts.AuthKey = s.opts.AuthKey
	}
	s.ts.set(ts)

	s.mustTransition(StateAuthenticating)
	slog.Info("authenticating", "server", s.name)
	authCtx, stopAuth := context.WithCancel(ctx)
	defer stopAuth()
	go s.collectAuthURL(authCtx, ts)

	_, err = ts.Up(ctx)
	stopAuth()
	s.setAuthURL("")
	if err != nil {
		s.mustTransition(StateFailed)
		if cerr := ts.Close(); cerr != nil {
			tsproxy.ReportError(cerr, "context", "tailscale close error")
		}
		s.ts.clear(ts)
		return fmt.Errorf("tailscale up: %w", err)
	}

	slog.Info("authenticated", "server", s.name, "fqdn", s.FQDN())
	return nil
}

// Serve starts all handlers. Must be called after Start.
func (s *Server) Serve(ctx context.Context) error {
	ts := s.ts.get()
	if ts == nil {
		return ErrNotStarted
	}

	lc, err := ts.LocalClient()
	if err != nil {
		s.mustTransition(StateFailed)
		return fmt.Errorf("local client: %w", err)
	}

	whoIs := func(ctx context.Context, remoteAddr string) (*apitype.WhoIsResponse, error) {
		return lc.WhoIs(ctx, remoteAddr)
	}

	fqdn := s.FQDN()
	s.mustTransition(StateRunning)

	g, gCtx := errgroup.WithContext(ctx)

	// Warm the certificate in the background so a slow ACME order does not
	// delay binding. A handshake that arrives first waits inside tsnet, which
	// serialises issuance per domain, so the listener stays up and later
	// handshakes reuse the result.
	if s.needsTLS() {
		g.Go(func() error {
			s.warmCertificate(gCtx, lc, fqdn)
			return nil
		})
		// ts-proxy uses tsnet ListenTLS directly, so tsnet's Serve cert
		// refresh loop never runs. Poke the certificate ourselves so a
		// renewal happens even when the node sees no inbound TLS traffic.
		g.Go(func() error { return s.maintainCertificate(gCtx, lc, fqdn) })
	}

	if s.opts.Forward != "" {
		fwd := handler.NewTCP("tcp", s.opts.Forward)
		unreg := ts.RegisterFallbackTCPHandler(forwardFallback{
			ctx:  gCtx,
			name: s.name,
			host: s.opts.Forward,
			h:    fwd,
		}.handle)
		defer unreg()
		defer fwd.Shutdown()
		slog.Info("forward fallback", "server", s.name, "target", s.opts.Forward)
	} else if len(s.opts.Handlers) == 0 {
		slog.Warn("no handlers and no forward; rejecting all connections", "server", s.name)
	}

	for _, hc := range s.opts.Handlers {
		g.Go(func() error {
			h, err := s.createHandler(hc, fqdn, whoIs)
			if err != nil {
				return fmt.Errorf("create handler %s %s: %w", hc.Type, hc.Listen, err)
			}

			lf := listenerFunc(ts, hc.TLS, hc.Funnel)
			ln, err := lf("tcp", hc.Listen)
			if err != nil {
				return fmt.Errorf("listen %s: %w", hc.Listen, err)
			}
			defer func() { reportClose(ln.Close(), "listener close error") }()

			slog.Info("handler listening",
				"server", s.name,
				"type", hc.Type,
				"listen", hc.Listen,
				"upstream", hc.UpstreamAddress,
			)
			return h.Serve(gCtx, ln)
		})
	}
	if len(s.opts.Handlers) == 0 {
		// No listeners: stay up so the node remains on the tailnet
		// (forward fallback, or an empty server that rejects everything).
		g.Go(func() error {
			<-gCtx.Done()
			return nil
		})
	}

	err = g.Wait()
	if err != nil {
		s.mustTransition(StateFailed)
	} else {
		s.mustTransition(StateStopped)
	}
	return err
}

// reportClose funnels Close errors through ReportError (which filters expected
// net.ErrClosed / context cancel noise).
func reportClose(err error, msg string) {
	if err != nil {
		tsproxy.ReportError(err, "context", msg)
	}
}

// Run performs the full lifecycle: start, serve, close.
func (s *Server) Run(ctx context.Context) error {
	if err := s.Start(ctx); err != nil {
		return err
	}
	defer func() { reportClose(s.Close(), "server close error") }()
	return s.Serve(ctx)
}

// Close shuts down the Tailscale node.
func (s *Server) Close() error {
	ts := s.ts.take()
	if ts == nil {
		return nil
	}
	return ts.Close()
}

// tsnetLogf routes tsnet's verbose backend logs (including certificate
// issuance) to slog, so `-v` shows them instead of discarding them.
func (s *Server) tsnetLogf(format string, args ...any) {
	slog.Debug(fmt.Sprintf(format, args...), "server", s.name, "component", "tsnet")
}

// needsTLS reports whether any handler terminates TLS.
func (s *Server) needsTLS() bool {
	for _, hc := range s.opts.Handlers {
		if hc.TLS || hc.Funnel {
			return true
		}
	}
	return false
}

// certPairer is the part of *local.Client used to warm a TLS certificate.
type certPairer interface {
	CertPairWithValidity(ctx context.Context, domain string, minValidity time.Duration) (certPEM, keyPEM []byte, err error)
}

// CertState is the node certificate lifecycle reported on the status page.
type CertState string

const (
	// CertPending means a fetch is in flight.
	CertPending CertState = "pending"
	// CertReady means the last fetch returned a certificate.
	CertReady CertState = "ready"
	// CertFailed means the last warm-up failed. A TLS handshake may still
	// retry issuance, so this is a hint, not a hard failure.
	CertFailed CertState = "failed"
)

// certStatus is the last certificate fetch result. It is stored behind a
// pointer so the status page can read it without locking.
type certStatus struct {
	state CertState
	at    time.Time
}

// certWarmTimeout bounds a background certificate fetch. Issuance can wait for
// DNS propagation, which is slower than the HTTP read header timeout.
const certWarmTimeout = 5 * time.Minute

// warmCertificate fills the node certificate cache in the background, so
// listeners can bind before issuance finishes. A failure is logged but does
// not stop serving: a later handshake can still retry issuance.
func (s *Server) warmCertificate(ctx context.Context, issuer certPairer, domain string) {
	start := time.Now()
	s.setCertificate(CertPending)
	slog.Info("warming TLS certificate", "server", s.name, "domain", domain)
	if err := s.fetchCertificateOnce(ctx, issuer, domain); err != nil {
		s.setCertificate(CertFailed)
		tsproxy.ReportError(err, "context", "warm TLS certificate", "server", s.name, "domain", domain)
		return
	}
	s.setCertificate(CertReady)
	slog.Info("TLS certificate ready",
		"server", s.name,
		"domain", domain,
		"took", time.Since(start).Round(time.Millisecond),
	)
}

// fetchCertificateOnce coalesces concurrent fetches for the same domain, so a
// warm-up and a refresh share one call instead of issuing twice.
func (s *Server) fetchCertificateOnce(ctx context.Context, issuer certPairer, domain string) error {
	_, err, _ := s.certFlight.Do(domain, func() (any, error) {
		return nil, s.fetchCertificate(ctx, issuer, domain)
	})
	return err
}

// fetchCertificate asks tsnet for the node certificate with the ACME-style
// minimum validity of zero. If the cached certificate is still valid, tsnet
// returns it and starts an asynchronous renewal when one is due; if it has
// expired, tsnet renews synchronously under the timeout.
func (s *Server) fetchCertificate(ctx context.Context, issuer certPairer, domain string) error {
	ctx, cancel := context.WithTimeout(ctx, certWarmTimeout)
	defer cancel()
	_, _, err := issuer.CertPairWithValidity(ctx, domain, 0)
	return err
}

// certRefreshInterval matches tsnet's Serve refresh loop. ts-proxy uses
// ListenTLS, so that loop never starts and this one pokes the certificate so
// an idle node still renews before expiry.
const certRefreshInterval = time.Hour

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
			if err := s.fetchCertificateOnce(ctx, issuer, domain); err != nil {
				// Keep the previous state: the cached certificate may still
				// serve, and the next tick retries.
				tsproxy.ReportError(err, "context", "refresh TLS certificate", "server", s.name, "domain", domain)
				continue
			}
			s.setCertificate(CertReady)
		}
	}
}

// openStateStore builds the persisted state for this server. A nil store
// leaves tsnet on its default file store under StateDir.
func (s *Server) openStateStore() (ipn.StateStore, error) {
	if s.opts.Store == nil {
		return nil, nil
	}
	state, err := s.opts.Store(s.name)
	if err != nil {
		return nil, fmt.Errorf("open state store: %w", err)
	}
	return state, nil
}

// ResetState prepares the server for a restart by resetting the state machine.
func (s *Server) ResetState() {
	s.sm.Reset()
	s.publishStatus()
}

// currentTS publishes the live tsnet node.
// set, get, clear, and take are atomic so a status snapshot can read the
// node while Start or Close swaps it.
type currentTS struct {
	p atomic.Pointer[tsnet.Server]
}

func (c *currentTS) set(ts *tsnet.Server) { c.p.Store(ts) }

func (c *currentTS) get() *tsnet.Server { return c.p.Load() }

// clear forgets ts when it is still the published node.
func (c *currentTS) clear(ts *tsnet.Server) { c.p.CompareAndSwap(ts, nil) }

// take removes the published node and returns it.
func (c *currentTS) take() *tsnet.Server { return c.p.Swap(nil) }

func (s *Server) createHandler(hc config.HandlerConfig, fqdn string, whoIs handler.WhoIsFunc) (handler.Handler, error) {
	switch hc.Type {
	case "tcp":
		return handler.NewTCP(hc.UpstreamNetwork, hc.UpstreamAddress), nil
	case "http":
		// Funnel always serves TLS at the edge; honor that even if the
		// handler config omitted tls (SetDefaults also normalizes this).
		return handler.NewHTTP(handler.HTTPOptions{
			Hostname:        fqdn,
			EnableTLS:       hc.TLS || hc.Funnel,
			UpstreamAddress: hc.UpstreamAddress,
			UpstreamNetwork: hc.UpstreamNetwork,
			WhoIs:           whoIs,
		}), nil
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnknownHandlerType, hc.Type)
	}
}

func listenerFunc(ts *tsnet.Server, tlsOn, funnel bool) func(string, string) (net.Listener, error) {
	if funnel {
		return func(network, addr string) (net.Listener, error) {
			return ts.ListenFunnel(network, addr)
		}
	}
	if tlsOn {
		return ts.ListenTLS
	}
	return ts.Listen
}
