package main

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// After stopLocked the old client keeps announcing for a while: every path of its plan must
// fail closed, including sockets opened before the plan was retired.
func TestRetiredPlanFailsClosed(t *testing.T) {
	p := &netPlan{}
	pc, err := p.listenPacket("udp", "")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	p.retired.Store(true)

	if _, err := p.guardedDial(context.Background(), "tcp", "93.184.215.14:443"); err != errNoVPN {
		t.Errorf("guardedDial = %v, want errNoVPN", err)
	}
	if _, err := p.listenPacket("udp", ""); err != errNoVPN {
		t.Errorf("listenPacket = %v, want errNoVPN", err)
	}
	if _, err := (tcpPeerDialer{plan: p}).Dial(context.Background(), "93.184.215.14:6881"); err != errNoVPN {
		t.Errorf("peer dial = %v, want errNoVPN", err)
	}
	if _, err := pc.WriteTo([]byte("x"), &net.UDPAddr{IP: net.ParseIP("8.8.8.8"), Port: 9}); err != errNoVPN {
		t.Errorf("WriteTo on an open socket = %v, want errNoVPN", err)
	}
}

func TestLooksLikeVPN(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"WireGuard Tunnel", true}, {"Wintun Userspace Tunnel", true}, {"TAP-Windows Adapter V9", true},
		{"OpenVPN Data Channel Offload", true}, {"ProtonVPN", true}, {"NordLynx", true},
		{"Mullvad", true}, {"Surfshark Tun", true}, {"MyVPN", true},
		{"Ethernet", false}, {"Intel(R) Wi-Fi 6 AX201", false}, {"Realtek PCIe GbE", false}, {"", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := looksLikeVPN(tt.name); got != tt.want {
				t.Errorf("looksLikeVPN(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestLoadBlocklist(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if r, err := loadBlocklist(""); r != nil || err != nil {
		t.Errorf("empty path = %v, %v; want nil, nil", r, err)
	}
	if _, err := loadBlocklist(filepath.Join(dir, "missing.txt")); err == nil {
		t.Error("missing file accepted")
	}
	r, err := loadBlocklist(write("empty.txt", ""))
	if err != nil {
		t.Fatalf("empty file: %v", err)
	}
	if _, ok := r.Lookup(net.ParseIP("8.8.8.8")); ok {
		t.Error("empty blocklist blocks an address")
	}
	r, err = loadBlocklist(write("good.txt", "# comment\n\nbad:1.2.3.0-1.2.3.255\r\n"))
	if err != nil {
		t.Fatalf("good file: %v", err)
	}
	if _, ok := r.Lookup(net.ParseIP("1.2.3.4")); !ok {
		t.Error("listed address not blocked")
	}
	if _, ok := r.Lookup(net.ParseIP("1.2.4.4")); ok {
		t.Error("unlisted address blocked")
	}
	for name, body := range map[string]string{
		"garbage":  "this is not a range\nneither\n",
		"noip":     "x:999.1.1.1-2.2.2.2\n",
		"nocolon":  "1.2.3.4-1.2.3.5\n",
		"binary":   "\x00\xff\xfe\n\x00",
		"longline": strings.Repeat("a", 1<<20) + "\n",
	} {
		func() {
			defer func() {
				if v := recover(); v != nil {
					t.Errorf("%s: panic %v", name, v)
				}
			}()
			if r, err := loadBlocklist(write(name, body)); err == nil && r == nil {
				t.Errorf("%s: nil ranger without error", name)
			}
		}()
	}
}

var nonPublicTargets = []string{
	"127.0.0.1", "127.255.255.254", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254",
	"100.64.0.1", "100.127.255.254", "224.0.0.251", "239.255.255.250", "255.255.255.255", "0.0.0.0",
}

func TestGuardedDialRefusesNonPublic(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			c.Close()
			accepted <- struct{}{}
		}
	}()

	p := &netPlan{}
	targets := []string{ln.Addr().String(), "[::1]:80", "[fe80::1]:80", "[2606:4700:4700::1111]:443", "[::ffff:127.0.0.1]:80"}
	for _, ip := range nonPublicTargets {
		targets = append(targets, net.JoinHostPort(ip, "80"))
	}
	for _, addr := range targets {
		t.Run(addr, func(t *testing.T) {
			c, err := p.guardedDial(context.Background(), "tcp", addr)
			if err == nil {
				c.Close()
				t.Fatal("dial succeeded")
			}
			if err != errBlocked {
				t.Errorf("err = %v, want errBlocked", err)
			}
		})
	}
	select {
	case <-accepted:
		t.Error("the loopback listener received a connection")
	default:
	}
}

