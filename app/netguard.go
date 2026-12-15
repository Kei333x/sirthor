package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/anacrolix/torrent/iplist"
	"golang.org/x/sys/windows"
)

// errBlocked is returned for destinations the app refuses to contact.
var errBlocked = errors.New("destination blocked (local network or non-public address)")

var nonPublicPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"::/128", "::1/128", "::ffff:0:0/96", "64:ff9b::/96", "100::/64", "2001::/32",
		"2001:db8::/32", "2002::/16", "fc00::/7", "fe80::/10", "ff00::/8",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// isPublicIP reports whether ip is a globally routable unicast address. 2001::/32 (Teredo) and
// 2002::/16 (6to4) are excluded because they tunnel IPv6 outside the VPN.
func isPublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// peerRanger is the client's IPBlocklist: non-public addresses (unless LAN peers are allowed)
// plus an optional user blocklist file.
type peerRanger struct {
	allowLAN bool
	user     iplist.Ranger
}

// peerAddrAllowed reports whether a peer at a may be contacted: public addresses always, private
// and link-local ones only when the user allows LAN peers. Loopback, CGNAT and multicast never.
func peerAddrAllowed(a netip.Addr, allowLAN bool) bool {
	a = a.Unmap()
	return isPublicIP(a) || (allowLAN && (a.IsPrivate() || a.IsLinkLocalUnicast()))
}

func (r peerRanger) Lookup(ip net.IP) (iplist.Range, bool) {
	if a, ok := netip.AddrFromSlice(ip); ok {
		if !peerAddrAllowed(a, r.allowLAN) {
			return iplist.Range{First: ip, Last: ip, Description: "non-public"}, true
		}
	} else {
		return iplist.Range{Description: "invalid IP"}, true
	}
	if r.user != nil {
		return r.user.Lookup(ip)
	}
	return iplist.Range{}, false
}

func (r peerRanger) NumRanges() int {
	n := len(nonPublicPrefixes)
	if r.user != nil {
		n += r.user.NumRanges()
	}
	return n
}

func loadBlocklist(path string) (iplist.Ranger, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return iplist.NewFromReader(f)
}

// adapter describes one network interface as Windows reports it.
type adapter struct {
	Name    string       `json:"name"`
	Desc    string       `json:"desc"`
	Index   uint32       `json:"-"`
	Up      bool         `json:"up"`
	IPv4    []netip.Addr `json:"-"`
	DNS     []netip.Addr `json:"-"`
	Address string       `json:"address"`
	LikeVPN bool         `json:"likeVpn"`
}

func listAdapters() ([]adapter, error) {
	size := uint32(16 << 10)
	var buf []byte
	for range 4 {
		buf = make([]byte, size)
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, windows.GAA_FLAG_SKIP_ANYCAST|windows.GAA_FLAG_SKIP_MULTICAST, 0,
			(*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])), &size)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_BUFFER_OVERFLOW) {
			return nil, err
		}
		buf = nil
	}
	if buf == nil {
		return nil, errors.New("GetAdaptersAddresses: buffer")
	}
	var out []adapter
	for aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); aa != nil; aa = aa.Next {
		if aa.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK {
			continue
		}
		a := adapter{
			Name:  windows.UTF16PtrToString(aa.FriendlyName),
			Desc:  windows.UTF16PtrToString(aa.Description),
			Index: aa.IfIndex,
			Up:    aa.OperStatus == windows.IfOperStatusUp,
		}
		for u := aa.FirstUnicastAddress; u != nil; u = u.Next {
			if ip, ok := sockaddrIP(u.Address); ok && ip.Is4() {
				a.IPv4 = append(a.IPv4, ip)
			}
		}
		for d := aa.FirstDnsServerAddress; d != nil; d = d.Next {
			if ip, ok := sockaddrIP(d.Address); ok && ip.Is4() {
				a.DNS = append(a.DNS, ip)
			}
		}
		if len(a.IPv4) > 0 {
			a.Address = a.IPv4[0].String()
		}
		a.LikeVPN = looksLikeVPN(a.Name + " " + a.Desc)
		out = append(out, a)
	}
	return out, nil
}

