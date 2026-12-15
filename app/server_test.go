package main

import (
	"errors"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

type testServer struct {
	srv     *Server
	base    string
	lookups atomic.Int32 // calls to the stubbed owner lookup
	fail    atomic.Int32 // lookups still to fail, as if the TCP table did not list the connection yet
	raised  atomic.Int32
}

// newTestServer serves on a real loopback listener. The owner lookup is stubbed: it answers sid
// (or err) instead of reading the Windows TCP table.
func newTestServer(t *testing.T, sid string, err error) *testServer {
	t.Helper()
	srv, lerr := newServer(newEngine(&store{dir: t.TempDir()}))
	if lerr != nil {
		t.Fatal(lerr)
	}
	ts := &testServer{srv: srv, base: srv.origin()}
	srv.mySID = "S-1-5-21-test-owner"
	srv.ownerSID = func(client, server netip.AddrPort) (string, error) {
		ts.lookups.Add(1)
		if n := ts.fail.Load(); n > 0 && ts.fail.CompareAndSwap(n, n-1) {
			return "", errors.New("connection not found")
		}
		if !client.Addr().IsLoopback() || server.Port() != uint16(srv.port) {
			return "", errors.New("unexpected addresses")
		}
		if sid == "" {
			return srv.mySID, err
		}
		return sid, err
	}
	raise := func() { ts.raised.Add(1) }
	srv.onRaise.Store(&raise)
	hs := srv.httpServer()
	go hs.Serve(srv.ln)
	t.Cleanup(func() { hs.Close() })
	return ts
}

func (ts *testServer) do(t *testing.T, c *http.Client, method, path string, edit func(*http.Request)) (int, string) {
	t.Helper()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequest(method, ts.base+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-SirThor-Token", ts.srv.token)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if edit != nil {
		edit(req)
	}
	if c == nil {
		c = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestGuardRejectsForeignCallers(t *testing.T) {
	ts := newTestServer(t, "", nil)
	tests := []struct {
		name string
		edit func(*http.Request)
		want int
	}{
		{"own window", nil, http.StatusOK},
		{"DNS rebinding host", func(r *http.Request) { r.Host = "evil.example:" + strconv.Itoa(ts.srv.port) }, http.StatusForbidden},
		{"localhost host", func(r *http.Request) { r.Host = "localhost:" + strconv.Itoa(ts.srv.port) }, http.StatusForbidden},
		{"other port", func(r *http.Request) { r.Host = "127.0.0.1:1" }, http.StatusForbidden},
		{"foreign origin", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, http.StatusForbidden},
		{"null origin", func(r *http.Request) { r.Header.Set("Origin", "null") }, http.StatusForbidden},
		{"cross-site fetch", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, http.StatusForbidden},
		{"same-site fetch", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }, http.StatusForbidden},
		{"same-origin fetch", func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Origin", ts.srv.origin())
		}, http.StatusOK},
		{"no token", func(r *http.Request) { r.Header.Del("X-SirThor-Token") }, http.StatusUnauthorized},
		{"wrong token", func(r *http.Request) { r.Header.Set("X-SirThor-Token", ts.srv.token+"x") }, http.StatusUnauthorized},
		{"token in a query instead", func(r *http.Request) {
			r.Header.Del("X-SirThor-Token")
			r.URL.RawQuery = "token=" + ts.srv.token
		}, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, body := ts.do(t, nil, http.MethodGet, "/api/state", tt.edit); got != tt.want {
				t.Errorf("status %d, want %d (%s)", got, tt.want, body)
			}
		})
	}
	// A form post from a page needs no preflight: the JSON content type is required.
	if got, _ := ts.do(t, nil, http.MethodPost, "/api/raise", func(r *http.Request) {
		r.Header.Set("Content-Type", "text/plain")
	}); got != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain post: status %d", got)
	}
}

func TestGuardRejectsOtherWindowsUser(t *testing.T) {
	for name, ts := range map[string]*testServer{
		"other account":  newTestServer(t, "S-1-5-21-someone-else", nil),
		"lookup failure": newTestServer(t, "", errors.New("connection not found")),
	} {
		t.Run(name, func(t *testing.T) {
			if got, _ := ts.do(t, nil, http.MethodGet, "/api/state", nil); got != http.StatusForbidden {
				t.Errorf("status %d, want 403", got)
			}
			if got, _ := ts.do(t, nil, http.MethodGet, "/", nil); got != http.StatusForbidden {
				t.Errorf("UI page: status %d, want 403", got)
			}
		})
	}
}

// The owner is looked up once per TCP connection, never reused for a new one: a client port freed
// by WebView2 and taken by another account must be checked again.
func TestSameUserCheckedPerConnection(t *testing.T) {
	ts := newTestServer(t, "", nil)
	keepAlive := &http.Client{}
	for range 3 {
		if got, _ := ts.do(t, keepAlive, http.MethodGet, "/api/state", nil); got != http.StatusOK {
			t.Fatalf("status %d", got)
		}
	}
	if n := ts.lookups.Load(); n != 1 {
		t.Errorf("%d lookups on one connection, want 1", n)
	}
	for range 2 {
		ts.do(t, nil, http.MethodGet, "/api/state", nil) // a new connection each time
	}
	if n := ts.lookups.Load(); n != 3 {
		t.Errorf("%d lookups after two new connections, want 3", n)
	}
}

