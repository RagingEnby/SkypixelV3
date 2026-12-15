// Package httpx is the shared HTTP client. It retries failed GETs, limits
// requests in flight to the RagingEnby API, and decodes JSON into typed values.
package httpx

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// DefaultRetryStatuses are the GET statuses that trigger another attempt.
var DefaultRetryStatuses = []int{429, 500, 502, 503, 504}

const (
	// MaxRetryAfter caps how long a Retry-After header can delay a retry.
	MaxRetryAfter time.Duration = 30 * time.Second
	// APIConcurrency limits requests in flight to the RagingEnby API. The API
	// rejects requests past 200 in flight across all clients.
	APIConcurrency int = 16
	// Python's curl_cffi session used timeout=(10, 30). curl_cffi turns that
	// into a 10 s connect timeout and a 40 s limit on the whole request
	// (connect plus read), so the client here uses the same two limits.
	connectTimeout time.Duration = 10 * time.Second
	readTimeout    time.Duration = 30 * time.Second
	maxBodyBytes   int64         = 256 << 20
)

// http1Hosts reset multiplexed HTTP/2 streams behind Cloudflare, so requests
// to them use HTTP/1.1. Other hosts keep HTTP/2.
var http1Hosts = map[string]bool{"api.hypixel.net": true}

// ErrClosed is returned after Close.
var ErrClosed = errors.New("the HTTP client has shut down")

// StatusError is returned by the JSON helpers and Response.Check for a 4xx or
// 5xx response.
type StatusError struct {
	Method string
	URL    string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("HTTP %s %s returned %d", e.Method, e.URL, e.Status)
}

// IsStatus reports whether err is a StatusError with the given status.
func IsStatus(err error, status int) bool {
	var statusErr *StatusError
	return errors.As(err, &statusErr) && statusErr.Status == status
}

// Response is a fully read HTTP response.
type Response struct {
	Method string
	URL    string
	Status int
	Header http.Header
	Body   []byte
}

// Check returns a StatusError for a 4xx or 5xx response.
func (r *Response) Check() error {
	if r.Status >= 400 {
		return &StatusError{Method: r.Method, URL: SafeURL(r.URL), Status: r.Status}
	}
	return nil
}

// Request describes one call. The zero value of each option means its default.
type Request struct {
	Method string
	URL    string
	// JSONBody, when not nil, is encoded as the request body.
	JSONBody any
	Header   http.Header
	// Attempts defaults to 3 for GET and 1 for other methods.
	Attempts int
	// RetryStatuses defaults to DefaultRetryStatuses.
	RetryStatuses []int
}

// Client is safe for concurrent use. Create one with New and share it.
type Client struct {
	apiURL   string
	http2    *http.Client
	http1    *http.Client
	apiSlots chan struct{}
	closed   atomic.Bool
	logger   *slog.Logger
	// sleep is replaced in tests.
	sleep func(ctx context.Context, d time.Duration) error
}

// New returns a client. apiURL is the RagingEnby API base URL without a
// trailing slash.
func New(apiURL string, logger *slog.Logger) *Client {
	return newClient(apiURL, logger, connectTimeout, readTimeout)
}

// newClient lets tests shorten the timeouts. connect limits opening a
// connection. connect plus read limits the whole request, body included,
// like curl's TIMEOUT_MS.
func newClient(apiURL string, logger *slog.Logger, connect, read time.Duration) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		apiURL:   strings.TrimRight(apiURL, "/"),
		http2:    &http.Client{Transport: newTransport(true, connect), Timeout: connect + read},
		http1:    &http.Client{Transport: newTransport(false, connect), Timeout: connect + read},
		apiSlots: make(chan struct{}, APIConcurrency),
		logger:   logger.With("component", "http"),
		sleep:    sleepContext,
	}
}

func newTransport(allowHTTP2 bool, connect time.Duration) *http.Transport {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     allowHTTP2,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   connect,
		ExpectContinueTimeout: time.Second,
	}
	if !allowHTTP2 {
		// A non-nil empty map turns off HTTP/2 for TLS connections.
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	return transport
}

// APIURL returns the RagingEnby API base URL.
func (c *Client) APIURL() string { return c.apiURL }

// IsAPIURL reports whether rawURL points at the RagingEnby API.
func (c *Client) IsAPIURL(rawURL string) bool {
	return strings.HasPrefix(rawURL, c.apiURL+"/")
}

// Close stops new requests and closes idle connections.
func (c *Client) Close() {
	if c.closed.Swap(true) {
		return
	}
	c.http1.CloseIdleConnections()
	c.http2.CloseIdleConnections()
}

// SafeURL drops the query string and credentials so a URL can be logged.
func SafeURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "<invalid url>"
	}
	return parsed.Scheme + "://" + parsed.Hostname() + parsed.Path
}

