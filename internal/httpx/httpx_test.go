package httpx

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"testing"
	"time"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func noSleep(context.Context, time.Duration) error { return nil }

// curl_cffi's timeout=(10, 30) allows connect plus read, 40 s in all. A
// response slower than the read part alone must still succeed. Found in
// the phase 3 review (TestReviewSlowResponse, scaled down).
func TestTimeoutCoversConnectPlusRead(t *testing.T) {
	const connect, read = 300 * time.Millisecond, 300 * time.Millisecond
	tests := []struct {
		name    string
		delay   time.Duration
		wantErr bool
	}{
		{"slower than the read timeout alone", 450 * time.Millisecond, false},
		{"slower than connect plus read", 1500 * time.Millisecond, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-time.After(test.delay):
				case <-r.Context().Done():
					return
				}
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer server.Close()
			c := newClient("https://api.example.invalid", quietLogger(), connect, read)
			defer c.Close()
			_, err := c.Do(context.Background(), Request{URL: server.URL, Attempts: 1})
			if (err != nil) != test.wantErr {
				t.Fatalf("Do() error = %v, want error %v", err, test.wantErr)
			}
		})
	}
}

func TestNewUsesPythonTimeouts(t *testing.T) {
	c := New("https://api.example.invalid", quietLogger())
	defer c.Close()
	for _, client := range []*http.Client{c.http1, c.http2} {
		if client.Timeout != 40*time.Second {
			t.Errorf("total timeout = %s, want 40s", client.Timeout)
		}
		if got := client.Transport.(*http.Transport).TLSHandshakeTimeout; got != 10*time.Second {
			t.Errorf("TLS handshake timeout = %s, want 10s", got)
		}
	}
}

// Python accepted Retry-After only when value.isdigit() was true.
func TestParseRetryAfter(t *testing.T) {
	tests := []struct {
		value  string
		want   time.Duration
		wantOK bool
	}{
		{"5", 5 * time.Second, true},
		{"0", 0, true},
		{"007", 7 * time.Second, true},
		{"30", 30 * time.Second, true},
		{"31", MaxRetryAfter, true},
		{"99999999999999999999999", MaxRetryAfter, true},
		{"", 0, false},
		{"+5", 0, false},
		{"-1", 0, false},
		{" 5", 0, false},
		{"5 ", 0, false},
		{"5.0", 0, false},
		{"Wed, 21 Oct 2015 07:28:00 GMT", 0, false},
	}
	for _, test := range tests {
		got, ok := parseRetryAfter(test.value)
		if got != test.want || ok != test.wantOK {
			t.Errorf("parseRetryAfter(%q) = %s, %v; want %s, %v", test.value, got, ok, test.want, test.wantOK)
		}
	}
}

func TestRetryAfterWithSignIsIgnored(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "+5")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	c := New("https://api.example.invalid", quietLogger())
	defer c.Close()
	var delays []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		return nil
	}
	if _, err := c.Get(context.Background(), server.URL); err != nil {
		t.Fatal(err)
	}
	if len(delays) != 1 || delays[0] != time.Second {
		t.Fatalf("delays = %v, want [1s] (backoff only)", delays)
	}
}

// Python logs "HTTP GET <url> failed with <ExcType>: <msg>. Retrying
// attempt N." for a failed attempt that will be retried.
func TestRetryWarningMatchesPython(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.TimeKey || attr.Key == slog.LevelKey {
				return slog.Attr{}
			}
			return attr
		},
	}))
	c := New("https://api.example.invalid", logger)
	defer c.Close()
	c.sleep = noSleep
	if _, err := c.Do(context.Background(), Request{URL: "http://" + address + "/path?key=secret", Attempts: 2}); err == nil {
		t.Fatal("a request to a closed port succeeded")
	}
	pattern := regexp.MustCompile(`^msg="HTTP GET http://127\.0\.0\.1/path failed with ConnectionError: [^"]*connection refused\. Retrying attempt 2\." component=http\n$`)
	if !pattern.MatchString(out.String()) {
		t.Fatalf("unexpected warning %q", out.String())
	}
	if bytes.Contains(out.Bytes(), []byte("secret")) {
		t.Fatalf("the warning has the query string: %q", out.String())
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestErrorTypeName(t *testing.T) {
	wrap := func(err error) error { return &url.Error{Op: "Get", URL: "http://x", Err: err} }
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"timeout", wrap(timeoutError{}), "Timeout"},
		{"dns", wrap(&net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "x"}}), "DNSError"},
		{"certificate", wrap(&tls.CertificateVerificationError{Err: errors.New("bad")}), "CertificateVerifyError"},
		{"tls alert", wrap(tls.AlertError(40)), "SSLError"},
		{"tls record", wrap(tls.RecordHeaderError{Msg: "bad"}), "SSLError"},
		{"proxy", wrap(&net.OpError{Op: "proxyconnect", Err: errors.New("refused")}), "ProxyError"},
		{"refused", wrap(&net.OpError{Op: "dial", Err: errors.New("connection refused")}), "ConnectionError"},
		{"closed", wrap(io.EOF), "ConnectionError"},
		{"short body", fmt.Errorf("read response body: %w", io.ErrUnexpectedEOF), "IncompleteRead"},
		{"http2 stream", wrap(errors.New("stream error: stream ID 3; INTERNAL_ERROR")), "HTTPError"},
		{"other", wrap(errors.New("something")), "RequestException"},
	}
	for _, test := range tests {
		if got := errorTypeName(test.err); got != test.want {
			t.Errorf("%s: errorTypeName() = %q, want %q", test.name, got, test.want)
		}
	}
}

// curl_cffi without impersonation sends no User-Agent header.
func TestNoUserAgent(t *testing.T) {
	var got []string
	var present bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, present = r.Header["User-Agent"]
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	c := New("https://api.example.invalid", quietLogger())
	defer c.Close()
	if _, err := c.Get(context.Background(), server.URL); err != nil {
		t.Fatal(err)
	}
	if present {
		t.Fatalf("User-Agent = %q, want no header", got)
	}
	_, err := c.Do(context.Background(), Request{URL: server.URL, Header: http.Header{"User-Agent": {"custom"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "custom" {
		t.Fatalf("User-Agent = %q, want the caller's value", got)
	}
}
