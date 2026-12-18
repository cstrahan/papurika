package papurika

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
)

// RetryPolicy controls automatic retry of safe (idempotent) requests.
type RetryPolicy struct {
	MaxAttempts int           // total attempts including the first (default 3)
	BaseBackoff time.Duration // default 200ms, exponential with full jitter
	MaxBackoff  time.Duration // default 5s
}

// DefaultRetryPolicy is applied when none is supplied.
var DefaultRetryPolicy = RetryPolicy{MaxAttempts: 3, BaseBackoff: 200 * time.Millisecond, MaxBackoff: 5 * time.Second}

func (p RetryPolicy) normalized() RetryPolicy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = DefaultRetryPolicy.MaxAttempts
	}
	if p.BaseBackoff <= 0 {
		p.BaseBackoff = DefaultRetryPolicy.BaseBackoff
	}
	if p.MaxBackoff <= 0 {
		p.MaxBackoff = DefaultRetryPolicy.MaxBackoff
	}
	return p
}

// buildHTTPClient constructs a pooled client with per-client TLS config (never
// the global default). caCert, if set, is a PEM file path to trust.
func buildHTTPClient(insecure bool, caCert string, timeout time.Duration) (*http.Client, error) {
	tlsCfg := &tls.Config{InsecureSkipVerify: insecure} //nolint:gosec // opt-in via --insecure
	if caCert != "" {
		pem, err := os.ReadFile(caCert)
		if err != nil {
			return nil, fmt.Errorf("papurika: reading ca_cert %s: %w", caCert, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("papurika: ca_cert %s: no certificates parsed", caCert)
		}
		tlsCfg.RootCAs = pool
	}
	return &http.Client{
		// A generous transport-level safety net. The authoritative wall-clock bound
		// is the caller's context (see async.md §B); we never rely on this Timeout
		// to cancel a long async gather.
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig:       tlsCfg,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
			ResponseHeaderTimeout: 0, // unbounded; ctx governs
		},
	}, nil
}

// httpResult is a completed HTTP exchange.
type httpResult struct {
	status      int
	contentType string
	body        []byte
	module      Module
	server      string // raw Server header, e.g. "CherryPy/18.10.0"
}

// retryClass says how aggressively a request may be re-sent.
//
// The useful axis is not "is this request idempotent" but "did this request
// provably never execute". Salt has no idempotency key: a submit that actually
// landed and then failed on the way back produces a running job, and re-sending
// it starts a second one — a second execution, under a second jid that the first
// caller never learns. So a command POST may only be retried on failures that
// rule that out.
type retryClass int

const (
	// retryUnexecutedOnly re-sends only when the request demonstrably never
	// reached salt. The default for command POSTs.
	retryUnexecutedOnly retryClass = iota
	// retryTransient re-sends on any transient failure. For requests that are
	// idempotent by construction (GETs, /login) or that the caller has declared
	// safe to repeat (WithResendOnUnknown).
	retryTransient
)

// provablyUnexecutedStatus reports whether a status proves salt never acted on
// the request, so no job can exist.
//
// Only 429 qualifies, and it qualifies for a specific reason: salt-api never
// emits one (there is no 429 anywhere in salt/netapi), so a 429 can only have
// come from an intermediary that declined to forward the request.
//
// 503 is deliberately absent, which is not obvious. salt-api raises 503 for both
// SaltDaemonNotRunning *and* SaltReqTimeoutError (rest_cherrypy/app.py). The
// first is safe — nothing was running to receive the request — but the second
// means a master request call did not answer within its timeout, which says
// nothing about whether the master received it and published the job anyway.
// Both arrive as a bare 503, so a congested master is indistinguishable from an
// absent one, and the pair has to be treated as ambiguous.
//
// 502 and 504 are ambiguous for the same reason, 504 emphatically so: salt-api
// raises it from SaltClientTimeout, which is thrown *after* the job was sent and
// the gather timed out. The job is running.
func provablyUnexecutedStatus(status int) bool {
	return status == http.StatusTooManyRequests
}