func sockaddrIP(sa windows.SocketAddress) (netip.Addr, bool) {
	if sa.Sockaddr == nil {
		return netip.Addr{}, false
	}
	switch sa.Sockaddr.Addr.Family {
	case windows.AF_INET:
		p := (*windows.RawSockaddrInet4)(unsafe.Pointer(sa.Sockaddr))
		return netip.AddrFrom4(p.Addr), true
	case windows.AF_INET6:
		p := (*windows.RawSockaddrInet6)(unsafe.Pointer(sa.Sockaddr))
		return netip.AddrFrom16(p.Addr), true
	}
	return netip.Addr{}, false
}

// looksLikeVPN is only a hint for the settings list; the user picks the adapter explicitly.
func looksLikeVPN(s string) bool {
	s = strings.ToLower(s)
	for _, k := range []string{"wireguard", "wintun", "tap-", "tap ", "tun", "openvpn", "proton", "nordlynx", "mullvad", "vpn", "surfshark"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

func findAdapter(name string) (adapter, bool) {
	list, err := listAdapters()
	if err != nil {
		return adapter{}, false
	}
	for _, a := range list {
		if a.Name == name {
			return a, true
		}
	}
	return adapter{}, false
}

// netPlan says where outgoing traffic must leave from. A zero plan means "no kill-switch".
type netPlan struct {
	bindIP  netip.Addr // IPv4 of the VPN adapter
	ifIndex uint32
	dns     []netip.Addr // DNS servers of the VPN adapter
	blocked bool         // the VPN is required but not available: nothing may leave
	// retired is set when the client using this plan is stopped. Its tracker announces and
	// pending dials can outlive Close by several seconds, and must not leave through an old
	// route once the VPN changed or vanished.
	retired atomic.Bool
}

// refuses reports whether nothing may leave through this plan any more.
func (p *netPlan) refuses() bool { return p.blocked || p.retired.Load() }

// errNoVPN is returned by every network path while the required VPN is missing.
var errNoVPN = errors.New("VPN not active: no connections allowed")

// blockedPlan fails every connection and DNS query. It is distinct from an unbound plan, which
// means "no kill-switch" and uses the default route.
var blockedPlan = &netPlan{blocked: true}

func (p *netPlan) bound() bool { return p != nil && p.bindIP.IsValid() }

// currentPlan is read by the process-wide resolver hook.
var currentPlan atomic.Pointer[netPlan]

const ipUnicastIF = 31 // IP_UNICAST_IF

// control binds a socket to the VPN interface index in addition to its source address, so Windows
// cannot route it through another adapter.
func (p *netPlan) control(network, address string, c syscall.RawConn) error {
	if !p.bound() {
		return nil
	}
	var serr error
	err := c.Control(func(fd uintptr) {
		// IP_UNICAST_IF takes the interface index in network byte order.
		idx := p.ifIndex
		be := idx>>24 | (idx>>8)&0xff00 | (idx<<8)&0xff0000 | idx<<24
		serr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, ipUnicastIF, int(be))
	})
	if err != nil {
		return err
	}
	return serr
}

func (p *netPlan) dialer() *net.Dialer {
	d := &net.Dialer{Timeout: 20 * time.Second, FallbackDelay: -1}
	if p.bound() {
		d.LocalAddr = &net.TCPAddr{IP: p.bindIP.AsSlice()}
		d.Control = p.control
	}
	return d
}

// guardedDial is used for HTTP trackers, web seeds and metadata sources. It resolves names
// itself (IPv4 only), refuses non-public destinations and binds to the VPN when required.
func (p *netPlan) guardedDial(ctx context.Context, network, addr string) (net.Conn, error) {
	if p.refuses() {
		return nil, errNoVPN
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := resolve4(ctx, host)
	if err != nil {
		return nil, err
	}
	d := p.dialer()
	if p.bound() {
		d.LocalAddr = &net.TCPAddr{IP: p.bindIP.AsSlice()}
	}
	var lastErr error = errBlocked
	for _, ip := range ips {
		if !isPublicIP(ip) {
			continue
		}
		if p.retired.Load() {
			return nil, errNoVPN // retired while resolving
		}
		c, err := d.DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func resolve4(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if !ip.Unmap().Is4() {
			return nil, errBlocked // IPv6 is disabled to avoid leaks outside an IPv4 VPN
		}
		return []netip.Addr{ip.Unmap()}, nil
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
}

// listenPacket is used for UDP trackers. The returned socket refuses to send to non-public
// addresses, and is bound to the VPN when required.
func (p *netPlan) listenPacket(network, addr string) (net.PacketConn, error) {
	if p.refuses() {
		return nil, errNoVPN
	}
	lc := net.ListenConfig{}
	local := ":0"
	if p.bound() {
		lc.Control = p.control
		local = net.JoinHostPort(p.bindIP.String(), "0")
	}
	pc, err := lc.ListenPacket(context.Background(), "udp4", local)
	if err != nil {
		return nil, err
	}
	return guardedPacketConn{PacketConn: pc, plan: p}, nil
}

type guardedPacketConn struct {
	net.PacketConn
	plan *netPlan
}

func (g guardedPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if g.plan.refuses() {
		return 0, errNoVPN
	}
	ua, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, errBlocked
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	if !ok || !ip.Unmap().Is4() || !isPublicIP(ip) {
		return 0, errBlocked
	}
	return g.PacketConn.WriteTo(b, addr)
}

// tcpPeerDialer replaces the library's own peer dialers when the kill-switch is on, because the
// library does not bind outgoing TCP peer connections to the listen address. It applies the same
// address filter as peerRanger itself, so a gap in the client's blocklist checks cannot reach the
// LAN or loopback.
type tcpPeerDialer struct {
	plan     *netPlan
	allowLAN bool
}

func (d tcpPeerDialer) Dial(ctx context.Context, addr string) (net.Conn, error) {
	if d.plan.refuses() {
		return nil, errNoVPN
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Unmap().Is4() || !peerAddrAllowed(ip, d.allowLAN) {
		return nil, errBlocked
	}
	if _, err := strconv.Atoi(port); err != nil {
		return nil, err
	}
	return d.plan.dialer().DialContext(ctx, "tcp4", addr)
}

func (d tcpPeerDialer) DialerNetwork() string { return "tcp4" }

// installResolverHook routes every DNS query of the process through the current plan: with the
// kill-switch on, queries leave from the VPN address towards the VPN's own DNS servers.
func installResolverHook() {
	net.DefaultResolver.PreferGo = true
	net.DefaultResolver.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		p := currentPlan.Load()
		if p != nil && p.blocked {
			return nil, errNoVPN
		}
		if !p.bound() {
			var d net.Dialer
			return d.DialContext(ctx, network, address)
		}
		target := address
		if len(p.dns) > 0 {
			target = net.JoinHostPort(p.dns[0].String(), "53")
		}
		host, _, _ := net.SplitHostPort(target)
		if ip, err := netip.ParseAddr(host); err != nil || !ip.Unmap().Is4() {
			return nil, fmt.Errorf("DNS %s not reachable through the IPv4 VPN", target)
		}
		d := p.dialer()
		netw := "udp4"
		if network == "tcp" || network == "tcp4" || network == "tcp6" {
			netw = "tcp4"
		} else {
			d.LocalAddr = &net.UDPAddr{IP: p.bindIP.AsSlice()}
		}
		return d.DialContext(ctx, netw, target)
	}
}
