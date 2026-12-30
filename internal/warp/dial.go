package warp

import (
	"context"
	"net"
	"net/netip"
)

// ipResolver resolves hostnames to IP addresses. *net.Resolver satisfies it.
type ipResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// newTunnelResolver returns a resolver that sends DNS queries to 1.1.1.1:53
// over TCP through the supplied tunnel dialer so lookups do not leak outside
// the WARP tunnel.
func newTunnelResolver(dial func(ctx context.Context, network, addr string) (net.Conn, error)) ipResolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx, "tcp", "1.1.1.1:53")
		},
	}
}

// dialIPv6First resolves AAAA records for hostname targets through the tunnel
// and dials the resolved IPv6 literals first. Literal IP targets bypass
// resolution. If no AAAA record exists, resolution fails, or every IPv6 dial
// fails, it falls back to the original host:port target.
func (p *Pool) dialIPv6First(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return p.backend.DialContext(ctx, network, addr)
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return p.backend.DialContext(ctx, network, addr)
	}

	if p.resolver != nil {
		addrs, lookupErr := p.resolver.LookupNetIP(ctx, "ip6", host)
		if lookupErr == nil {
			for _, ip := range addrs {
				ip = ip.Unmap()
				if !ip.Is6() {
					continue
				}
				conn, dialErr := p.backend.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
			}
		}
	}

	return p.backend.DialContext(ctx, network, addr)
}