func TestGuardedDialBadAddress(t *testing.T) {
	for _, addr := range []string{"", "nohost", "127.0.0.1", "[::1"} {
		if _, err := (&netPlan{}).guardedDial(context.Background(), "tcp", addr); err == nil {
			t.Errorf("%q accepted", addr)
		}
	}
}

func TestTCPPeerDialerRefusesIPv6AndNames(t *testing.T) {
	d := tcpPeerDialer{plan: &netPlan{}}
	for _, addr := range []string{"[::1]:80", "[2606:4700:4700::1111]:443", "localhost:80", "example.com:80", "bad"} {
		if c, err := d.Dial(context.Background(), addr); err == nil {
			c.Close()
			t.Errorf("%q: dial succeeded", addr)
		}
	}
	if d.DialerNetwork() != "tcp4" {
		t.Errorf("DialerNetwork = %q", d.DialerNetwork())
	}
}

// The peer dialer filters on its own, without relying on peerRanger being consulted first.
func TestTCPPeerDialerRefusesNonPublic(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			c.Close()
			accepted <- struct{}{}
		}
	}()

	d := tcpPeerDialer{plan: &netPlan{}}
	targets := []string{ln.Addr().String(), "[::ffff:127.0.0.1]:80", "[::ffff:192.168.1.1]:80"}
	for _, ip := range nonPublicTargets {
		targets = append(targets, net.JoinHostPort(ip, "6881"))
	}
	for _, addr := range targets {
		t.Run(addr, func(t *testing.T) {
			c, err := d.Dial(context.Background(), addr)
			if err == nil {
				c.Close()
				t.Fatal("dial succeeded")
			}
			if err != errBlocked {
				t.Errorf("err = %v, want errBlocked", err)
			}
		})
	}
	select {
	case <-accepted:
		t.Error("the loopback listener received a connection")
	default:
	}
}

// With LAN peers allowed, private and link-local peers pass the filter, everything else that is
// not public is still refused. A cancelled context keeps the allowed dials off the network.
func TestTCPPeerDialerAllowLAN(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tt := range []struct {
		addr     string
		allowLAN bool
		blocked  bool
	}{
		{"93.184.215.14:6881", false, false},
		{"93.184.215.14:6881", true, false},
		{"192.168.1.1:6881", false, true},
		{"192.168.1.1:6881", true, false},
		{"10.1.2.3:6881", true, false},
		{"169.254.1.1:6881", true, false},
		{"127.0.0.1:6881", true, true},
		{"100.64.0.1:6881", true, true},
		{"224.0.0.251:6881", true, true},
		{"255.255.255.255:6881", true, true},
		{"0.0.0.0:6881", true, true},
		{"[fe80::1]:6881", true, true},
	} {
		d := tcpPeerDialer{plan: &netPlan{}, allowLAN: tt.allowLAN}
		c, err := d.Dial(ctx, tt.addr)
		if c != nil {
			c.Close()
		}
		if got := err == errBlocked; got != tt.blocked {
			t.Errorf("%s allowLAN=%v: err = %v, want blocked=%v", tt.addr, tt.allowLAN, err, tt.blocked)
		}
		if !tt.blocked && err == nil {
			t.Errorf("%s: dial with a cancelled context succeeded", tt.addr)
		}
	}
}

func TestPeerRangerCoversNonPublicTargets(t *testing.T) {
	r := peerRanger{}
	for _, s := range append([]string{"::1", "fe80::1"}, nonPublicTargets...) {
		if _, blocked := r.Lookup(net.ParseIP(s)); !blocked {
			t.Errorf("%s not blocked by peerRanger", s)
		}
	}
	if _, blocked := r.Lookup(net.ParseIP("93.184.215.14")); blocked {
		t.Error("public address blocked")
	}
}

func TestIsPublicIP(t *testing.T) {
	for _, s := range append([]string{"::1", "fe80::1", "fd00::1", "2001::1", "2002::1", "::ffff:10.0.0.1", "::"}, nonPublicTargets...) {
		if isPublicIP(netip.MustParseAddr(s)) {
			t.Errorf("%s reported public", s)
		}
	}
	if isPublicIP(netip.Addr{}) {
		t.Error("invalid address reported public")
	}
	for _, s := range []string{"8.8.8.8", "93.184.215.14", "100.63.255.255", "100.128.0.0", "2606:4700:4700::1111"} {
		if !isPublicIP(netip.MustParseAddr(s)) {
			t.Errorf("%s reported non-public", s)
		}
	}
}
