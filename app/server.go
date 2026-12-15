package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed ui
var uiFS embed.FS

const csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"media-src 'self'; connect-src 'self'; form-action 'none'; frame-ancestors 'none'; base-uri 'none'"

// Server serves the UI, a JSON API and file streams on 127.0.0.1 only.
type Server struct {
	eng   *Engine
	ln    net.Listener
	port  int
	token string // API token, given to the window through an init script
	key   []byte // HMAC key for stream URLs, new every run
	mySID string
	// ownerSID returns the account of the process on the client side of a loopback connection.
	// It is a field so that tests can stand in for the Windows TCP table.
	ownerSID func(client, server netip.AddrPort) (string, error)

	// Set by main once the window exists, while requests may already be served.
	hwnd    atomic.Uintptr
	onRaise atomic.Pointer[func()]
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func newServer(eng *Engine) (*Server, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return &Server{
		eng: eng, ln: ln, port: ln.Addr().(*net.TCPAddr).Port, token: randomToken(32), key: key,
		mySID: currentUserSID(), ownerSID: connOwnerSID,
	}, nil
}

func connOwnerSID(client, server netip.AddrPort) (string, error) {
	pid, err := tcpOwnerPID(client, server)
	if err != nil {
		return "", err
	}
	return processUserSID(pid)
}

// raise brings the window to the front, once main has set it up.
func (s *Server) raise() {
	if f := s.onRaise.Load(); f != nil {
		(*f)()
	}
}

func (s *Server) origin() string { return "http://127.0.0.1:" + strconv.Itoa(s.port) }

func (s *Server) Serve() error {
	return s.httpServer().Serve(s.ln)
}

func (s *Server) httpServer() *http.Server {
	mux := http.NewServeMux()
	ui, _ := fs.Sub(uiFS, "ui")
	static := http.FileServerFS(ui)
	mux.Handle("GET /{$}", static)
	mux.Handle("GET /app.js", static)
	mux.Handle("GET /style.css", static)
	mux.HandleFunc("GET /stream/{ih}/{idx}/{name}", s.handleStream)
	mux.HandleFunc("GET /api/state", s.api(s.handleState))
	mux.HandleFunc("GET /api/settings", s.api(s.handleGetSettings))
	mux.HandleFunc("POST /api/settings", s.api(s.handleSetSettings))
	mux.HandleFunc("GET /api/adapters", s.api(s.handleAdapters))
	mux.HandleFunc("POST /api/add-magnet", s.api(s.handleAddMagnet))
	mux.HandleFunc("POST /api/add-torrent", s.api(s.handleAddTorrent))
	mux.HandleFunc("POST /api/pause", s.api(s.handlePause))
	mux.HandleFunc("POST /api/remove", s.api(s.handleRemove))
	mux.HandleFunc("POST /api/select", s.api(s.handleSelect))
	mux.HandleFunc("POST /api/show", s.api(s.handleShow))
	mux.HandleFunc("POST /api/vlc", s.api(s.handleVLC))
	mux.HandleFunc("POST /api/pick-folder", s.api(s.handlePickFolder))
	mux.HandleFunc("POST /api/pending", s.api(s.handlePending))
	mux.HandleFunc("POST /api/external", s.api(s.handleExternal))
	mux.HandleFunc("POST /api/raise", s.api(s.handleRaise))
	mux.HandleFunc("POST /api/clear-history", s.api(s.handleClearHistory))
	mux.HandleFunc("POST /api/magnet-handler", s.api(s.handleMagnetHandler))
	mux.HandleFunc("POST /api/public-ip", s.api(func(r *http.Request) (any, error) {
		ip, err := s.eng.PublicIP(r.Context())
		return map[string]string{"ip": ip}, err
	}))
	if os.Getenv("SIRTHOR_DEBUG") != "" {
		mux.HandleFunc("GET /api/debug", s.api(func(*http.Request) (any, error) { return s.eng.DebugStatus(), nil }))
	}
	return &http.Server{
		Handler:           s.guard(mux),
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    32 << 10,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connUserKey{}, &connUser{remote: c.RemoteAddr().String()})
		},
	}
}

type connUserKey struct{}

// connUser holds the same-user check of one TCP connection. The process owning the client side
// cannot change while the connection is open, so the answer holds for every request on it, and
// a port reused later by another account starts a new connection with a new check.
type connUser struct {
	remote string
	once   sync.Once
	ok     bool
}

