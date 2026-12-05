package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
)

var slugPattern = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

// Sentinel errors for config validation and env expansion. Callers match with
// errors.Is; messages stay stable for diagnostics.
var (
	ErrNameEmpty          = errors.New("name cannot be empty")
	ErrNameInvalid        = errors.New("must contain only letters, numbers, and underscores")
	ErrUndefinedToken     = errors.New("references undefined token")
	ErrUnknownHandlerType = errors.New("unknown type")
	ErrListenRequired     = errors.New("listen address is required")
	ErrUpstreamRequired   = errors.New("upstream_address is required")
	ErrDuplicateListen    = errors.New("duplicate listen address")
	ErrUndefinedEnvVar    = errors.New("references undefined environment variable(s)")
	ErrForwardHostOnly    = errors.New("forward must be a host without a port")
	ErrStatusListen       = errors.New("status_listen must be host:port")
	ErrStateStore         = errors.New("state_store must be a file path, file:PATH, or postgres URL")
)

// DefaultStatusListen is the loopback address of the status page and /health
// when status_listen is empty.
const DefaultStatusListen = "127.0.0.1:8090"

// StateStoreKind identifies the backend that persists tsnet node state.
type StateStoreKind string

const (
	StateStoreFile     StateStoreKind = "file"
	StateStorePostgres StateStoreKind = "postgres"
)

// Config is the top-level configuration for ts-proxy.
type Config struct {
	StateDir     string                  `mapstructure:"state_dir" yaml:"state_dir"`
	StateStore   string                  `mapstructure:"state_store" yaml:"state_store"`
	StopOnFail   bool                    `mapstructure:"stop_on_fail" yaml:"stop_on_fail"`
	StatusListen string                  `mapstructure:"status_listen" yaml:"status_listen"`
	Tokens       map[string]TokenConfig  `mapstructure:"tokens" yaml:"tokens"`
	Servers      map[string]ServerConfig `mapstructure:"servers" yaml:"servers"`
}

// TokenConfig defines a Tailscale authentication token.
// One token can be referenced by many servers (1:n relationship).
type TokenConfig struct {
	AuthKey string `mapstructure:"auth_key" yaml:"auth_key"`
}

// ServerConfig defines a single Tailscale node with its handlers.
type ServerConfig struct {
	Hostname string `mapstructure:"hostname" yaml:"hostname"`
	Token    string `mapstructure:"token" yaml:"token"`
	// Forward is a host (no port) that receives unmatched inbound TCP.
	// Each connection to the node on port N is dialed as Forward:N.
	// Empty means unmatched TCP is rejected. Explicit handlers still win.
	Forward  string          `mapstructure:"forward" yaml:"forward,omitempty"`
	Handlers []HandlerConfig `mapstructure:"handlers" yaml:"handlers"`
}

// HandlerConfig defines how a handler listens and where it forwards traffic.
type HandlerConfig struct {
	Type            string `mapstructure:"type" yaml:"type"`
	Listen          string `mapstructure:"listen" yaml:"listen"`
	UpstreamAddress string `mapstructure:"upstream_address" yaml:"upstream_address"`
	UpstreamNetwork string `mapstructure:"upstream_network" yaml:"upstream_network"`
	Funnel          bool   `mapstructure:"funnel" yaml:"funnel"`
	TLS             bool   `mapstructure:"tls" yaml:"tls"`
}

// ValidateSlug checks that a name contains only letters, numbers, and underscores.
func ValidateSlug(slug string) error {
	if slug == "" {
		return ErrNameEmpty
	}
	if !slugPattern.MatchString(slug) {
		return fmt.Errorf("name %q is invalid: %w", slug, ErrNameInvalid)
	}
	return nil
}