// A refused connection is closed: a lookup that failed once must not keep a keep-alive poller
// refused for good.
func TestSameUserRefusalClosesConnection(t *testing.T) {
	ts := newTestServer(t, "", nil)
	ts.fail.Store(1)
	keepAlive := &http.Client{Transport: &http.Transport{}}
	if got, _ := ts.do(t, keepAlive, http.MethodGet, "/api/state", nil); got != http.StatusForbidden {
		t.Fatalf("first request: status %d, want 403", got)
	}
	if got, _ := ts.do(t, keepAlive, http.MethodGet, "/api/state", nil); got != http.StatusOK {
		t.Fatalf("second request: status %d, want 200", got)
	}
	if n := ts.lookups.Load(); n != 2 {
		t.Errorf("%d lookups, want 2 (one per connection)", n)
	}
}

func TestRaiseEndpoint(t *testing.T) {
	ts := newTestServer(t, "", nil)
	if got, _ := ts.do(t, nil, http.MethodPost, "/api/raise", func(r *http.Request) { r.Header.Del("X-SirThor-Token") }); got != http.StatusUnauthorized {
		t.Errorf("without token: status %d", got)
	}
	if got, _ := ts.do(t, nil, http.MethodPost, "/api/raise", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }); got != http.StatusForbidden {
		t.Errorf("foreign origin: status %d", got)
	}
	if got, _ := ts.do(t, nil, http.MethodGet, "/api/raise", nil); got != http.StatusMethodNotAllowed {
		t.Errorf("GET: status %d", got)
	}
	if n := ts.raised.Load(); n != 0 {
		t.Fatalf("raised %d times by refused requests", n)
	}
	if got, body := ts.do(t, nil, http.MethodPost, "/api/raise", nil); got != http.StatusOK || ts.raised.Load() != 1 {
		t.Errorf("status %d (%s), raised %d", got, body, ts.raised.Load())
	}

	// A closing instance refuses with 503, so the new one waits and starts in its place.
	ts.srv.eng.Close()
	if got, _ := ts.do(t, nil, http.MethodPost, "/api/raise", nil); got != http.StatusServiceUnavailable {
		t.Errorf("raise while closing: status %d", got)
	}
	if got, _ := ts.do(t, nil, http.MethodPost, "/api/external", func(r *http.Request) {
		const body = `{"magnet":"magnet:?xt=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"}`
		r.Body, r.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
	}); got != http.StatusServiceUnavailable {
		t.Errorf("magnet while closing: status %d", got)
	}
	if n := ts.raised.Load(); n != 1 {
		t.Errorf("raised %d times, want 1", n)
	}
}

func TestValidHash(t *testing.T) {
	tests := map[string]bool{
		"dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c":  true,
		"DD8255ECDC7CA55FB0BBF81323D87062DB1F6D1C":  false, // the engine only uses lower case
		"dd8255ecdc7ca55fb0bbf81323d87062db1f6d1":   false,
		"dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c0": false,
		"dd8255ecdc7ca55fb0bbf81323d87062db1f6d1g":  false,
		"../../../../../../../../../../windows/x.e": false,
		"": false,
		"dd8255ecdc7ca55fb0bbf81323d87062db1f6dé": false,
	}
	for in, want := range tests {
		if got := validHash(in); got != want {
			t.Errorf("validHash(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestStreamSignature(t *testing.T) {
	ts := newTestServer(t, "", nil)
	const ih = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"
	s := ts.srv
	if s.streamSig(ih, 0) == s.streamSig(ih, 1) {
		t.Error("signature does not cover the file index")
	}
	other, err := newServer(s.eng)
	if err != nil {
		t.Fatal(err)
	}
	defer other.ln.Close()
	if other.streamSig(ih, 0) == s.streamSig(ih, 0) {
		t.Error("signature does not depend on the per-run key")
	}
	path := func(u string) string { return strings.TrimPrefix(u, s.origin()) }
	tests := []struct {
		name string
		path string
		want int
	}{
		{"no signature", "/stream/" + ih + "/0/a.mp4", http.StatusForbidden},
		{"other file's signature", "/stream/" + ih + "/0/a.mp4?k=" + s.streamSig(ih, 1), http.StatusForbidden},
		{"previous run's key", "/stream/" + ih + "/0/a.mp4?k=" + other.streamSig(ih, 0), http.StatusForbidden},
		{"bad hash", "/stream/ZZ/0/a.mp4?k=" + s.streamSig("ZZ", 0), http.StatusNotFound},
		{"bad index", "/stream/" + ih + "/x/a.mp4", http.StatusNotFound},
		{"valid, unknown torrent", path(s.streamURL(ih, 0, `dir\a.mp4`)), http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Streams carry no token: the signature is the only credential.
			got, _ := ts.do(t, nil, http.MethodGet, tt.path, func(r *http.Request) { r.Header.Del("X-SirThor-Token") })
			if got != tt.want {
				t.Errorf("status %d, want %d", got, tt.want)
			}
		})
	}
	if u := s.streamURL(ih, 3, `..\..\evil.exe`); !strings.HasSuffix(strings.Split(u, "?")[0], "/3/evil.exe") {
		t.Errorf("stream URL keeps path parts: %s", u)
	}
}

func FuzzValidHash(f *testing.F) {
	re := regexp.MustCompile(`^[0-9a-f]{40}$`)
	for _, s := range []string{
		"", "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c", "DD8255ECDC7CA55FB0BBF81323D87062DB1F6D1C",
		"dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c\n", "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1\u00e9",
		strings.Repeat("0", 41), "../" + strings.Repeat("a", 37), "\xff" + strings.Repeat("a", 39),
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		if got, want := validHash(in), re.MatchString(in); got != want {
			t.Fatalf("validHash(%q) = %v, regexp says %v", in, got, want)
		}
	})
}
