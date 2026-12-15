package minecraft

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// handshake is what the fake server read from a handshake packet.
type handshake struct {
	protocol  int32
	host      string
	port      uint16
	nextState int32
}

// fakeServer is a Server List Ping server on a loopback port. Each accepted
// connection is passed to serve with its index, counted from zero.
type fakeServer struct {
	listener net.Listener
	mu       sync.Mutex
	accepted int
	shakes   []handshake
	wg       sync.WaitGroup
}

func newFakeServer(t *testing.T, serve func(s *fakeServer, conn net.Conn, index int)) *fakeServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &fakeServer{listener: listener}
	server.wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			server.mu.Lock()
			index := server.accepted
			server.accepted++
			server.mu.Unlock()
			server.wg.Go(func() {
				defer conn.Close()
				serve(server, conn, index)
			})
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		server.wg.Wait()
	})
	return server
}

func (s *fakeServer) port() uint16 {
	return uint16(s.listener.Addr().(*net.TCPAddr).Port)
}

func (s *fakeServer) address() string {
	return s.listener.Addr().String()
}

func (s *fakeServer) connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepted
}

func (s *fakeServer) handshakes() []handshake {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]handshake(nil), s.shakes...)
}

// readHandshake reads and records one handshake packet.
func (s *fakeServer) readHandshake(reader *bufio.Reader) error {
	body, err := readPacket(reader)
	if err != nil {
		return err
	}
	packet := &packetReader{data: body}
	if id, err := readVarInt(packet); err != nil || id != 0 {
		return errors.New("not a handshake")
	}
	var shake handshake
	if shake.protocol, err = readVarInt(packet); err != nil {
		return err
	}
	host, err := packet.readString()
	if err != nil {
		return err
	}
	shake.host = string(host)
	port, err := packet.read(2)
	if err != nil {
		return err
	}
	shake.port = binary.BigEndian.Uint16(port)
	if shake.nextState, err = readVarInt(packet); err != nil {
		return err
	}
	s.mu.Lock()
	s.shakes = append(s.shakes, shake)
	s.mu.Unlock()
	return nil
}

// answer serves handshakes and requests on conn until the client closes it.
// Status requests get statusJSON, and ping requests get their token back.
func (s *fakeServer) answer(conn net.Conn, statusJSON string) {
	reader := bufio.NewReader(conn)
	for {
		if err := s.readHandshake(reader); err != nil {
			return
		}
		body, err := readPacket(reader)
		if err != nil || len(body) == 0 {
			return
		}
		switch body[0] {
		case packetStatus:
			_, _ = conn.Write(statusPacket(statusJSON))
		case packetPing:
			_, _ = conn.Write(frame(body))
		}
	}
}

// statusPacket frames a status response that carries payload.
func statusPacket(payload string) []byte {
	body := appendVarInt(nil, int32(packetStatus))
	body = appendVarInt(body, int32(len(payload)))
	body = append(body, payload...)
	return frame(body)
}

// fakeResolver answers SRV lookups from a function and counts them.
type fakeResolver struct {
	mu     sync.Mutex
	calls  []string
	lookup func(call int, name string) (string, []*net.SRV, error)
}