// SetDefaults fills in default values for unset fields.
func (c *Config) SetDefaults() {
	if c.StateDir == "" {
		c.StateDir = "/var/lib/ts-proxy"
	}
	// "file:" means an env expansion left the path empty; fall back to the
	// state directory instead of shipping a blank path into Validate.
	if c.StateStore == "" || c.StateStore == "file:" {
		c.StateStore = "file:" + c.StateDir
	}
	if c.StatusListen == "" {
		c.StatusListen = DefaultStatusListen
	}
	if c.Tokens == nil {
		c.Tokens = make(map[string]TokenConfig)
	}
	if c.Servers == nil {
		c.Servers = make(map[string]ServerConfig)
	}
	for name, srv := range c.Servers {
		if srv.Hostname == "" {
			srv.Hostname = name
		}
		srv.Forward = strings.TrimSpace(srv.Forward)
		for i := range srv.Handlers {
			h := &srv.Handlers[i]
			// Funnel always terminates TLS at the Tailscale edge. Force TLS so
			// X-Forwarded-Proto, host redirects, and display flags match reality
			// when operators set funnel: true without an explicit tls: true.
			if h.Funnel {
				h.TLS = true
			}
			if h.UpstreamNetwork == "" {
				h.UpstreamNetwork = "tcp"
			}
			if h.Listen == "" && h.Type == "http" {
				if h.TLS {
					h.Listen = ":443"
				} else {
					h.Listen = ":80"
				}
			}
		}
		c.Servers[name] = srv
	}
}

// ParseStateStore resolves a state_store URL into a backend kind and location.
//
// An empty URL selects the file backend rooted at stateDir. A bare path and a
// file:PATH URL select the file backend. postgres:// and postgresql:// select
// the postgres backend and return the original URL as the location.
func ParseStateStore(rawURL, stateDir string) (StateStoreKind, string, error) {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return StateStoreFile, stateDir, nil
	}

	switch {
	case strings.HasPrefix(raw, "postgres://"), strings.HasPrefix(raw, "postgresql://"):
		return StateStorePostgres, raw, nil
	case strings.HasPrefix(raw, "file:"):
		u, err := url.Parse(raw)
		if err != nil {
			return "", "", fmt.Errorf("%w: %q", ErrStateStore, raw)
		}
		path := u.Path
		if u.Opaque != "" {
			path = u.Opaque
		} else if u.Host != "" {
			path = u.Host + u.Path
		}
		if path == "" {
			return "", "", fmt.Errorf("%w: empty file path", ErrStateStore)
		}
		return StateStoreFile, path, nil
	case strings.Contains(raw, "://"):
		return "", "", fmt.Errorf("%w: %q", ErrStateStore, raw)
	default:
		return StateStoreFile, raw, nil
	}
}

