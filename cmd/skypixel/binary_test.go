package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
)

// fakeInternet is a TLS server for a few host names and an HTTP proxy in
// front of it. The built binary reaches those hosts through the proxy and
// trusts the server through a test CA in SSL_CERT_FILE. The proxy refuses
// every other host, so the binary never reaches the real internet.
type fakeInternet struct {
	proxyURL string
	caFile   string

	mu      sync.Mutex
	refused []string
	conns   []net.Conn
}

func newFakeInternet(t *testing.T, handlers map[string]http.Handler) *fakeInternet {
	t.Helper()
	certificate, caPEM := testCertificates(t, slices.Sorted(maps.Keys(handlers)))
	f := &fakeInternet{caFile: filepath.Join(t.TempDir(), "ca.pem")}
	if err := os.WriteFile(f.caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
		handler, ok := handlers[host]
		if !ok {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	upstreamAddress := server.Listener.Addr().String()

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if _, ok := handlers[host]; r.Method != http.MethodConnect || !ok {
			f.mu.Lock()
			f.refused = append(f.refused, r.Method+" "+r.Host)
			f.mu.Unlock()
			http.Error(w, "this test allows no other host", http.StatusForbidden)
			return
		}
		upstream, err := net.Dial("tcp", upstreamAddress)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		client, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		f.mu.Lock()
		f.conns = append(f.conns, client, upstream)
		f.mu.Unlock()
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			client.Close()
			upstream.Close()
			return
		}
		go func() {
			_, _ = io.Copy(upstream, buffered)
			upstream.Close()
		}()
		_, _ = io.Copy(client, upstream)
		client.Close()
	}))
	t.Cleanup(func() {
		proxy.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, conn := range f.conns {
			conn.Close()
		}
	})
	f.proxyURL = proxy.URL
	return f
}

// Refused returns the proxy requests for hosts the test does not serve.
func (f *fakeInternet) Refused() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.refused)
}

// testCertificates makes a throwaway CA and a server certificate for hosts
// signed by it. It returns the server certificate and the CA in PEM form.
func testCertificates(t *testing.T, hosts []string) (tls.Certificate, []byte) {
	t.Helper()
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Skypixel test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: hosts[0]},
		DNSNames:     hosts,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	return certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}

// buildBinary builds cmd/skypixel the way the deploy does, without the
// errorinbox tag.
func buildBinary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	// Go reads SSL_CERT_FILE on Linux and the BSDs. macOS and Windows use
	// the system verifier, which would not trust the test CA.
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" || runtime.GOOS == "ios" {
		t.Skip("the binary would not trust the test CA on " + runtime.GOOS)
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command on PATH")
	}
	binary := filepath.Join(t.TempDir(), "skypixel")
	build := exec.Command(goTool, "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	return binary
}

// binaryRun is one run of the built binary against the fake internet.
type binaryRun struct {
	storage  string
	discord  *fakeDiscord
	internet *fakeInternet
	items    *countingHandler
	cmd      *exec.Cmd
	stdout   bytes.Buffer
	stderr   bytes.Buffer
}

// countingHandler serves a fixed JSON body and counts requests.
type countingHandler struct {
	body  string
	mu    sync.Mutex
	paths []string
}

func (h *countingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.paths = append(h.paths, r.Method+" "+r.URL.Path)
	h.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, h.body)
}

func (h *countingHandler) Paths() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.paths)
}

// startBinary starts the binary with the fake token, MongoDB on a closed
// port, a temporary storage folder and working folder, the item API and
// Discord behind the proxy, and the repository's subscriptions.
func startBinary(t *testing.T, binary string, discord *fakeDiscord) *binaryRun {
	t.Helper()
	discord.gatewayURL = "wss://gateway.discord.gg"
	run := &binaryRun{
		storage: t.TempDir(),
		discord: discord,
		items:   &countingHandler{body: testItems},
	}
	run.internet = newFakeInternet(t, map[string]http.Handler{
		"discord.com":        discord,
		"gateway.discord.gg": http.HandlerFunc(discord.serveGateway),
		"api.skypixel.test":  run.items,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	run.cmd = exec.CommandContext(ctx, binary)
	// An empty folder, so no .env fills in anything.
	run.cmd.Dir = t.TempDir()
	run.cmd.Env = []string{
		"SKYPIXEL_BOT_TOKEN=" + testToken,
		"SKYPIXEL_MONGODB_URI=mongodb://127.0.0.1:" + closedPort(t),
		"SKYPIXEL_STORAGE_DIR=" + run.storage,
		"SKYPIXEL_API_URL=https://api.skypixel.test",
		"SKYPIXEL_SUBSCRIPTIONS=" + subscriptionsPath(t),
		"HTTPS_PROXY=" + run.internet.proxyURL,
		"HTTP_PROXY=" + run.internet.proxyURL,
		"SSL_CERT_FILE=" + run.internet.caFile,
	}
	run.cmd.Stdout = &run.stdout
	run.cmd.Stderr = &run.stderr
	if err := run.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return run
}

// wait waits for the binary and returns its exit code.
func (r *binaryRun) wait(t *testing.T) int {
	t.Helper()
	err := r.cmd.Wait()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit) && exit.Exited():
		return exit.ExitCode()
	default:
		discordLog, _ := os.ReadFile(filepath.Join(r.storage, "disnake.log"))
		t.Fatalf("binary: %v\nstdout:\n%s\nstderr:\n%s\ndisnake.log:\n%s", err, &r.stdout, &r.stderr, discordLog)
		return -1
	}
}