func (r *fakeResolver) LookupSRV(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
	r.mu.Lock()
	call := len(r.calls)
	r.calls = append(r.calls, "_"+service+"._"+proto+"."+name)
	r.mu.Unlock()
	if r.lookup == nil {
		return "", nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return r.lookup(call, name)
}

func (r *fakeResolver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// redirectDialer records each address it dials and connects to redirect[addr]
// when set.
type redirectDialer struct {
	mu       sync.Mutex
	dialed   []string
	redirect map[string]string
}

func (d *redirectDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	d.dialed = append(d.dialed, address)
	target, ok := d.redirect[address]
	d.mu.Unlock()
	if !ok {
		target = address
	}
	return (&net.Dialer{}).DialContext(ctx, network, target)
}

// testClient returns a client whose sleeps are recorded instead of waited.
func testClient(resolver SRVResolver, dialer Dialer) (*Client, *[]time.Duration) {
	var sleeps []time.Duration
	var mu sync.Mutex
	client := &Client{
		resolver: resolver,
		dialer:   dialer,
		timeout:  2 * time.Second,
		logger:   slog.New(slog.DiscardHandler),
		sleep: func(_ context.Context, d time.Duration) error {
			mu.Lock()
			sleeps = append(sleeps, d)
			mu.Unlock()
			return nil
		},
		newToken: func() int64 { return 0x0123456789abcdef },
	}
	return client, &sleeps
}

const hypixelStatus string = `{"version":{"name":"Requires MC 1.8 / 1.21","protocol":47},` +
	`"players":{"max":200000,"online":31415,"sample":[{"name":"Player","id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"}]},` +
	`"description":"  §aHypixel Network  §c[1.8-1.21]\n  §6§lSKYBLOCK UPDATE  ",` +
	`"favicon":"data:image/png;base64,AAAA","enforcesSecureChat":true}`

func TestGetStatusReadsAFakeServer(t *testing.T) {
	server := newFakeServer(t, func(s *fakeServer, conn net.Conn, _ int) { s.answer(conn, hypixelStatus) })
	resolver := &fakeResolver{}
	client, sleeps := testClient(resolver, &net.Dialer{})

	status, err := client.GetStatus(t.Context(), server.address())
	if err != nil {
		t.Fatal(err)
	}
	if resolver.count() != 0 {
		t.Errorf("an address with a port looked up SRV records %d times", resolver.count())
	}
	if len(*sleeps) != 0 {
		t.Errorf("slept %v", *sleeps)
	}
	if status.Version != (Version{Name: "Requires MC 1.8 / 1.21", Protocol: 47}) {
		t.Errorf("version = %+v", status.Version)
	}
	if status.Players.Online != 31415 || status.Players.Max != 200000 {
		t.Errorf("players = %+v", status.Players)
	}
	if len(status.Players.Sample) != 1 || status.Players.Sample[0] !=
		(Player{Name: "Player", ID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"}) {
		t.Errorf("sample = %+v", status.Players.Sample)
	}
	wantDescription := "  §aHypixel Network  §c[1.8-1.21]\n  §6§lSKYBLOCK UPDATE  "
	if status.Description() != wantDescription {
		t.Errorf("description = %q, want %q", status.Description(), wantDescription)
	}
	if string(status.MOTD.Raw) != `"  §aHypixel Network  §c[1.8-1.21]\n  §6§lSKYBLOCK UPDATE  "` {
		t.Errorf("raw motd = %s", status.MOTD.Raw)
	}
	if string(status.Raw) != hypixelStatus {
		t.Errorf("raw = %s", status.Raw)
	}
	if status.Icon == nil || *status.Icon != "data:image/png;base64,AAAA" {
		t.Errorf("icon = %v", status.Icon)
	}
	if status.EnforcesSecureChat == nil || !*status.EnforcesSecureChat {
		t.Errorf("enforcesSecureChat = %v", status.EnforcesSecureChat)
	}
	if status.Latency <= 0 || status.LatencyMS() <= 0 {
		t.Errorf("latency = %v", status.Latency)
	}
	shakes := server.handshakes()
	want := handshake{protocol: protocolVersion, host: "127.0.0.1", port: server.port(), nextState: nextStateStatus}
	if len(shakes) != 1 || shakes[0] != want {
		t.Errorf("handshakes = %+v, want [%+v]", shakes, want)
	}
}

func TestStatusWithoutOptionalFields(t *testing.T) {
	payload := `{"version":{"name":"1.21","protocol":767},"players":{"max":500,"online":0}}`
	server := newFakeServer(t, func(s *fakeServer, conn net.Conn, _ int) { s.answer(conn, payload) })
	client, _ := testClient(&fakeResolver{}, &net.Dialer{})
	status, err := client.GetStatus(t.Context(), server.address())
	if err != nil {
		t.Fatal(err)
	}
	if status.Players.Sample != nil || status.Icon != nil || status.EnforcesSecureChat != nil {
		t.Errorf("optional fields = %+v", status)
	}
	if status.Description() != "" || status.MOTD.Raw != nil {
		t.Errorf("motd = %+v", status.MOTD)
	}
}

func TestSRVRecordNamesTheServer(t *testing.T) {
	server := newFakeServer(t, func(s *fakeServer, conn net.Conn, _ int) { s.answer(conn, hypixelStatus) })
	resolver := &fakeResolver{lookup: func(int, string) (string, []*net.SRV, error) {
		return "", []*net.SRV{{Target: "127.0.0.1.", Port: server.port()}}, nil
	}}
	client, _ := testClient(resolver, &net.Dialer{})
	if _, err := client.GetStatus(t.Context(), "MC.Example.net"); err != nil {
		t.Fatal(err)
	}
	if resolver.calls[0] != "_minecraft._tcp.mc.example.net" {
		t.Errorf("SRV lookup = %q", resolver.calls[0])
	}
	shakes := server.handshakes()
	if len(shakes) != 1 || shakes[0].host != "127.0.0.1" || shakes[0].port != server.port() {
		t.Errorf("handshakes = %+v", shakes)
	}
}

func TestMissingSRVRecordUsesTheDefaultPort(t *testing.T) {
	server := newFakeServer(t, func(s *fakeServer, conn net.Conn, _ int) { s.answer(conn, hypixelStatus) })
	dialer := &redirectDialer{redirect: map[string]string{"mc.example.net:25565": server.address()}}
	client, _ := testClient(&fakeResolver{}, dialer)
	if _, err := client.GetStatus(t.Context(), "mc.example.net"); err != nil {
		t.Fatal(err)
	}
	if len(dialer.dialed) != 1 || dialer.dialed[0] != "mc.example.net:25565" {
		t.Errorf("dialed %v", dialer.dialed)
	}
	shakes := server.handshakes()
	if len(shakes) != 1 || shakes[0].host != "mc.example.net" || shakes[0].port != DefaultPort {
		t.Errorf("handshakes = %+v", shakes)
	}
}

// Python: test_motd_lookup_retries_transient_dns_and_socket_errors. The first
// attempt fails in DNS, the second gets no answer, and the third succeeds.
func TestGetStatusRetriesTransientDNSAndSocketErrors(t *testing.T) {
	server := newFakeServer(t, func(s *fakeServer, conn net.Conn, index int) {
		if index == 0 {
			// Read the handshake and request, then hang up without an answer.
			_, _ = io.Copy(io.Discard, io.LimitReader(conn, 1))
			return
		}
		s.answer(conn, `{"version":{"name":"1.8","protocol":47},"players":{"max":1,"online":0},`+
			`"description":"  Line 1  \n  Line 2  "}`)
	})
	resolver := &fakeResolver{lookup: func(call int, name string) (string, []*net.SRV, error) {
		if call == 0 {
			return "", nil, &net.DNSError{Err: "i/o timeout", Name: name, IsTimeout: true}
		}
		return "", []*net.SRV{{Target: "127.0.0.1", Port: server.port()}}, nil
	}}
	client, sleeps := testClient(resolver, &net.Dialer{})

	status, err := client.GetStatus(t.Context(), "mc.hypixel.net")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for line := range strings.SplitSeq(status.Description(), "\n") {
		lines = append(lines, strings.TrimSpace(line))
	}
	if strings.Join(lines, "|") != "Line 1|Line 2" {
		t.Errorf("lines = %q", lines)
	}
	if resolver.count() != 3 {
		t.Errorf("lookups = %d, want 3", resolver.count())
	}
	if want := []time.Duration{time.Second, 2 * time.Second}; !equalDurations(*sleeps, want) {
		t.Errorf("sleeps = %v, want %v", *sleeps, want)
	}
}

// Python: test_motd_lookup_raises_after_exhausting_retries.
func TestGetStatusFailsAfterExhaustingRetries(t *testing.T) {
	dnsError := &net.DNSError{Err: "i/o timeout", Name: "mc.hypixel.net", IsTimeout: true}
	resolver := &fakeResolver{lookup: func(int, string) (string, []*net.SRV, error) {
		return "", nil, dnsError
	}}
	client, sleeps := testClient(resolver, &net.Dialer{})
	_, err := client.GetStatus(t.Context(), "mc.hypixel.net")
	if !IsLookupError(err) || !errors.Is(err, dnsError) {
		t.Fatalf("err = %v, want a LookupError wrapping the DNS error", err)
	}
	if resolver.count() != StatusAttempts {
		t.Errorf("lookups = %d, want %d", resolver.count(), StatusAttempts)
	}
	if want := []time.Duration{time.Second, 2 * time.Second}; !equalDurations(*sleeps, want) {
		t.Errorf("sleeps = %v, want %v", *sleeps, want)
	}
}

func TestRetryDelayIsCappedAtFiveSeconds(t *testing.T) {
	resolver := &fakeResolver{lookup: func(_ int, name string) (string, []*net.SRV, error) {
		return "", nil, &net.DNSError{Err: "server misbehaving", Name: name, IsTemporary: true}
	}}
	client, sleeps := testClient(resolver, &net.Dialer{})
	if _, err := client.GetStatusAttempts(t.Context(), "mc.hypixel.net", 6); !IsLookupError(err) {
		t.Fatalf("err = %v", err)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	if !equalDurations(*sleeps, want) {
		t.Errorf("sleeps = %v, want %v", *sleeps, want)
	}
}

func TestInvalidAttemptCountDoesNotLookUp(t *testing.T) {
	resolver := &fakeResolver{}
	client, _ := testClient(resolver, &net.Dialer{})
	for _, attempts := range []int{0, -1} {
		if _, err := client.GetStatusAttempts(t.Context(), "mc.hypixel.net", attempts); !errors.Is(err, ErrAttempts) {
			t.Errorf("attempts %d: err = %v", attempts, err)
		}
	}
	if resolver.count() != 0 {
		t.Errorf("lookups = %d", resolver.count())
	}
}

func TestInvalidAddressIsNotRetried(t *testing.T) {
	resolver := &fakeResolver{}
	client, sleeps := testClient(resolver, &net.Dialer{})
	for _, address := range []string{"", ":25565", "host:port", "host:70000", "[::1"} {
		_, err := client.GetStatus(t.Context(), address)
		var addressError *AddressError
		if !errors.As(err, &addressError) {
			t.Errorf("%q: err = %v, want an AddressError", address, err)
		}
	}
	if resolver.count() != 0 || len(*sleeps) != 0 {
		t.Errorf("lookups = %d, sleeps = %v", resolver.count(), *sleeps)
	}
}

func TestParseAddress(t *testing.T) {
	tests := []struct {
		address string
		host    string
		port    uint16
		hasPort bool
	}{
		{"mc.hypixel.net", "mc.hypixel.net", 0, false},
		{"MC.Hypixel.NET", "mc.hypixel.net", 0, false},
		{"alpha.hypixel.net:25566", "alpha.hypixel.net", 25566, true},
		{"127.0.0.1:0", "127.0.0.1", 0, true},
		{"host:", "host", 0, false},
		{"[::1]:25565", "::1", 25565, true},
		{"[::1]", "::1", 0, false},
		{"user@host:1", "host", 1, true},
		{"host/path", "host", 0, false},
	}
	for _, test := range tests {
		host, port, hasPort, err := parseAddress(test.address)
		if err != nil || host != test.host || port != test.port || hasPort != test.hasPort {
			t.Errorf("parseAddress(%q) = %q, %d, %v, %v", test.address, host, port, hasPort, err)
		}
	}
}

// A status JSON whose shape mcstatus cannot read raised TypeError or
// ValueError in Python. mcstatus repeats the request on the same connection
// three times, and get_status does not retry.
func TestMalformedStatusIsNotRetried(t *testing.T) {
	payload := `{"version":{"name":"1.8","protocol":47},"players":{"max":1,"online":0},"description":5}`
	server := newFakeServer(t, func(s *fakeServer, conn net.Conn, _ int) { s.answer(conn, payload) })
	client, sleeps := testClient(&fakeResolver{}, &net.Dialer{})
	_, err := client.GetStatus(t.Context(), server.address())
	var malformedStatus *MalformedStatusError
	if !errors.As(err, &malformedStatus) || IsLookupError(err) {
		t.Fatalf("err = %v, want a MalformedStatusError", err)
	}
	if server.connections() != 1 || len(server.handshakes()) != exchangeTries {
		t.Errorf("connections = %d, handshakes = %d", server.connections(), len(server.handshakes()))
	}
	if len(*sleeps) != 0 {
		t.Errorf("sleeps = %v", *sleeps)
	}
}

// Answers that break the protocol were OSError in mcstatus, so they are
// LookupErrors and GetStatus retries them.
func TestBrokenAnswersAreLookupErrors(t *testing.T) {
	tests := []struct {
		name   string
		packet []byte
	}{
		{"wrong packet id", frame(append([]byte{5}, statusPacket("{}")[2:]...))},
		{"invalid JSON", statusPacket("{not json")},
		{"invalid UTF-8", statusPacket("\xff\xfe")},
		{"missing players", statusPacket(`{"version":{"name":"1","protocol":1}}`)},
		{"missing version", statusPacket(`{"players":{"max":1,"online":1}}`)},
		{"missing online", statusPacket(`{"version":{"name":"1","protocol":1},"players":{"max":1}}`)},
		{"missing sample name", statusPacket(`{"version":{"name":"1","protocol":1},` +
			`"players":{"max":1,"online":1,"sample":[{"id":"x"}]}}`)},
		{"negative length", []byte{0xff, 0xff, 0xff, 0xff, 0x0f}},
		{"too long varint", []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0x01}},
		{"short body", []byte{10, 0, 1}},
		{"huge packet", appendVarInt(nil, int32(maxPacketBytes+1))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newFakeServer(t, func(s *fakeServer, conn net.Conn, _ int) {
				reader := bufio.NewReader(conn)
				for {
					if err := s.readHandshake(reader); err != nil {
						return
					}
					if _, err := readPacket(reader); err != nil {
						return
					}
					if _, err := conn.Write(test.packet); err != nil {
						return
					}
					if test.packet[0] != 0xff && len(test.packet) < 6 {
						// A short packet leaves the client waiting, so hang up.
						return
					}
				}
			})
			client, sleeps := testClient(&fakeResolver{}, &net.Dialer{})
			client.timeout = 200 * time.Millisecond
			_, err := client.GetStatusAttempts(t.Context(), server.address(), 2)
			if !IsLookupError(err) {
				t.Fatalf("err = %v, want a LookupError", err)
			}
			if len(*sleeps) != 1 || server.connections() != 2 {
				t.Errorf("sleeps = %v, connections = %d", *sleeps, server.connections())
			}
		})
	}
}

func TestWrongTypedFieldsAreKeptAsZeroValues(t *testing.T) {
	payload := `{"version":{"name":18,"protocol":"47"},"players":{"max":1.5,"online":null,` +
		`"sample":[{"name":1,"id":"x"}]},"description":"x"}`
	status, err := parseStatus([]byte(payload), 0)
	if err != nil {
		t.Fatal(err)
	}
	if status.Version != (Version{}) || status.Players.Max != 0 || status.Players.Online != 0 {
		t.Errorf("status = %+v", status)
	}
	if len(status.Players.Sample) != 1 || status.Players.Sample[0] != (Player{ID: "x"}) {
		t.Errorf("sample = %+v", status.Players.Sample)
	}
	if string(status.Raw) != payload {
		t.Errorf("raw = %s", status.Raw)
	}
}

func TestSilentServerTimesOut(t *testing.T) {
	// The server reads until the client hangs up and never answers.
	server := newFakeServer(t, func(_ *fakeServer, conn net.Conn, _ int) { _, _ = io.Copy(io.Discard, conn) })
	client, _ := testClient(&fakeResolver{}, &net.Dialer{})
	client.timeout = 50 * time.Millisecond
	start := time.Now()
	_, err := client.GetStatusAttempts(t.Context(), server.address(), 1)
	if !IsLookupError(err) || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("err = %v, want a LookupError for a timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v", elapsed)
	}
}

func TestCancelledContextStopsTheLookup(t *testing.T) {
	// The server reads until the client hangs up and never answers.
	server := newFakeServer(t, func(_ *fakeServer, conn net.Conn, _ int) { _, _ = io.Copy(io.Discard, conn) })
	client, sleeps := testClient(&fakeResolver{}, &net.Dialer{})
	client.timeout = time.Minute
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := client.GetStatus(ctx, server.address())
	if !errors.Is(err, context.DeadlineExceeded) || IsLookupError(err) {
		t.Fatalf("err = %v, want the context error", err)
	}
	if len(*sleeps) != 0 {
		t.Errorf("sleeps = %v", *sleeps)
	}
}

func TestPing(t *testing.T) {
	server := newFakeServer(t, func(s *fakeServer, conn net.Conn, _ int) { s.answer(conn, hypixelStatus) })
	client, _ := testClient(&fakeResolver{}, &net.Dialer{})
	latency, err := client.Ping(t.Context(), server.address())
	if err != nil {
		t.Fatal(err)
	}
	if latency <= 0 {
		t.Errorf("latency = %v", latency)
	}
}

func TestPingRejectsAMangledToken(t *testing.T) {
	server := newFakeServer(t, func(s *fakeServer, conn net.Conn, _ int) {
		reader := bufio.NewReader(conn)
		for s.readHandshake(reader) == nil {
			if _, err := readPacket(reader); err != nil {
				return
			}
			_, _ = conn.Write(pingPacket(7))
		}
	})
	client, _ := testClient(&fakeResolver{}, &net.Dialer{})
	_, err := client.Ping(t.Context(), server.address())
	if !IsLookupError(err) || !strings.Contains(err.Error(), "mangled ping response") {
		t.Fatalf("err = %v", err)
	}
}

func TestVarInt(t *testing.T) {
	tests := []struct {
		value   int32
		encoded []byte
	}{
		{0, []byte{0x00}},
		{1, []byte{0x01}},
		{127, []byte{0x7f}},
		{128, []byte{0x80, 0x01}},
		{255, []byte{0xff, 0x01}},
		{25565, []byte{0xdd, 0xc7, 0x01}},
		{2097151, []byte{0xff, 0xff, 0x7f}},
		{2147483647, []byte{0xff, 0xff, 0xff, 0xff, 0x07}},
		{-1, []byte{0xff, 0xff, 0xff, 0xff, 0x0f}},
		{-2147483648, []byte{0x80, 0x80, 0x80, 0x80, 0x08}},
	}
	for _, test := range tests {
		if got := appendVarInt(nil, test.value); !bytes.Equal(got, test.encoded) {
			t.Errorf("appendVarInt(%d) = % x, want % x", test.value, got, test.encoded)
		}
		got, err := readVarInt(bytes.NewReader(test.encoded))
		if err != nil || got != test.value {
			t.Errorf("readVarInt(% x) = %d, %v", test.encoded, got, err)
		}
	}
	for _, encoded := range [][]byte{{0xff, 0xff, 0xff, 0xff, 0x1f}, {0x80, 0x80, 0x80, 0x80, 0x80, 0x01}} {
		if _, err := readVarInt(bytes.NewReader(encoded)); err == nil {
			t.Errorf("readVarInt(% x) accepted a value outside 32 bits", encoded)
		}
	}
}

func TestHandshakePacket(t *testing.T) {
	packet, err := handshakePacket("localhost", 25565)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{15, 0, 47, 9, 'l', 'o', 'c', 'a', 'l', 'h', 'o', 's', 't', 0x63, 0xdd, 1}
	if !bytes.Equal(packet, want) {
		t.Errorf("handshake = % x, want % x", packet, want)
	}
	if _, err := handshakePacket(strings.Repeat("a", maxStringChars+1), 1); err == nil {
		t.Error("a host longer than the string limit was accepted")
	}
	if got, want := statusRequestPacket(), []byte{1, 0}; !bytes.Equal(got, want) {
		t.Errorf("status request = % x", got)
	}
	if got, want := pingPacket(1), []byte{9, 1, 0, 0, 0, 0, 0, 0, 0, 1}; !bytes.Equal(got, want) {
		t.Errorf("ping = % x", got)
	}
}

// The expected values come from mcstatus 14.0.0: Motd.parse(raw).to_minecraft()
// and to_plain().
func TestMOTDMatchesMcstatus(t *testing.T) {
	tests := []struct {
		raw       string
		minecraft string
		plain     string
	}{
		{`"§aHypixel Network §c[1.8-1.21]\n§6§lSKYBLOCK §e§lUPDATE"`,
			"§aHypixel Network §c[1.8-1.21]\n§6§lSKYBLOCK §e§lUPDATE", "Hypixel Network [1.8-1.21]\nSKYBLOCK UPDATE"},
		{`"&0Hello &oWorld"`, "§0Hello §oWorld", "Hello World"},
		{`"plain text"`, "plain text", "plain text"},
		{`""`, "", ""},
		{`"§zBad code and & more"`, "§zBad code and & more", "Bad code and & more"},
		{`"a|b |c §İx ı"`, "a|b |c §i̇x ı", "a|b |c x ı"},
		{`{"text": "Hi", "color": "gold", "bold": true}`, "§6§lHi§r", "Hi"},
		{`{"text": "", "extra": [{"text": "A", "color": "red", "bold": true}, "B", {"text": "C", "bold": false}]}`,
			"§r§c§lA§rBC§r", "ABC"},
		{`[{"text": "one", "color": "aqua"}, " two"]`, "§r§bone§r two", "one two"},
		{`{"text": "x", "color": "reset", "italic": true}`, "§r§ox§r", "x"},
		{`{"text": "x", "color": "#FFAA00"}`, "x§r", "x"},
		{`{"text": "x", "color": "#fa0"}`, "x§r", "x"},
		{`{"translate": "multiplayer.status", "color": "green"}`, "§a§r", ""},
		{`{"text": "a", "underlined": 1, "strikethrough": 0, "obfuscated": "x"}`, "§n§m§ka§r", "a"},
		{`{"text": "top", "bold": true, "extra": [{"text": "child", "bold": false}, {"text": "kid", "italic": true}]}`,
			"§ltop§rchild§r§l§okid§r", "topchildkid"},
		{`{"extra": "ab"}`, "§rab", "ab"},
		{`{"extra": {"k1": 1, "k2": 2}}`, "§rk1k2", "k1k2"},
		{`{"text": "§aIn §ltext", "color": "dark_purple"}`, "§5§aIn §ltext§r", "In text"},
		{`{"text": "  Line 1  \n  Line 2  "}`, "  Line 1  \n  Line 2  §r", "  Line 1  \n  Line 2  "},
		// mcstatus reads text that starts with an ampersand or a section sign
		// as a code, so it comes out lowercased behind one section sign.
		{`"§aHypixel Network §c[1.8-1.21]\n§6§lSKYBLOCK §7& §dNEW"`,
			"§aHypixel Network §c[1.8-1.21]\n§6§lSKYBLOCK §7§ §dNEW", "Hypixel Network [1.8-1.21]\nSKYBLOCK NEW"},
		{`"§7& More Text"`, "§7§ more text", ""},
		{`"&& double §§a x"`, "§ double §§a x", " x"},
		{`"Tom & Jerry"`, "Tom & Jerry", "Tom & Jerry"},
		{`"§"`, "§", ""},
		{`"&"`, "§", ""},
		{`"& "`, "§ ", ""},
		{`"end§"`, "end§", "end§"},
		{`"end&"`, "end&", "end&"},
		{`"§AUPPER §Z §g §x"`, "§aUPPER §z §g §x", "UPPER   "},
		{`"|a pipe |Z"`, "|a pipe |Z", "|a pipe |Z"},
		{`"§ı §İ §ſ §K &K"`, "§ı §i̇ §ſ §k §k", "    "},
		{`"§7& ΟΔΟΣ ΣΑΣ İstanbul"`, "§7§ οδος σας i̇stanbul", ""},
		{`"§7&ΑΣ. ΣΤΟ Σ"`, "§7§ας. στο σ", ""},
		// Only a JSON false turns a style off. Any other value turns it on.
		{`{"text":"A","bold":false}`, "A§r", "A"},
		{`{"text":"A","bold":"false"}`, "§lA§r", "A"},
		{`{"text":"A","bold":null}`, "A§r", "A"},
		{`{"text":"A","reset":true}`, "§rA§r", "A"},
		{`{"text":"A","reset":false}`, "A§r", "A"},
		// Children inherit styles, also styles written as codes in the text,
		// but not the color.
		{`{"text":"A","bold":true,"extra":[{"text":"B"},{"text":"C","bold":false},"D",{"text":"E","italic":true,"extra":["F",{"text":"G","italic":false}]}]}`,
			"§lA§r§lB§rC§r§lD§l§oE§r§l§oF§lG§r", "ABCDEFG"},
		{`{"text":"§lA","extra":["B",{"text":"C"}]}`, "§lA§r§lB§lC§r", "ABC"},
		{`{"text":"A","color":"gold","extra":[{"text":"B"}]}`, "§6A§rB§r", "AB"},
		{`{"text":"A","bold":true,"extra":{"k1":1,"k2":2}}`, "§lA§r§lk1§lk2", "Ak1k2"},
		{`{"text":"A","bold":true,"extra":[{"text":"B","bold":true,"extra":[{"text":"C","bold":false}]}]}`,
			"§lA§r§l§lB§r§lC§r", "ABC"},
		{`{"text":"&cAmp","extra":["&lx"]}`, "§cAmp§r§lx", "Ampx"},
		{`{"text":"Hi","color":"whıte"}`, "§fHi§r", "Hi"},
		{`{"text":"Hi","color":"#+f0000"}`, "Hi§r", "Hi"},
		{`{"text":"Hi","color":"#-00000"}`, "Hi§r", "Hi"},
		{`{"text":"Hi","color":null}`, "Hi§r", "Hi"},
		{`{"text":null}`, "§r", ""},
		{`{}`, "§r", ""},
		{`[]`, "§r", ""},
		{`{"text":"A","translate":5}`, "A§r", "A"},
		// A repeated key takes its last value.
		{`{"text":"A","text":"B"}`, "B§r", "B"},
		{`{"bold":true,"bold":false,"text":"A"}`, "A§r", "A"},
		{`{"text":"","extra":[{"text":"                ","color":"white"},{"text":"Hypixel Network ","color":"green","bold":true},{"text":"[1.8-1.21]","color":"red"},{"text":"\n   "},{"text":"SUMMER EVENT","color":"gold","bold":true,"obfuscated":false}]}`,
			"§r§f                §r§a§lHypixel Network §r§c[1.8-1.21]§r\n   §r§6§lSUMMER EVENT§r",
			"                Hypixel Network [1.8-1.21]\n   SUMMER EVENT"},
	}
	for _, test := range tests {
		motd, err := parseMOTD([]byte(test.raw))
		if err != nil {
			t.Errorf("parseMOTD(%s): %v", test.raw, err)
			continue
		}
		if got := motd.Minecraft(); got != test.minecraft {
			t.Errorf("parseMOTD(%s).Minecraft() = %q, want %q", test.raw, got, test.minecraft)
		}
		if got := motd.Plain(); got != test.plain {
			t.Errorf("parseMOTD(%s).Plain() = %q, want %q", test.raw, got, test.plain)
		}
		if string(motd.Raw) != test.raw {
			t.Errorf("raw = %s", motd.Raw)
		}
	}
}

func TestMOTDComponents(t *testing.T) {
	motd, err := parseMOTD([]byte(`{"text":"&xA","color":"#fa0","translate":"key"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []Component{
		{ComponentWebColor, "#ffaa00"},
		{ComponentInvalidFormatting, "x"},
		{ComponentText, "A"},
		{ComponentTranslation, "key"},
		{ComponentFormatting, "r"},
	}
	if len(motd.Parsed) != len(want) {
		t.Fatalf("parsed = %+v", motd.Parsed)
	}
	for i := range want {
		if motd.Parsed[i] != want[i] {
			t.Errorf("parsed[%d] = %+v, want %+v", i, motd.Parsed[i], want[i])
		}
	}
}

// mcstatus raised TypeError, AttributeError, or ValueError for these.
func TestMalformedMOTD(t *testing.T) {
	for _, raw := range []string{
		`5`, `1.5`, `true`, `null`,
		`{"color": 5}`,
		`{"color": "nope"}`,
		`{"color": "Reset"}`,
		`{"color": "#12345"}`,
		`{"color": "#-f0000"}`,
		`{"color": "#0x0000"}`,
		`{"extra": [["B"]]}`,
		`{"text": 5}`,
		`{"extra": 5}`,
		`{"extra": null}`,
		`{"extra": [5]}`,
		`[[]]`,
	} {
		_, err := parseMOTD([]byte(raw))
		var malformedStatus *MalformedStatusError
		if !errors.As(err, &malformedStatus) {
			t.Errorf("parseMOTD(%s) err = %v, want a MalformedStatusError", raw, err)
		}
	}
}

func TestWebColor(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{"#FFAA00", "#ffaa00", true},
		{"fa0", "#ffaa00", true},
		{"##abc", "#aabbcc", true},
		{"#+f0000", "#0f0000", true},
		{"#-f0000", "", false},
		{"#-00000", "#000000", true},
		{"#ggg", "", false},
		{"#1234", "", false},
	}
	for _, test := range tests {
		got, ok := webColor(test.in)
		if got != test.want || ok != test.ok {
			t.Errorf("webColor(%q) = %q, %v, want %q, %v", test.in, got, ok, test.want, test.ok)
		}
	}
}

func TestPythonLower(t *testing.T) {
	tests := map[string]string{
		"ABC":  "abc",
		"İ":    "i̇",
		"ΟΔΟΣ": "οδος",
		"Σ":    "σ",
		"AΣ.":  "aς.",
	}
	for in, want := range tests {
		if got := pythonLower(in); got != want {
			t.Errorf("pythonLower(%q) = %q, want %q", in, got, want)
		}
	}
}

func equalDurations(got, want []time.Duration) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
