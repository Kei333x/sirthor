package main

import (
	"context"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/time/rate"
)

func TestSanitizeComponent(t *testing.T) {
	cases := map[string]string{
		"..":           "_",
		".":            "_",
		"":             "_",
		"CON":          "_CON",
		"con.txt":      "_con.txt",
		"LPT1 ":        "_LPT1",
		"COM¹.log":     "_COM¹.log",
		"a:b":          "a_b",
		`a\b`:          "a_b",
		"a/b":          "a_b",
		"name. . ":     "name",
		"film‮gpj.exe": "film_gpj.exe",
		"zero​width":   "zero_width",
		"ok.mkv":       "ok.mkv",
		"C:":           "C_",
		"\x00evil":     "_evil",
		"nul":          "_nul",
		"CON .txt":     "_CON .txt",
		"CONIN$":       "_CONIN$",
		"lpt9.tar.gz":  "_lpt9.tar.gz",
		"CONSOLE":      "CONSOLE",
		"a.txt::$DATA": "a.txt__$DATA",
		"a.txt:evil":   "a.txt_evil",
		"  lead":       "lead",
	}
	for in, want := range cases {
		if got := sanitizeComponent(in); got != want {
			t.Errorf("sanitizeComponent(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("à", 300) + ".mp4"
	if got := sanitizeComponent(long); len(got) > maxComponentLen || !strings.HasSuffix(got, ".mp4") {
		t.Errorf("long name not truncated safely: %d %q", len(got), got[len(got)-8:])
	}
	// The cut lands right after ".exe.": Windows would strip the dot and create an .exe that
	// isDangerous did not see.
	trailing := strings.Repeat("x", 175) + ".exe." + strings.Repeat("a", 20)
	if got := sanitizeComponent(trailing); strings.HasSuffix(got, ".") || !isDangerous(got) {
		t.Errorf("truncation left %q", got[len(got)-8:])
	}
	// Truncation followed by trimming must not expose a device name.
	if got := sanitizeComponent("CON" + strings.Repeat(" ", 200) + "b"); isReservedName(got) || strings.HasSuffix(got, " ") {
		t.Errorf("truncation produced %q", got)
	}
}

func info(name string, paths ...[]string) *metainfo.Info {
	in := &metainfo.Info{Name: name, PieceLength: 1 << 18}
	for _, p := range paths {
		in.Files = append(in.Files, metainfo.FileInfo{Path: p, Length: 1})
	}
	in.Pieces = make([]byte, 20)
	return in
}

func TestSafeRelPathStaysInside(t *testing.T) {
	root := t.TempDir()
	bad := [][]string{
		{"..", "..", "Windows", "evil.dll"},
		{"a", "..", "..", "x"},
		{`..\..\x`},
		{"C:", "Windows", "x"},
		{`\\server\share`, "x"},
		{"/", "etc", "passwd"},
	}
	in := info("..", bad...)
	for i := range in.Files {
		rel := safeRelPath(in, &in.Files[i])
		full := filepath.Join(root, rel)
		if !isInside(root, full) {
			t.Errorf("%v escaped: %s", in.Files[i].Path, rel)
		}
	}
}

func TestValidateInfoRejectsCollisions(t *testing.T) {
	root := t.TempDir()
	if err := validateInfo(info("t", []string{"A.txt"}, []string{"a.txt"}), root); err == nil {
		t.Error("case-insensitive collision accepted")
	}
	if err := validateInfo(info("t", []string{"name."}, []string{"name"}), root); err == nil {
		t.Error("trailing-dot collision accepted")
	}
	if err := validateInfo(info("t", []string{"a"}, []string{"a", "b"}), root); err == nil {
		t.Error("file/dir collision accepted")
	}
	if err := validateInfo(info("t", []string{"x", "ok.mkv"}, []string{"y.srt"}), root); err != nil {
		t.Errorf("valid torrent rejected: %v", err)
	}
	small := info("t", []string{"a"})
	small.PieceLength = 1024
	if err := validateInfo(small, root); err == nil {
		t.Error("tiny pieces accepted")
	}
}

func TestDangerousByRealExtension(t *testing.T) {
	disguised := sanitizeComponent("holiday‮gpj.exe")
	if !isDangerous(disguised) {
		t.Errorf("%q should be dangerous", disguised)
	}
	if isDangerous("movie.mkv") {
		t.Error("mkv flagged as dangerous")
	}
	if got := displayName("a‮b"); got != "a[U+202E]b" {
		t.Errorf("displayName = %q", got)
	}
}

func TestPublicIP(t *testing.T) {
	for _, s := range []string{"10.1.2.3", "192.168.1.1", "127.0.0.1", "169.254.1.1", "172.20.0.1", "100.64.1.1", "::1", "fe80::1", "fd00::1", "::ffff:192.168.1.1", "2001::1", "2002::1", "0.0.0.0", "224.0.0.1"} {
		if isPublicIP(netip.MustParseAddr(s)) {
			t.Errorf("%s considered public", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "93.158.213.92", "2606:4700::1111"} {
		if !isPublicIP(netip.MustParseAddr(s)) {
			t.Errorf("%s considered non-public", s)
		}
	}
}

func TestPeerRanger(t *testing.T) {
	r := peerRanger{}
	if _, blocked := r.Lookup(net.ParseIP("192.168.1.10")); !blocked {
		t.Error("LAN peer not blocked")
	}
	if _, blocked := r.Lookup(net.ParseIP("8.8.8.8")); blocked {
		t.Error("public peer blocked")
	}
	r.allowLAN = true
	if _, blocked := r.Lookup(net.ParseIP("192.168.1.10")); blocked {
		t.Error("LAN peer blocked with allowLAN")
	}
	if _, blocked := r.Lookup(net.ParseIP("127.0.0.1")); !blocked {
		t.Error("loopback allowed with allowLAN")
	}
}

func TestGuardedPacketConnBlocksLAN(t *testing.T) {
	pc, err := (&netPlan{}).listenPacket("udp", "")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if _, err := pc.WriteTo([]byte("x"), &net.UDPAddr{IP: net.ParseIP("192.168.1.1"), Port: 6969}); err != errBlocked {
		t.Errorf("UDP to LAN not blocked: %v", err)
	}
}

func TestParseMagnet(t *testing.T) {
	good := "magnet:?xt=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c&dn=Big+Buck+Bunny"
	if _, err := parseMagnet(good); err != nil {
		t.Errorf("valid magnet rejected: %v", err)
	}
	for _, bad := range []string{"http://x", "magnet:?dn=x", "magnet:?xt=urn:btih:" + strings.Repeat("a", 5000)} {
		if _, err := parseMagnet(bad); err == nil {
			t.Errorf("bad magnet accepted: %.40s", bad)
		}
	}
}

func TestUnlimitedLimiterHasTokens(t *testing.T) {
	e := &Engine{downLimit: rate.NewLimiter(rate.Inf, 0), upLimit: rate.NewLimiter(rate.Inf, 0)}
	e.applyLimits()
	time.Sleep(time.Millisecond)
	if e.downLimit.Tokens() <= 0 {
		t.Fatalf("unlimited download limiter has %v tokens: the client would never connect to peers", e.downLimit.Tokens())
	}
	e.settings.DownKBps = 100
	e.applyLimits()
	time.Sleep(time.Millisecond)
	if e.downLimit.Burst() < 16<<10 {
		t.Fatal("burst smaller than a BitTorrent chunk")
	}
}

// R1: with the VPN required but missing, no DNS query and no connection may leave.
func TestBlockedPlanFailsClosed(t *testing.T) {
	installResolverHook()
	prev := currentPlan.Load()
	currentPlan.Store(blockedPlan)
	defer currentPlan.Store(prev)

	if _, err := net.DefaultResolver.LookupHost(context.Background(), "example.com"); err == nil {
		t.Fatal("DNS lookup succeeded while the VPN is required but missing")
	}
	if _, err := blockedPlan.guardedDial(context.Background(), "tcp", "93.184.215.14:443"); err != errNoVPN {
		t.Fatalf("guardedDial = %v, want errNoVPN", err)
	}
	if _, err := blockedPlan.listenPacket("udp", ""); err != errNoVPN {
		t.Fatalf("listenPacket = %v, want errNoVPN", err)
	}
	if _, err := (tcpPeerDialer{plan: blockedPlan}).Dial(context.Background(), "93.184.215.14:6881"); err != errNoVPN {
		t.Fatalf("peer dial = %v, want errNoVPN", err)
	}
	if blockedPlan.bound() {
		t.Fatal("the blocked plan must not count as bound")
	}
}

// R2: with a VPN configured, the public IP check never runs without a bound plan, whatever the
// engine state.
func TestPublicIPRefusedWithoutVPN(t *testing.T) {
	for _, state := range []string{"error", "vpn-missing", "stopped"} {
		e := &Engine{state: state, settings: Settings{VPNAdapter: "Test VPN"}}
		if _, err := e.PublicIP(context.Background()); err == nil {
			t.Errorf("state %s: public IP check allowed outside the VPN", state)
		}
	}
}

// R9: the snapshot handed to the JSON encoder must not share memory with the engine.
func TestSnapshotIsACopy(t *testing.T) {
	e := &Engine{
		pending: []pendingAdd{{ID: "a"}, {ID: "b"}},
		views:   []TorrentView{{InfoHash: "x", Files: []FileView{{Path: "f"}}}},
	}
	s := e.Snapshot()
	e.pending[0].ID = "changed"
	e.views[0].Files[0].Path = "changed"
	if s.Pending[0].ID != "a" || s.Torrents[0].Files[0].Path != "f" {
		t.Fatal("snapshot aliases engine state")
	}
}