// Do sends the request with retries. A non-2xx status is not an error here;
// call Response.Check.
func (c *Client) Do(ctx context.Context, req Request) (*Response, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	attempts := req.Attempts
	if attempts == 0 {
		attempts = 1
		if method == http.MethodGet {
			attempts = 3
		}
	}
	if attempts < 1 {
		return nil, errors.New("the request attempt count must be a positive integer")
	}
	retryStatuses := req.RetryStatuses
	if retryStatuses == nil {
		retryStatuses = DefaultRetryStatuses
	}
	var body []byte
	if req.JSONBody != nil {
		encoded, err := json.Marshal(req.JSONBody)
		if err != nil {
			return nil, fmt.Errorf("encode request body: %w", err)
		}
		body = encoded
	}
	parsed, err := url.Parse(req.URL)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	client := c.http2
	if http1Hosts[parsed.Hostname()] {
		client = c.http1
	}
	api := c.IsAPIURL(req.URL)

	for attempt := range attempts {
		delay := min(time.Duration(1<<attempt)*time.Second, 5*time.Second)
		response, err := c.send(ctx, client, api, method, req.URL, req.Header, body)
		if err != nil {
			if ctx.Err() != nil || attempt == attempts-1 {
				return nil, err
			}
			c.logger.Warn(fmt.Sprintf("HTTP %s %s failed with %s: %s. Retrying attempt %d.",
				method, SafeURL(req.URL), errorTypeName(err), errorMessage(err), attempt+2))
		} else {
			c.logger.Info(fmt.Sprintf("%s %s %d", method, SafeURL(response.URL), response.Status))
			if method != http.MethodGet || !slices.Contains(retryStatuses, response.Status) || attempt == attempts-1 {
				return response, nil
			}
			if retryAfter, ok := parseRetryAfter(response.Header.Get("Retry-After")); ok {
				delay = max(delay, retryAfter)
			}
		}
		if err := c.sleep(ctx, delay); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("the HTTP request did not complete")
}

func (c *Client) send(
	ctx context.Context, client *http.Client, api bool,
	method, rawURL string, header http.Header, body []byte,
) (*Response, error) {
	if api {
		select {
		case c.apiSlots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-c.apiSlots }()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	for key, values := range header {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}
	if body != nil && httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	// curl_cffi without impersonation sends no User-Agent. An empty value
	// tells net/http to leave the header out.
	if _, ok := httpReq.Header["User-Agent"]; !ok {
		httpReq.Header.Set("User-Agent", "")
	}
	httpResp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(httpResp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	if int64(len(data)) > maxBodyBytes {
		return nil, fmt.Errorf("read response body: %w", errBodyTooLarge)
	}
	return &Response{
		Method: method,
		URL:    httpResp.Request.URL.String(),
		Status: httpResp.StatusCode,
		Header: httpResp.Header,
		Body:   data,
	}, nil
}

// Get sends a GET with the default retry policy.
func (c *Client) Get(ctx context.Context, rawURL string) (*Response, error) {
	return c.Do(ctx, Request{Method: http.MethodGet, URL: rawURL})
}

// PostJSON sends body as JSON in a POST. POSTs are not retried by default.
func (c *Client) PostJSON(ctx context.Context, rawURL string, body any) (*Response, error) {
	return c.Do(ctx, Request{Method: http.MethodPost, URL: rawURL, JSONBody: body})
}

// GetJSON sends a GET, fails on a 4xx or 5xx status, and decodes the body into T.
func GetJSON[T any](ctx context.Context, c *Client, rawURL string) (T, error) {
	var zero T
	response, err := c.Get(ctx, rawURL)
	if err != nil {
		return zero, err
	}
	if err := response.Check(); err != nil {
		return zero, err
	}
	return DecodeJSON[T](response)
}

// DecodeJSON decodes the response body into T.
func DecodeJSON[T any](response *Response) (T, error) {
	var value T
	if err := json.Unmarshal(response.Body, &value); err != nil {
		return value, fmt.Errorf("decode %s: %w", SafeURL(response.URL), err)
	}
	return value, nil
}

var errBodyTooLarge = fmt.Errorf("the response body is larger than %d MiB", maxBodyBytes>>20)

// parseRetryAfter reads a Retry-After header the way Python's
// value.isdigit() check did: only ASCII digits, no sign or spaces. A number
// too large for an int is capped like any other large value.
func parseRetryAfter(value string) (time.Duration, bool) {
	if value == "" {
		return 0, false
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return 0, false
		}
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds > int64(MaxRetryAfter/time.Second) {
		return MaxRetryAfter, true
	}
	return time.Duration(seconds) * time.Second, true
}

// errorTypeName names err after the curl_cffi exception class Python would
// have raised for the same failure, for the retry warning. curl_cffi maps
// curl error codes to classes in requests/exceptions.py (CODE2ERROR).
func errorTypeName(err error) string {
	var netErr net.Error
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	var alertErr tls.AlertError
	var opErr *net.OpError
	switch {
	case errors.As(err, &netErr) && netErr.Timeout():
		// curl reports connect and read timeouts as code 28.
		return "Timeout"
	case errors.As(err, &dnsErr):
		return "DNSError"
	case errors.As(err, &certErr):
		return "CertificateVerifyError"
	case errors.As(err, &recordErr), errors.As(err, &alertErr):
		return "SSLError"
	case errors.As(err, &opErr) && opErr.Op == "proxyconnect":
		return "ProxyError"
	case errors.As(err, &opErr), errors.Is(err, io.EOF):
		// Refused, reset, and closed connections. curl's codes 7, 52, 55
		// and 56 all map to ConnectionError.
		return "ConnectionError"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "IncompleteRead"
	case strings.Contains(err.Error(), "stream error"):
		// net/http keeps its HTTP/2 stream error type private.
		return "HTTPError"
	}
	return "RequestException"
}

// errorMessage drops net/http's `Get "url":` prefix, which holds the full
// URL with its query string. Python's curl messages do not name the URL.
func errorMessage(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err.Error()
	}
	return err.Error()
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
