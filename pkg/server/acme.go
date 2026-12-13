package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
)

// acmeRateLimitType is the ACME problem type the CA returns when it refuses to
// issue another certificate for a while.
const acmeRateLimitType = "urn:ietf:params:acme:error:rateLimited"

// SurfaceACMERateLimits makes the ACME client return a CA rate limit at once
// instead of retrying it inside tailscaled. tsnet's local API fetches the node
// certificate through tailscaled, whose ACME client treats a 429 as retriable
// and sleeps inside the request until our fetch timeout cancels it. The
// timeout error carries no retry time, so the status page cannot say when
// issuance may resume. Rewriting only the rate-limit problem to a
// non-retriable status keeps the problem document and its Retry-After header,
// which the local API turns back into a 429 for the certificate fetch.
func SurfaceACMERateLimits() {
	acmeTransportOnce.Do(func() {
		base := http.DefaultClient.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		http.DefaultClient.Transport = acmeRateLimitTransport{base: base}
	})
}

var acmeTransportOnce sync.Once

// acmeRateLimitTransport rewrites an ACME rate-limit 429 to 400, which the
// ACME client does not retry.
type acmeRateLimitTransport struct {
	base http.RoundTripper
}

func (t acmeRateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(req)
	if err != nil || res.Body == nil || res.StatusCode != http.StatusTooManyRequests {
		return res, err
	}
	body, readErr := io.ReadAll(res.Body)
	reportClose(res.Body.Close(), "ACME rate-limit response")
	res.Body = io.NopCloser(bytes.NewReader(body))
	if readErr != nil {
		return res, nil
	}
	res.ContentLength = int64(len(body))
	if !isACMERateLimit(body) {
		return res, nil
	}
	// The body keeps status 429, so the ACME error text still names the rate
	// limit and carries the CA's "retry after" sentence.
	res.StatusCode = http.StatusBadRequest
	res.Status = http.StatusText(http.StatusBadRequest)
	return res, nil
}

// isACMERateLimit reports whether body is an ACME problem document whose type
// is the rate-limit type.
func isACMERateLimit(body []byte) bool {
	var problem struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(body, &problem) != nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(problem.Type), ":ratelimited")
}