// checkStartup checks what every run does before the login: the catalog
// loads from the item API and is cached, and nothing else is reached.
func (r *binaryRun) checkStartup(t *testing.T) {
	t.Helper()
	if paths := r.items.Paths(); !slices.Equal(paths, []string{"GET /hypixel/skyblock/items"}) {
		t.Fatalf("item API calls %v", paths)
	}
	cache, err := os.ReadFile(filepath.Join(r.storage, "items.json"))
	if err != nil || !strings.Contains(string(cache), "TEST_HELMET") {
		t.Fatalf("items.json %s, %v", cache, err)
	}
	if refused := r.internet.Refused(); len(refused) != 0 {
		t.Fatalf("the binary tried other hosts: %v", refused)
	}
	for _, name := range []string{"skypixel.db", "skypixel.log", "disnake.log"} {
		if _, err := os.Stat(filepath.Join(r.storage, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// The startup smoke test: the real binary with a rejected token gets as far
// as the Discord login, prints disnake's LoginFailure text, closes
// everything, and exits 1 without a panic.
func TestBinaryStopsCleanlyOnARejectedToken(t *testing.T) {
	binary := buildBinary(t)
	discord := newFakeDiscord(http.StatusUnauthorized, false)
	run := startBinary(t, binary, discord)
	code := run.wait(t)
	if code != 1 || run.stderr.String() != "Improper token has been passed.\n" {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, &run.stdout, &run.stderr)
	}
	run.checkStartup(t)
	if requests := discord.Requests(); !slices.Equal(requests, []string{"GET /users/@me"}) {
		t.Fatalf("Discord calls %v", requests)
	}
	if tokens := discord.Tokens(); !slices.Equal(tokens, []string{"Bot " + testToken}) {
		t.Fatalf("tokens %v", tokens)
	}
	log := readLog(t, run.storage, "skypixel.log")
	if !strings.Contains(log, "The bot has shut down.") {
		t.Fatalf("log %s", log)
	}
	noPanic(t, run.stdout.String(), run.stderr.String(), log, readLog(t, run.storage, "disnake.log"))
}

// A second binary on a storage folder that a running binary uses prints one
// line and exits 1 without touching the folder, and the first keeps running.
func TestBinaryRefusesAStorageFolderInUse(t *testing.T) {
	binary := buildBinary(t)
	discord := newFakeDiscord(http.StatusOK, false)
	first := startBinary(t, binary, discord)
	discord.waitEvent(t, "identify")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	second := exec.CommandContext(ctx, binary)
	second.Dir = first.cmd.Dir
	second.Env = first.cmd.Env
	var stdout, stderr bytes.Buffer
	second.Stdout = &stdout
	second.Stderr = &stderr
	err := second.Run()
	var exit *exec.ExitError
	want := "Another Skypixel bot is already using the storage folder " + first.storage + ". Stop it before you start this one.\n"
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || stderr.String() != want || stdout.Len() != 0 {
		t.Fatalf("second binary: %v\nstdout:\n%s\nstderr:\n%s", err, &stdout, &stderr)
	}
	if requests := discord.Requests(); !slices.Equal(requests, []string{"GET /users/@me", "GET /gateway"}) {
		t.Fatalf("Discord calls %v", requests)
	}

	if err := first.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := first.wait(t); code != 0 || first.stderr.Len() != 0 {
		t.Fatalf("first binary exit %d\nstdout:\n%s\nstderr:\n%s", code, &first.stdout, &first.stderr)
	}
	// Only the first binary loaded the catalog and logged in.
	first.checkStartup(t)
}

// SIGINT and SIGTERM stop the real binary once it is connected: it closes
// the gateway with a normal close, logs the shutdown, and exits 0, as
// Python's run returned after its signal handler closed the bot. The fake
// gateway never sends READY, so no tracker starts and nothing polls.
func TestBinaryShutsDownOnASignal(t *testing.T) {
	binary := buildBinary(t)
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			discord := newFakeDiscord(http.StatusOK, false)
			run := startBinary(t, binary, discord)
			discord.waitEvent(t, "identify")
			if err := run.cmd.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			code := run.wait(t)
			if code != 0 || run.stderr.Len() != 0 {
				t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, &run.stdout, &run.stderr)
			}
			run.checkStartup(t)
			if requests := discord.Requests(); !slices.Equal(requests, []string{"GET /users/@me", "GET /gateway"}) {
				t.Fatalf("Discord calls %v", requests)
			}
			if codes := discord.CloseCodes(); !slices.Equal(codes, []int{websocket.CloseNormalClosure}) {
				t.Fatalf("close codes %v", codes)
			}
			var identify struct {
				Token   string `json:"token"`
				Intents int    `json:"intents"`
			}
			frames := discord.Frames()
			if len(frames) == 0 || frames[0].Op != 2 || json.Unmarshal(frames[0].Data, &identify) != nil ||
				identify.Token != "Bot "+testToken || identify.Intents != int(bot.Intents) {
				t.Fatalf("identify %+v", frames)
			}
			log := readLog(t, run.storage, "skypixel.log")
			if !strings.HasSuffix(strings.TrimSpace(log), "The bot has shut down.") || strings.Contains(log, "Logged in as") {
				t.Fatalf("log %s", log)
			}
			noPanic(t, run.stdout.String(), log, readLog(t, run.storage, "disnake.log"))
		})
	}
}
