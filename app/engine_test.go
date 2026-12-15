package main

import (
	"bytes"
	"encoding/base32"
	"encoding/hex"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

func newTestLimiter() *rate.Limiter { return rate.NewLimiter(rate.Inf, 0) }

func TestNewEngineCorruptSettingsBlocks(t *testing.T) {
	st := &store{dir: t.TempDir()}
	writeFile(t, st.settingsPath(), `{"requireVpn": false,`)
	e := newEngine(st)
	if !e.settings.RequireVPN {
		t.Fatal("damaged settings left the kill-switch off")
	}
	if !strings.Contains(e.Snapshot().Warning, "Settings could not be read") {
		t.Errorf("no notice in the snapshot: %q", e.Snapshot().Warning)
	}

	prev := currentPlan.Load()
	defer currentPlan.Store(prev)
	e.settings.DownloadDir = t.TempDir()
	e.mu.Lock()
	e.startLocked()
	e.mu.Unlock()
	if e.state != "vpn-missing" || e.cl != nil || !currentPlan.Load().blocked {
		t.Fatalf("started with damaged settings: state %s", e.state)
	}
}

func TestNewEngineCorruptRecordsKept(t *testing.T) {
	st := &store{dir: t.TempDir()}
	writeFile(t, st.recordsPath(), `[{"infoHash"`)
	e := newEngine(st)
	e.mu.Lock()
	e.persistLocked(true)
	e.mu.Unlock()
	if b, _ := os.ReadFile(st.recordsPath() + ".corrupt"); string(b) != `[{"infoHash"` {
		t.Fatalf("damaged library lost: %q", b)
	}
	if !strings.Contains(e.Snapshot().Warning, "Torrent list") {
		t.Errorf("no notice in the snapshot: %q", e.Snapshot().Warning)
	}
}

func TestNewEngineUnreadableRecordsNotOverwritten(t *testing.T) {
	st := &store{dir: t.TempDir()}
	if err := os.Mkdir(st.recordsPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	e := newEngine(st)
	if !e.noPersist {
		t.Fatal("unreadable library would be overwritten")
	}
	e.mu.Lock()
	e.persistLocked(true)
	e.mu.Unlock()
	if fi, err := os.Stat(st.recordsPath()); err != nil || !fi.IsDir() {
		t.Error("unreadable library replaced")
	}
}

func TestVPNChanged(t *testing.T) {
	ip := netip.MustParseAddr("10.8.0.2")
	plan := &netPlan{bindIP: ip, ifIndex: 7}
	tests := []struct {
		name string
		a    adapter
		up   bool
		want bool
	}{
		{"same adapter", adapter{Index: 7, IPv4: []netip.Addr{ip}}, true, false},
		{"down", adapter{Index: 7, IPv4: []netip.Addr{ip}}, false, true},
		{"new address", adapter{Index: 7, IPv4: []netip.Addr{netip.MustParseAddr("10.8.0.3")}}, true, true},
		{"same address on another interface", adapter{Index: 9, IPv4: []netip.Addr{ip}}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := vpnChanged(plan, tt.a, tt.up); got != tt.want {
				t.Errorf("vpnChanged = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRemoveAndResolvePendingReleaseLock(t *testing.T) {
	const ih = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"
	e := &Engine{
		st:           &store{dir: t.TempDir()},
		items:        map[string]*item{ih: {rec: record{InfoHash: ih}}},
		order:        []string{ih},
		verifyNeeded: map[string]bool{},
		pending:      []pendingAdd{{ID: "p1"}},
	}
	unlocked := func(step string) {
		t.Helper()
		if !e.mu.TryLock() {
			t.Fatalf("%s left the engine locked", step)
		}
		e.mu.Unlock()
	}
	if err := e.Remove("missing", false); err != errNotFound {
		t.Errorf("Remove(missing) = %v", err)
	}
	unlocked("Remove(missing)")
	if err := e.Remove(ih, false); err != nil || len(e.items) != 0 || len(e.order) != 0 {
		t.Errorf("Remove = %v, items %d", err, len(e.items))
	}
	unlocked("Remove")
	if err := e.ResolvePending("nope", false); err != errNotFound {
		t.Errorf("ResolvePending(nope) = %v", err)
	}
	if err := e.ResolvePending("p1", false); err != nil || len(e.pending) != 0 {
		t.Errorf("ResolvePending = %v, pending %d", err, len(e.pending))
	}
	unlocked("ResolvePending")
}

// Files Explorer parses on its own (desktop.ini, .url, ...) start deselected, once.
func TestWhenInfoDeselectsExplorerParsedFiles(t *testing.T) {
	root := t.TempDir()
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = root
	cfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   root,
		FilePathMaker:   func(o storage.FilePathMakerOpts) string { return safeRelPath(o.Info, o.File) },
		PieceCompletion: storage.NewMapPieceCompletion(),
		Logger:          slog.New(slog.DiscardHandler),
	})
	cfg.Slogger = slog.New(slog.DiscardHandler)
	cfg.NoDHT, cfg.DisableTCP, cfg.DisableUTP, cfg.DisableTrackers = true, true, true, true
	cfg.DisableIPv6, cfg.NoDefaultPortForwarding, cfg.DisableWebtorrent = true, true, true
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	in := info("t", []string{"film.mkv"}, []string{"desktop.ini"}, []string{"sub", "x.url"})
	mi := &metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(in)}
	tor, err := cl.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	ih := tor.InfoHash().HexString()
	it := &item{rec: record{InfoHash: ih}, t: tor, marked: map[int]bool{}}
	e := &Engine{
		st: &store{dir: t.TempDir()}, root: root, settings: Settings{Incognito: true},
		items: map[string]*item{ih: it}, order: []string{ih}, verifyNeeded: map[string]bool{},
	}
	e.whenInfo(it, tor)
	if !it.ready || !it.rec.Screened || !slices.Equal(it.rec.Deselected, []int{1, 2}) {
		t.Fatalf("ready %v screened %v deselected %v", it.ready, it.rec.Screened, it.rec.Deselected)
	}
	// The user re-selects one: a later attach must not deselect it again.
	it.rec.Deselected = []int{2}
	e.whenInfo(it, tor)
	if !slices.Equal(it.rec.Deselected, []int{2}) {
		t.Errorf("user choice overridden: %v", it.rec.Deselected)
	}
}

// torrentBytes encodes a small two-file torrent as a .torrent file would hold it.
func torrentBytes(t *testing.T, name string) []byte {
	t.Helper()
	mi := &metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info(name, []string{"a.mkv"}, []string{"b.srt"}))}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// newIdleEngine has no running client: with RequireVPN and no adapter nothing ever starts, so the
// tests open no connection.
func newIdleEngine(t *testing.T) *Engine {
	t.Helper()
	prev := currentPlan.Load()
	t.Cleanup(func() { currentPlan.Store(prev) })
	e := newEngine(&store{dir: t.TempDir()})
	e.settings.DownloadDir = t.TempDir()
	e.settings.RequireVPN = true
	return e
}

func TestEngineClosedStaysClosed(t *testing.T) {
	e := newIdleEngine(t)
	e.Close()
	e.Close() // a second close (normal exit after WM_ENDSESSION) is harmless
	if !e.Closed() {
		t.Fatal("Closed() = false after Close")
	}
	if _, err := os.Stat(e.st.runningMarker()); !os.IsNotExist(err) {
		t.Error("running.lock left after a clean close")
	}
	s := e.Settings()
	s.RequireVPN = false
	if err := e.UpdateSettings(s); err != errClosing {
		t.Errorf("UpdateSettings after Close = %v", err)
	}
	if err := e.ClearHistory(); err != errClosing {
		t.Errorf("ClearHistory after Close = %v", err)
	}
	if _, err := e.QueueExternal("magnet:?xt=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"); err != errClosing {
		t.Errorf("QueueExternal after Close = %v", err)
	}
	e.mu.Lock()
	e.settings.RequireVPN = false
	e.startLocked()
	started := e.cl != nil
	e.mu.Unlock()
	if started {
		e.mu.Lock()
		e.cl.Close()
		e.mu.Unlock()
		t.Fatal("client restarted after Close")
	}
}

func TestSetFileSelectedValidatesIndex(t *testing.T) {
	e := newIdleEngine(t)
	ih, err := e.AddTorrentFile(torrentBytes(t, "t"))
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{-1, 2, 1 << 30} {
		if err := e.SetFileSelected(ih, i, false); err == nil {
			t.Errorf("index %d accepted", i)
		}
	}
	if err := e.SetFileSelected(ih, 1, false); err != nil {
		t.Fatal(err)
	}
	if d := e.items[ih].rec.Deselected; !slices.Equal(d, []int{1}) {
		t.Errorf("deselected %v, want [1]", d)
	}

	// Without metadata there is no file list to choose from.
	const magnetIH = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"
	if _, err := e.AddMagnet("magnet:?xt=urn:btih:" + magnetIH); err != nil {
		t.Fatal(err)
	}
	if err := e.SetFileSelected(magnetIH, 0, false); err == nil || len(e.items[magnetIH].rec.Deselected) != 0 {
		t.Errorf("selection changed without metadata: %v %v", err, e.items[magnetIH].rec.Deselected)
	}
}

func TestReAddRefusedWhileDeleting(t *testing.T) {
	e := newIdleEngine(t)
	data := torrentBytes(t, "t")
	ih, err := e.AddTorrentFile(data)
	if err != nil {
		t.Fatal(err)
	}
	// What Remove(ih, true) leaves behind while its goroutine deletes the files.
	e.mu.Lock()
	delete(e.items, ih)
	e.order = nil
	e.deleting = map[string]bool{ih: true}
	e.mu.Unlock()
	if _, err := e.AddTorrentFile(data); err != errStillDeleting {
		t.Errorf("re-add during deletion = %v", err)
	}
	e.doneDeleting(ih)
	if _, err := e.AddTorrentFile(data); err != nil {
		t.Errorf("re-add after deletion = %v", err)
	}
}

func TestRemoveWithFilesClearsDeleting(t *testing.T) {
	e := newIdleEngine(t)
	ih, err := e.AddTorrentFile(torrentBytes(t, "t"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.settings.DownloadDir, "t", "a.mkv"), "x")
	if err := e.Remove(ih, true); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		e.mu.Lock()
		busy := e.deleting[ih]
		e.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("deletion never finished")
}

// Leaving incognito must not write the torrents added during it: not in torrents.json, not as
// .torrent files.
func TestLeavingIncognitoForgetsItsTorrents(t *testing.T) {
	e := newIdleEngine(t)
	kept, err := e.AddTorrentFile(torrentBytes(t, "kept"))
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.settings.Incognito = true
	e.mu.Unlock()
	secret, err := e.AddTorrentFile(torrentBytes(t, "secret"))
	if err != nil {
		t.Fatal(err)
	}
	s := e.Settings()
	s.Incognito = false
	if err := e.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(e.st.recordsPath())
	if strings.Contains(string(b), secret) || !strings.Contains(string(b), kept) {
		t.Errorf("torrents.json after incognito: %s", b)
	}
	if _, err := os.Stat(e.st.torrentFile(secret)); !os.IsNotExist(err) {
		t.Error("incognito torrent saved as a .torrent file")
	}
	if _, ok := e.items[secret]; ok || slices.Contains(e.order, secret) {
		t.Error("incognito torrent still listed")
	}
}

// The UI asks before leaving incognito, so it needs to know how many torrents would go.
func TestSnapshotCountsIncognitoTorrents(t *testing.T) {
	e := newIdleEngine(t)
	if _, err := e.AddTorrentFile(torrentBytes(t, "kept")); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.settings.Incognito = true
	e.mu.Unlock()
	if _, err := e.AddTorrentFile(torrentBytes(t, "secret")); err != nil {
		t.Fatal(err)
	}
	if n := e.Snapshot().IncogTorrents; n != 1 {
		t.Fatalf("incognito torrents %d, want 1", n)
	}
	s := e.Settings()
	s.Incognito = false
	if err := e.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}
	if n := e.Snapshot().IncogTorrents; n != 0 {
		t.Errorf("incognito torrents %d after leaving incognito", n)
	}
}

// Settings that cannot be saved change nothing: the UI shows the error, and the torrents added in
// incognito are still there.
func TestUpdateSettingsSaveFailsWithoutSideEffects(t *testing.T) {
	e := newIdleEngine(t)
	e.mu.Lock()
	e.settings.Incognito = true
	e.mu.Unlock()
	secret, err := e.AddTorrentFile(torrentBytes(t, "secret"))
	if err != nil {
		t.Fatal(err)
	}
	// A non-empty folder in place of the temporary file: the save fails, as on a full disk.
	writeFile(t, filepath.Join(e.st.settingsPath()+".tmp", "keep"), "")

	before := e.Settings()
	s := before
	s.Incognito = false
	s.DownKBps = 100
	if err := e.UpdateSettings(s); err == nil {
		t.Fatal("UpdateSettings succeeded without saving")
	}
	if got := e.Settings(); got != before {
		t.Errorf("settings applied without being saved: %+v", got)
	}
	if e.downLimit.Limit() == 100*1024 {
		t.Error("rate limit applied without being saved")
	}
	if _, ok := e.items[secret]; !ok || !slices.Contains(e.order, secret) {
		t.Error("incognito torrent removed although the settings were not saved")
	}
}

func TestClearHistoryKeepsVPNMissing(t *testing.T) {
	e := newIdleEngine(t)
	e.mu.Lock()
	e.startLocked()
	state := e.state
	e.mu.Unlock()
	if state != "vpn-missing" {
		t.Fatalf("state %s", state)
	}
	if err := e.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	// "stopped" would end the automatic retry in checkVPNLocked.
	if e.state != "vpn-missing" || e.cl != nil {
		t.Errorf("state %s after ClearHistory", e.state)
	}
}

func TestParseMagnetCases(t *testing.T) {
	const hexHash = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"
	raw, _ := hex.DecodeString(hexHash)
	b32 := base32.StdEncoding.EncodeToString(raw)
	prefix := "magnet:?xt=urn:btih:"
	tests := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"hex", prefix + hexHash, false},
		{"base32", prefix + b32, false},
		{"base32 lower case is refused", prefix + strings.ToLower(b32), true},
		{"upper case hash", prefix + strings.ToUpper(hexHash), false},
		{"upper case scheme", "MAGNET:?xt=urn:btih:" + hexHash, false},
		{"mixed case scheme", "MaGnEt:?xt=urn:btih:" + hexHash, false},
		{"upper case urn namespace is refused", "magnet:?xt=urn:BTIH:" + hexHash, true},
		{"leading whitespace", " \t\r\n" + prefix + hexHash, false},
		{"trailing whitespace", prefix + hexHash + " \n", false},
		{"with tracker and name", prefix + hexHash + "&dn=a+b&tr=udp%3A%2F%2Ftracker.example%3A80", false},
		{"btmh only", "magnet:?xt=urn:btmh:1220" + strings.Repeat("ab", 32), true},
		{"zero hash", prefix + strings.Repeat("0", 40), true},
		{"zero base32", prefix + strings.Repeat("A", 32), true},
		{"empty", "", true},
		{"scheme only", "magnet:", true},
		{"no xt", "magnet:?dn=x", true},
		{"short hash", prefix + hexHash[:39], true},
		{"long hash", prefix + hexHash + "0", true},
		{"non hex", prefix + strings.Repeat("z", 40), true},
		{"http", "http://example.com/" + hexHash, true},
		{"magnet without question mark", "magnet:xt=urn:btih:" + hexHash, true},
		{"len exactly max", prefix + hexHash + "&dn=" + strings.Repeat("a", maxMagnetLen-len(prefix)-len(hexHash)-4), false},
		{"len max plus one", prefix + hexHash + "&dn=" + strings.Repeat("a", maxMagnetLen-len(prefix)-len(hexHash)-3), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "len exactly max" && len(tt.in) != maxMagnetLen {
				t.Fatalf("test input is %d bytes, want %d", len(tt.in), maxMagnetLen)
			}
			spec, err := parseMagnet(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && (spec.InfoHash.IsZero() || spec.InfoHash.HexString() != hexHash) {
				t.Errorf("infohash = %s, want %s", spec.InfoHash.HexString(), hexHash)
			}
		})
	}
}

func FuzzParseMagnet(f *testing.F) {
	for _, s := range []string{
		"", "magnet:?", "magnet:?xt=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c&dn=x&tr=udp://a:1",
		"MAGNET:?xt=urn:btih:" + strings.Repeat("A", 32), "magnet:?xt=urn:btih:" + strings.Repeat("0", 40),
		"magnet:?xt=urn:btmh:1220" + strings.Repeat("ab", 32), "magnet:?xt=urn:btih:%zz&xt=&&&=",
		"magnet:?xt.1=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c&xs=http://x&so=1-3&x.pe=1.2.3.4:5",
		"  \x00\xff magnet:?xt=urn:btih:", strings.Repeat("magnet:?", maxMagnetLen/8+2),
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		spec, err := parseMagnet(in)
		if err == nil && (spec == nil || spec.InfoHash.IsZero()) {
			t.Fatalf("%q accepted with a zero infohash", in)
		}
	})
}