// requestNeverSent reports whether a transport error happened before any bytes
// could have reached the server, which makes re-sending safe.
//
// Only failures of connection establishment qualify. Anything that can happen
// after the request was written — a read timeout, a reset mid-response, EOF —
// is ambiguous and must not be re-sent, because the master may be executing the
// job already.
func requestNeverSent(err error) bool {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	// The classic case: the master is restarting, so nothing is listening yet.
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH)
}

// mayRetry decides whether a failed attempt can be re-sent under class.
// Exactly one of res / err is meaningful: res for a completed-but-failing
// exchange, err for one that never completed.
func mayRetry(class retryClass, res *httpResult, err error) bool {
	if class == retryTransient {
		return true
	}
	if res != nil {
		return provablyUnexecutedStatus(res.status)
	}
	return requestNeverSent(err)
}

// doRequest performs one HTTP request, re-sending failures that class permits.
// It does not interpret salt-level semantics — that is classify()'s job.
func (c *Client) doRequest(ctx context.Context, method, path string, body []byte, token string, class retryClass) (*httpResult, error) {
	policy := c.retry.normalized()
	var lastErr error
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		res, err := c.doOnce(ctx, method, path, body, token)
		if err == nil && !isRetryableStatus(res.status) {
			return res, nil
		}
		if err == nil {
			lastErr = apiError(ErrTransport, res.status, res.contentType, string(res.body), res.module)
		} else {
			// Keep the context error reachable. The CLI maps a deadline to exit
			// 124 and a cancel to 130 off errors.Is; collapsing both into a bare
			// ErrTransport (as this once did) reported "transport error" and exit
			// 69 for a timeout the caller asked for.
			if ce := ctx.Err(); ce != nil {
				return nil, causedError(ErrTransport, ce, 0, "", "", ModuleUnknown)
			}
			lastErr = causedError(ErrTransport, err, 0, "", "", ModuleUnknown)
		}
		if attempt == policy.MaxAttempts || !mayRetry(class, res, err) {
			break
		}
		// Honor Retry-After on 429/503 if present, else backoff with jitter.
		wait := backoff(policy, attempt)
		if err == nil {
			if ra := retryAfter(res); ra > 0 {
				wait = ra
			}
		}
		c.log.Debug("retrying request", "method", method, "path", path, "attempt", attempt, "wait", wait)
		select {
		case <-ctx.Done():
			return nil, causedError(ErrTransport, ctx.Err(), 0, "", "", ModuleUnknown)
		case <-time.After(wait):
		}
	}
	return nil, lastErr
}

func (c *Client) doOnce(ctx context.Context, method, path string, body []byte, token string) (*httpResult, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Requested-With", "XMLHttpRequest") // CSRF convention; avoids cookie-only auth
	if token != "" {
		req.Header.Set("X-Auth-Token", token)
	}

	c.log.Debug("http request", "method", method, "path", path)
	resp, err := c.httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	c.log.Debug("http response", "method", method, "path", path, "status", resp.StatusCode)
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &httpResult{
		status:      resp.StatusCode,
		contentType: resp.Header.Get("Content-Type"),
		body:        b,
		module:      detectModule(resp.Header.Get("Server"), resp.Header.Get("X-Salt-Version")),
		server:      resp.Header.Get("Server"),
	}, nil
}

