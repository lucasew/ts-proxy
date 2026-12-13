package server

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// errTransportBoom stands in for a transport-level failure.
var errTransportBoom = errors.New("connection refused")

func acmeResponse(status int, header http.Header, body string) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode:    status,
		Status:        http.StatusText(status),
		Header:        header,
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func TestACMERateLimitTransportFailsFast(t *testing.T) {
	const body = `{"type":"urn:ietf:params:acme:error:rateLimited","detail":"too many certificates","status":429}`
	header := http.Header{}
	header.Set("Retry-After", "Sun, 13 Dec 2026 13:38:16 GMT")
	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return acmeResponse(http.StatusTooManyRequests, header, body), nil
	})
	req := httptest.NewRequest(http.MethodPost, "https://acme-v02.api.letsencrypt.org/acme/new-order", nil)

	res, err := acmeRateLimitTransport{base: base}.RoundTrip(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, res.StatusCode,
		"the ACME client retries 429 but not 400")
	require.Equal(t, http.StatusText(http.StatusBadRequest), res.Status)

	got, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.JSONEq(t, body, string(got), "the problem document must survive")
	require.Equal(t, "Sun, 13 Dec 2026 13:38:16 GMT", res.Header.Get("Retry-After"),
		"the CA retry time must survive")
	require.Equal(t, int64(len(body)), res.ContentLength)
}

func TestACMERateLimitTransportLeavesOtherResponses(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "other problem type", status: http.StatusTooManyRequests, body: `{"type":"about:blank","status":429}`},
		{name: "plain 429", status: http.StatusTooManyRequests, body: "too many requests"},
		{name: "unavailable problem", status: http.StatusServiceUnavailable, body: `{"type":"urn:ietf:params:acme:error:serverInternal","status":503}`},
		{name: "ok", status: http.StatusOK, body: `{"status":"valid"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := roundTripFunc(func(*http.Request) (*http.Response, error) {
				return acmeResponse(tc.status, nil, tc.body), nil
			})
			req := httptest.NewRequest(http.MethodGet, "https://acme-v02.api.letsencrypt.org/directory", nil)

			res, err := acmeRateLimitTransport{base: base}.RoundTrip(req)
			require.NoError(t, err)
			require.Equal(t, tc.status, res.StatusCode)
			got, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(got))
		})
	}
}

func TestACMERateLimitTransportKeepsBaseError(t *testing.T) {
	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errTransportBoom
	})
	req := httptest.NewRequest(http.MethodGet, "https://acme-v02.api.letsencrypt.org/directory", nil)

	_, err := (acmeRateLimitTransport{base: base}).RoundTrip(req)
	require.ErrorIs(t, err, errTransportBoom)
}

func TestSurfaceACMERateLimitsWrapsDefaultTransport(t *testing.T) {
	prev := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = prev })

	SurfaceACMERateLimits()

	_, ok := http.DefaultClient.Transport.(acmeRateLimitTransport)
	require.True(t, ok, "the ACME client reads http.DefaultClient.Transport")
}