// ExpandEnv expands environment variable references (using ${VAR} or $VAR syntax)
// in all string fields of the configuration.
//
// Supported fields:
//   - state_dir
//   - state_store
//   - status_listen
//   - tokens.<name>.auth_key
//   - servers.<name>.hostname
//   - servers.<name>.token
//   - servers.<name>.forward
//   - servers.<name>.handlers[].type
//   - servers.<name>.handlers[].listen
//   - servers.<name>.handlers[].upstream_address
//   - servers.<name>.handlers[].upstream_network
//
// It collects errors for every field that references an undefined variable and
// returns them joined with errors.Join (so all problems are reported at once).
func (c *Config) ExpandEnv() error {
	// Helper that expands a single value and reports missing vars with context.
	expand := func(context string, original string) (string, error) {
		if original == "" {
			return "", nil
		}

		missing := []string{}
		seen := map[string]bool{}

		expanded := os.Expand(original, func(key string) string {
			if seen[key] {
				val, ok := os.LookupEnv(key)
				if !ok {
					return ""
				}
				return val
			}
			seen[key] = true

			if val, ok := os.LookupEnv(key); ok {
				return val
			}
			missing = append(missing, key)
			return ""
		})

		if len(missing) > 0 {
			return expanded, fmt.Errorf("%s: %w: %s (original: %q)",
				context, ErrUndefinedEnvVar, strings.Join(missing, ", "), original)
		}
		return expanded, nil
	}

	var expandErrs []error
	collect := func(err error) {
		if err != nil {
			expandErrs = append(expandErrs, err)
		}
	}

	// Top level
	var err error
	c.StateDir, err = expand("state_dir", c.StateDir)
	collect(err)

	c.StateStore, err = expand("state_store", c.StateStore)
	collect(err)

	c.StatusListen, err = expand("status_listen", c.StatusListen)
	collect(err)

	// Tokens
	for name, token := range c.Tokens {
		token.AuthKey, err = expand(fmt.Sprintf("token %q auth_key", name), token.AuthKey)
		c.Tokens[name] = token
		collect(err)
	}

	// Servers + handlers
	for sname, srv := range c.Servers {
		srv.Hostname, err = expand(fmt.Sprintf("server %q hostname", sname), srv.Hostname)
		collect(err)

		srv.Token, err = expand(fmt.Sprintf("server %q token", sname), srv.Token)
		collect(err)

		srv.Forward, err = expand(fmt.Sprintf("server %q forward", sname), srv.Forward)
		collect(err)

		for i := range srv.Handlers {
			h := &srv.Handlers[i]
			prefix := fmt.Sprintf("server %q handler[%d]", sname, i)

			h.Type, err = expand(prefix+" type", h.Type)
			collect(err)

			h.Listen, err = expand(prefix+" listen", h.Listen)
			collect(err)

			h.UpstreamAddress, err = expand(prefix+" upstream_address", h.UpstreamAddress)
			collect(err)

			h.UpstreamNetwork, err = expand(prefix+" upstream_network", h.UpstreamNetwork)
			collect(err)
		}

		c.Servers[sname] = srv
	}

	return errors.Join(expandErrs...)
}

// Validate checks that the config is well-formed.
func (c *Config) Validate() error {
	if err := validateStatusListen(c.StatusListen); err != nil {
		return err
	}
	if _, _, err := ParseStateStore(c.StateStore, c.StateDir); err != nil {
		return err
	}
	for name := range c.Tokens {
		if err := ValidateSlug(name); err != nil {
			return fmt.Errorf("token %q: %w", name, err)
		}
	}
	for name, srv := range c.Servers {
		if err := ValidateSlug(name); err != nil {
			return fmt.Errorf("server %q: %w", name, err)
		}
		if srv.Token != "" {
			if _, ok := c.Tokens[srv.Token]; !ok {
				return fmt.Errorf("server %q: %w %q", name, ErrUndefinedToken, srv.Token)
			}
		}
		if err := validateForward(srv.Forward); err != nil {
			return fmt.Errorf("server %q: %w", name, err)
		}
		seen := make(map[string]bool)
		for i, h := range srv.Handlers {
			switch h.Type {
			case "tcp", "http":
			default:
				return fmt.Errorf("server %q: handler[%d]: %w %q", name, i, ErrUnknownHandlerType, h.Type)
			}
			if h.Listen == "" {
				return fmt.Errorf("server %q: handler[%d]: %w", name, i, ErrListenRequired)
			}
			if h.UpstreamAddress == "" {
				return fmt.Errorf("server %q: handler[%d]: %w", name, i, ErrUpstreamRequired)
			}
			key := h.Listen
			if seen[key] {
				return fmt.Errorf("server %q: handler[%d]: %w %q", name, i, ErrDuplicateListen, h.Listen)
			}
			seen[key] = true
		}
	}
	return nil
}

// validateStatusListen checks that addr is empty or host:port.
func validateStatusListen(addr string) error {
	if addr == "" {
		return nil
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return fmt.Errorf("%w: %q", ErrStatusListen, addr)
	}
	return nil
}