// classify maps an HTTP result + body to a request-level error (or nil on
// success). It inspects status AND body and never assumes JSON on errors. A 200
// can still be a failure (tornado authz / malformed) — those body strings are
// detected here. See library.md §C.
func classify(r *httpResult) error {
	switch r.status {
	case http.StatusOK, http.StatusAccepted, http.StatusCreated:
		// HTTP 200 != success. Scan for the known tornado "fake 200" failures.
		if k := scanBodyError(r.body); k != nil {
			return apiError(k, r.status, r.contentType, string(r.body), r.module)
		}
		return nil
	case http.StatusUnauthorized:
		// Distinguish authz denial (don't retry) from authn failure (re-auth).
		//
		// Two markers mean "authenticated, not permitted". A refused publish
		// says "Authorization error occurred". A refused runner or wheel call
		// -- which is what GET /jobs is, for a user without @jobs -- says
		// 'Authentication failure of type "token" occurred for user <name>.':
		// worded as authentication, but salt only emits it from its
		// runner_check / wheel_check, AFTER the token authenticated
		// (salt/master.py). An invalid or expired token says the same words
		// WITHOUT "for user" (salt/auth/__init__.py), or cherrypy's "No
		// permission" -- and only those are worth a re-login. Verified on
		// 3008.3, research/salt-test-cherrypy/out/28c, 28e.
		if bodyContains(r.body, "Authorization error occurred") || bodyContains(r.body, "occurred for user") {
			return apiError(ErrAuthDenied, r.status, r.contentType, string(r.body), r.module)
		}
		return apiError(ErrAuthFailure, r.status, r.contentType, string(r.body), r.module)
	case http.StatusBadRequest:
		return apiError(ErrMalformed, r.status, r.contentType, string(r.body), r.module)
	case http.StatusNotFound:
		return apiError(ErrNotFound, r.status, r.contentType, string(r.body), r.module)
	case http.StatusNotAcceptable, http.StatusRequestEntityTooLarge:
		return apiError(ErrMalformed, r.status, r.contentType, string(r.body), r.module)
	case http.StatusInternalServerError:
		// cherrypy also answers a malformed lowstate with a 500, with the same
		// opaque body — but papurika validates the lowstate before sending, so
		// a 500 reaching here is the server's fault. See ErrServerError.
		return apiError(ErrServerError, r.status, r.contentType, string(r.body), r.module)
	case http.StatusNotImplemented:
		return apiError(ErrMalformed, r.status, r.contentType, string(r.body), r.module)
	default:
		return apiError(ErrTransport, r.status, r.contentType, string(r.body), r.module)
	}
}

// scanBodyError detects tornado's "fake 200" failures: authz denial and
// malformed-request exceptions surface as a 200 with a marker string in the
// return array. Returns nil if none.
func scanBodyError(body []byte) error {
	switch {
	case bodyContains(body, "Failed to authenticate"):
		return ErrAuthDenied
	case bodyContains(body, "Unexpected exception while handling request"):
		return ErrMalformed
	default:
		return nil
	}
}

func bodyContains(body []byte, s string) bool { return bytes.Contains(body, []byte(s)) }

func detectModule(server, saltVersion string) Module {
	switch {
	case strings.Contains(server, "CherryPy"):
		return ModuleCherryPy
	case strings.Contains(server, "TornadoServer"):
		return ModuleTornado
	default:
		return ModuleUnknown
	}
}

func isRetryableStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func retryAfter(r *httpResult) time.Duration {
	// httpResult does not carry headers; Retry-After handling is best-effort and
	// currently a no-op placeholder (backoff covers the common case). Kept as a
	// seam for when we thread response headers through.
	return 0
}

func backoff(p RetryPolicy, attempt int) time.Duration {
	d := p.BaseBackoff << (attempt - 1)
	if d > p.MaxBackoff {
		d = p.MaxBackoff
	}
	// full jitter
	return time.Duration(rand.Int64N(int64(d) + 1))
}

// asAPIError extracts an *APIError if present.
// deniedDespiteFreshToken reclassifies an authentication failure that came back
// for a token minted moments ago. A fresh token cannot have expired, so the
// refusal is about permission, whatever words it uses: report it as
// ErrAuthDenied so nothing re-logs-in in a loop. This is the backstop for salt
// versions whose 401 body lacks the markers classify knows.
func deniedDespiteFreshToken(err error) error {
	ae, ok := asAPIError(err)
	if !ok || ae.Kind != ErrAuthFailure {
		return err
	}
	d := *ae
	d.Kind = ErrAuthDenied
	return &d
}

func asAPIError(err error) (*APIError, bool) {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae, true
	}
	return nil, false
}

// parseExpire converts salt's float seconds-since-epoch to a time.Time.
func parseExpire(sec float64) time.Time {
	if sec <= 0 {
		return time.Now().Add(time.Hour) // conservative default
	}
	whole, frac := int64(sec), sec-float64(int64(sec))
	return time.Unix(whole, int64(frac*1e9))
}
