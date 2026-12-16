// Package checks runs uptime checks (HTTP(S), TCP and ping) for both ormo-agent and
// ormo-probe. Every connection goes through a guarded dialer that checks the address
// actually dialled, on every hop including redirects, against a Policy.
package checks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Policy decides which addresses a check may connect to.
type Policy struct {
	external bool
	self     map[netip.Addr]bool
}

// AgentPolicy is for checks run by a machine's own agent: they exist to reach private
// targets (LAN, loopback, Tailscale), so only cloud metadata endpoints are refused.
func AgentPolicy() *Policy { return &Policy{} }

// ExternalPolicy is for Ormo's probes: only public unicast addresses, never the probe's
// own addresses, and no IPv6 zone ids.
func ExternalPolicy(self []netip.Addr) *Policy {
	p := &Policy{external: true, self: make(map[netip.Addr]bool, len(self))}
	for _, a := range self {
		p.self[a.WithZone("").Unmap()] = true
	}
	return p
}

// BlockedError is returned when the policy refuses an address.
type BlockedError struct{ Reason string }

func (e *BlockedError) Error() string { return e.Reason }

var errMetadata = &BlockedError{Reason: "Cloud metadata addresses are never checked"}
var errPrivate = &BlockedError{Reason: "Private or internal addresses can't be checked from Ormo's probes"}

// Cloud metadata endpoints: AWS/GCP/Azure/DO/Oracle (169.254.169.254), AWS over IPv6
// (fd00:ec2::254) and Alibaba (100.100.100.200).
var metadataV4 = []netip.Addr{
	netip.MustParseAddr("169.254.169.254"),
	netip.MustParseAddr("100.100.100.200"),
}
var metadataV6 = netip.MustParseAddr("fd00:ec2::254")

// The ranges the server's safe-request.ts refuses, plus all of NAT64 (both prefixes).
var blockedPrefixes = mustPrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
	"::/128", "::1/128", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001:db8::/32",
	"fc00::/7", "fe80::/10", "ff00::/8",
)

func mustPrefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

var (
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour      = netip.MustParsePrefix("2002::/16")
	teredo         = netip.MustParsePrefix("2001::/32")
	v4Compatible   = netip.MustParsePrefix("::/96")
	v4Translated   = netip.MustParsePrefix("::ffff:0:0:0/96")
)

// embeddedIPv4 lists the IPv4 addresses an IPv6 address can stand for: IPv4-mapped and
// translated forms, the deprecated IPv4-compatible form, NAT64 (RFC 6052, every prefix
// length the local-use /48 allows), 6to4 and Teredo.
func embeddedIPv4(a netip.Addr) []netip.Addr {
	if a.Is4() {
		return nil
	}
	if a.Is4In6() {
		return []netip.Addr{a.Unmap()}
	}
	b := a.As16()
	v4 := func(x0, x1, x2, x3 byte) netip.Addr { return netip.AddrFrom4([4]byte{x0, x1, x2, x3}) }
	var out []netip.Addr
	switch {
	case nat64WellKnown.Contains(a), v4Translated.Contains(a):
		out = append(out, v4(b[12], b[13], b[14], b[15]))
	case v4Compatible.Contains(a):
		if !a.IsUnspecified() && !a.IsLoopback() {
			out = append(out, v4(b[12], b[13], b[14], b[15]))
		}
	case nat64Local.Contains(a):
		out = append(out,
			v4(b[6], b[7], b[9], b[10]),    // /48
			v4(b[7], b[9], b[10], b[11]),   // /56
			v4(b[9], b[10], b[11], b[12]),  // /64
			v4(b[12], b[13], b[14], b[15]), // /96
		)
	case sixToFour.Contains(a):
		out = append(out, v4(b[2], b[3], b[4], b[5]))
	case teredo.Contains(a):
		out = append(out, v4(b[4], b[5], b[6], b[7]), v4(^b[12], ^b[13], ^b[14], ^b[15]))
	}
	return out
}

func isMetadata(a netip.Addr) bool {
	a = a.WithZone("")
	if a == metadataV6 {
		return true
	}
	cands := embeddedIPv4(a)
	if a.Is4() {
		cands = append(cands, a)
	}
	for _, c := range cands {
		for _, m := range metadataV4 {
			if c == m {
				return true
			}
		}
	}
	return false
}

func inBlockedRange(a netip.Addr) bool {
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Check returns a *BlockedError when the policy refuses the address.
func (p *Policy) Check(a netip.Addr) error {
	if !a.IsValid() {
		return &BlockedError{Reason: "Invalid address"}
	}
	if isMetadata(a) {
		return errMetadata
	}
	if p == nil || !p.external {
		return nil
	}
	if a.Zone() != "" {
		return errPrivate
	}
	a = a.Unmap()
	if inBlockedRange(a) || p.self[a] {
		return errPrivate
	}
	for _, v4 := range embeddedIPv4(a) {
		if inBlockedRange(v4) || p.self[v4] {
			return errPrivate
		}
	}
	return nil
}

// LookupFunc resolves a host name; tests swap it.
type LookupFunc func(ctx context.Context, host string) ([]netip.Addr, error)

func defaultLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// resolve returns the addresses for host, refusing the lot if any of them is blocked:
// a name that also points somewhere internal is refused outright, whichever answer
// would have been dialled first.
func (r *Runner) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if host == "" {
		return nil, errors.New("empty host")
	}
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		lookup := r.Lookup
		if lookup == nil {
			lookup = defaultLookup
		}
		addrs, err = lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(addrs) == 0 {
			return nil, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
		}
	}
	for _, a := range addrs {
		if err := r.policy().Check(a); err != nil {
			return nil, err
		}
	}
	return addrs, nil
}

// dial connects to host:port through the policy. The dialer's Control hook checks the
// address once more just before connect, so nothing reaches a socket unchecked.
func (r *Runner) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if r.BeforeDial != nil {
		if err := r.BeforeDial(); err != nil {
			return nil, err
		}
	}
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 {
		return nil, fmt.Errorf("invalid port %q", portStr)
	}
	addrs, err := r.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	policy := r.policy()
	d := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: -1,
		Control: func(_, addr string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(addr)
			if err != nil {
				return &BlockedError{Reason: "Unrecognised address"}
			}
			return policy.Check(ap.Addr())
		},
	}
	var lastErr error
	for _, a := range addrs {
		conn, err := d.DialContext(ctx, network, netip.AddrPortFrom(a, uint16(port)).String())
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// SelfAddrs lists this host's interface addresses, for ExternalPolicy.
func SelfAddrs() ([]netip.Addr, error) {
	ifAddrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, ia := range ifAddrs {
		if pfx, err := netip.ParsePrefix(ia.String()); err == nil {
			out = append(out, pfx.Addr())
		}
	}
	return out, nil
}