// guard applies to every request: exact Host (DNS rebinding), no cross-site callers, same
// Windows user on the other end of the connection, and security headers.
func (s *Server) guard(next http.Handler) http.Handler {
	host := "127.0.0.1:" + strconv.Itoa(s.port)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		if r.Host != host {
			http.Error(w, "invalid host", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && o != s.origin() {
			http.Error(w, "invalid origin", http.StatusForbidden)
			return
		}
		if sf := r.Header.Get("Sec-Fetch-Site"); sf != "" && sf != "same-origin" && sf != "none" {
			http.Error(w, "cross-site request", http.StatusForbidden)
			return
		}
		cu, _ := r.Context().Value(connUserKey{}).(*connUser)
		if cu == nil {
			http.Error(w, "unauthorized user", http.StatusForbidden)
			return
		}
		// The check runs on the connection's goroutine, not in the accept loop.
		cu.once.Do(func() { cu.ok = s.sameUser(cu.remote) })
		if !cu.ok {
			// The answer is cached for the connection: closing it lets a lookup that failed for
			// a moment be tried again on the next one, instead of refusing a keep-alive poller
			// forever.
			h.Set("Connection", "close")
			http.Error(w, "unauthorized user", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sameUser checks that the process on the other end of the connection belongs to the same
// Windows account.
func (s *Server) sameUser(remote string) bool {
	client, err := netip.ParseAddrPort(remote)
	if err != nil {
		return false
	}
	client = netip.AddrPortFrom(client.Addr().Unmap(), client.Port())
	if !client.Addr().Is4() || !client.Addr().IsLoopback() {
		return false
	}
	server := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(s.port))
	sid, err := s.ownerSID(client, server)
	return err == nil && s.mySID != "unknown" && sid == s.mySID
}

// api wraps JSON endpoints: they need the token header, which other web pages cannot send.
func (s *Server) api(fn func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-SirThor-Token")
		if subtle.ConstantTimeCompare([]byte(tok), []byte(s.token)) != 1 {
			http.Error(w, "missing or invalid token", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "invalid content type", http.StatusUnsupportedMediaType)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 15<<20)
		out, err := fn(r)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, errClosing) {
				status = http.StatusServiceUnavailable // a second instance waits and retries
			}
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		if out == nil {
			out = map[string]bool{"ok": true}
		}
		_ = json.NewEncoder(w).Encode(out)
	}
}

func decode[T any](r *http.Request) (T, error) {
	var v T
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, errors.New("invalid request")
	}
	return v, nil
}

type fileRef struct {
	InfoHash string `json:"infoHash"`
	Index    int    `json:"index"`
}

func validHash(ih string) bool {
	if len(ih) != 40 {
		return false
	}
	for _, c := range ih {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

func (s *Server) handleState(r *http.Request) (any, error) {
	snap := s.eng.Snapshot()
	for i := range snap.Torrents {
		t := &snap.Torrents[i]
		for j := range t.Files {
			f := &t.Files[j]
			if f.Media != "" {
				f.Stream = s.streamURL(t.InfoHash, f.Index, f.Path)
			}
		}
	}
	return snap, nil
}

type settingsView struct {
	Settings
	MagnetHandler bool `json:"magnetHandler"`
	VLC           bool `json:"vlc"`
}

func (s *Server) handleGetSettings(r *http.Request) (any, error) {
	return settingsView{Settings: s.eng.Settings(), MagnetHandler: magnetHandlerRegistered(), VLC: findVLC() != ""}, nil
}

func (s *Server) handleSetSettings(r *http.Request) (any, error) {
	v, err := decode[Settings](r)
	if err != nil {
		return nil, err
	}
	return nil, s.eng.UpdateSettings(v)
}

func (s *Server) handleAdapters(r *http.Request) (any, error) {
	list, err := listAdapters()
	if err != nil {
		return nil, err
	}
	out := []adapter{}
	for _, a := range list {
		if len(a.IPv4) > 0 {
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *Server) handleAddMagnet(r *http.Request) (any, error) {
	v, err := decode[struct {
		Magnet string `json:"magnet"`
	}](r)
	if err != nil {
		return nil, err
	}
	ih, err := s.eng.AddMagnet(v.Magnet)
	return map[string]string{"infoHash": ih}, err
}

func (s *Server) handleAddTorrent(r *http.Request) (any, error) {
	v, err := decode[struct {
		Data string `json:"data"` // base64
	}](r)
	if err != nil {
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(v.Data)
	if err != nil {
		return nil, errors.New("cannot read the file")
	}
	ih, err := s.eng.AddTorrentFile(b)
	return map[string]string{"infoHash": ih}, err
}

func (s *Server) handlePause(r *http.Request) (any, error) {
	v, err := decode[struct {
		InfoHash string `json:"infoHash"`
		Paused   bool   `json:"paused"`
	}](r)
	if err != nil || !validHash(v.InfoHash) {
		return nil, errors.New("invalid request")
	}
	return nil, s.eng.SetPaused(v.InfoHash, v.Paused)
}

func (s *Server) handleRemove(r *http.Request) (any, error) {
	v, err := decode[struct {
		InfoHash    string `json:"infoHash"`
		DeleteFiles bool   `json:"deleteFiles"`
	}](r)
	if err != nil || !validHash(v.InfoHash) {
		return nil, errors.New("invalid request")
	}
	return nil, s.eng.Remove(v.InfoHash, v.DeleteFiles)
}

func (s *Server) handleSelect(r *http.Request) (any, error) {
	v, err := decode[struct {
		InfoHash string `json:"infoHash"`
		Index    int    `json:"index"`
		Selected bool   `json:"selected"`
	}](r)
	if err != nil || !validHash(v.InfoHash) {
		return nil, errors.New("invalid request")
	}
	return nil, s.eng.SetFileSelected(v.InfoHash, v.Index, v.Selected)
}

// handleShow only takes a torrent id and a file index, never a path from the page.
func (s *Server) handleShow(r *http.Request) (any, error) {
	v, err := decode[fileRef](r)
	if err != nil || !validHash(v.InfoHash) {
		return nil, errors.New("invalid request")
	}
	p, err := s.eng.ExistingFilePath(v.InfoHash, v.Index)
	if err != nil {
		return nil, err
	}
	return nil, showInExplorer(p)
}

func (s *Server) handleVLC(r *http.Request) (any, error) {
	v, err := decode[fileRef](r)
	if err != nil || !validHash(v.InfoHash) {
		return nil, errors.New("invalid request")
	}
	f, err := s.eng.File(v.InfoHash, v.Index)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(f.DisplayPath())
	return nil, launchVLC(s.streamURL(v.InfoHash, v.Index, name), displayName(name))
}

func (s *Server) handlePickFolder(r *http.Request) (any, error) {
	p, err := pickFolder(s.hwnd.Load(), "Choose the download folder")
	return map[string]string{"path": p}, err
}

func (s *Server) handlePending(r *http.Request) (any, error) {
	v, err := decode[struct {
		ID     string `json:"id"`
		Accept bool   `json:"accept"`
	}](r)
	if err != nil {
		return nil, err
	}
	return nil, s.eng.ResolvePending(v.ID, v.Accept)
}

// handleExternal receives magnets from a second instance (started by a magnet: link). They are
// only queued: the user confirms them in the window.
func (s *Server) handleExternal(r *http.Request) (any, error) {
	v, err := decode[struct {
		Magnet string `json:"magnet"`
	}](r)
	if err != nil {
		return nil, err
	}
	if _, err := s.eng.QueueExternal(v.Magnet); err != nil {
		return nil, err
	}
	s.raise()
	return nil, nil
}

// handleRaise shows the window when SirThor is started again without a magnet link, for example
// while it sits in the tray. It refuses once the app is closing, so the new instance waits for the
// old one to exit and then starts in its place.
func (s *Server) handleRaise(r *http.Request) (any, error) {
	if s.eng.Closed() {
		return nil, errClosing
	}
	s.raise()
	return nil, nil
}

func (s *Server) handleClearHistory(r *http.Request) (any, error) {
	return nil, s.eng.ClearHistory()
}

func (s *Server) handleMagnetHandler(r *http.Request) (any, error) {
	v, err := decode[struct {
		Enabled bool `json:"enabled"`
	}](r)
	if err != nil {
		return nil, err
	}
	if v.Enabled {
		return nil, registerMagnetHandler()
	}
	return nil, unregisterMagnetHandler()
}

// ---- streaming ----

func (s *Server) streamSig(ih string, idx int) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(ih + "/" + strconv.Itoa(idx)))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) streamURL(ih string, idx int, name string) string {
	base := path.Base(strings.ReplaceAll(name, `\`, "/"))
	return s.origin() + "/stream/" + ih + "/" + strconv.Itoa(idx) + "/" + url.PathEscape(base) + "?k=" + s.streamSig(ih, idx)
}

// handleStream serves a file while it downloads, prioritising the pieces being read. The URL is
// signed per file with a key that changes every run.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	ih := r.PathValue("ih")
	idx, err := strconv.Atoi(r.PathValue("idx"))
	if err != nil || !validHash(ih) {
		http.NotFound(w, r)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("k")), []byte(s.streamSig(ih, idx))) != 1 {
		http.Error(w, "invalid or expired link", http.StatusForbidden)
		return
	}
	f, err := s.eng.File(ih, idx)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	name := filepath.Base(f.DisplayPath())
	ext := strings.ToLower(filepath.Ext(name))
	ct, ok := inlineMediaExt[ext]
	if !ok {
		if !externalMediaExt[ext] {
			http.NotFound(w, r)
			return
		}
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	rd := f.NewReader()
	defer rd.Close()
	rd.SetResponsive()
	rd.SetReadahead(8 << 20)
	rd.SetContext(r.Context())
	http.ServeContent(w, r, "", time.Time{}, struct{ io.ReadSeeker }{rd})
}