// validateForward checks that forward is empty or a host with no port.
// IPv4, IPv6 (unbracketed), and hostnames without ':' are accepted.
func validateForward(fwd string) error {
	if fwd == "" {
		return nil
	}
	if _, err := netip.ParseAddr(fwd); err == nil {
		return nil
	}
	if _, _, err := net.SplitHostPort(fwd); err == nil {
		return fmt.Errorf("%w: %q", ErrForwardHostOnly, fwd)
	}
	if strings.Contains(fwd, ":") || strings.ContainsAny(fwd, "/[]") {
		return fmt.Errorf("%w: %q", ErrForwardHostOnly, fwd)
	}
	return nil
}

// ServerNames returns sorted server names for deterministic iteration.
func (c *Config) ServerNames() []string {
	names := make([]string, 0, len(c.Servers))
	for name := range c.Servers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// handlerTypeFlags returns a display label like "HTTP", "HTTP+TLS", or "TCP+Funnel".
func handlerTypeFlags(h HandlerConfig) string {
	var flagParts []string
	if h.TLS {
		flagParts = append(flagParts, "TLS")
	}
	if h.Funnel {
		flagParts = append(flagParts, "Funnel")
	}
	typeFlags := strings.ToUpper(h.Type)
	if len(flagParts) > 0 {
		typeFlags += "+" + strings.Join(flagParts, "+")
	}
	return typeFlags
}

// handlerColumnWidths returns max widths for listen and type/flags columns
// across the given handlers, for aligned multi-server display.
func handlerColumnWidths(handlers []HandlerConfig) (maxListen, maxTypeFlags int) {
	for _, h := range handlers {
		if len(h.Listen) > maxListen {
			maxListen = len(h.Listen)
		}
		if n := len(handlerTypeFlags(h)); n > maxTypeFlags {
			maxTypeFlags = n
		}
	}
	return maxListen, maxTypeFlags
}

// formatHandlerLine returns one indented handler line for DisplayString-style output.
func formatHandlerLine(h HandlerConfig, maxListen, maxTypeFlags int) string {
	return fmt.Sprintf("  %-*s %-*s -> %s\n",
		maxListen, h.Listen,
		maxTypeFlags, handlerTypeFlags(h),
		h.UpstreamAddress)
}

// HandlerSection is one named block in DisplayString-style output.
type HandlerSection struct {
	Header   string
	Handlers []HandlerConfig
}

// SectionHeader formats one display block: name, parenthetical identity,
// optional token and forward tags, and a trailing newline.
// identity is the text inside the parentheses (configured "hostname: …" or a live FQDN).
func SectionHeader(name, identity, token, forward string) string {
	header := fmt.Sprintf("%s (%s)", name, identity)
	if token != "" {
		header += fmt.Sprintf(" [token: %s]", token)
	}
	if forward != "" {
		header += fmt.Sprintf(" [forward: %s]", forward)
	}
	return header + "\n"
}

// FormatHandlerSections renders handler tables under each section header.
// Column widths are computed across all sections so multi-server output lines up.
func FormatHandlerSections(sections []HandlerSection) string {
	var all []HandlerConfig
	for _, s := range sections {
		all = append(all, s.Handlers...)
	}
	maxListen, maxTypeFlags := handlerColumnWidths(all)

	var b strings.Builder
	for _, s := range sections {
		b.WriteString(s.Header)
		for _, h := range s.Handlers {
			b.WriteString(formatHandlerLine(h, maxListen, maxTypeFlags))
		}
	}
	return b.String()
}

// DisplayString returns a human-readable representation of configured servers.
func (c *Config) DisplayString() string {
	names := c.ServerNames()
	sections := make([]HandlerSection, 0, len(names))
	for _, name := range names {
		srv := c.Servers[name]
		sections = append(sections, HandlerSection{
			Header:   SectionHeader(name, "hostname: "+srv.Hostname, srv.Token, srv.Forward),
			Handlers: srv.Handlers,
		})
	}
	return FormatHandlerSections(sections)
}
