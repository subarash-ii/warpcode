package warp

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

type resolverCall struct {
	network string
	host    string
}

type fakeResolver struct {
	mu    sync.Mutex
	addrs []netip.Addr
	err   error
	calls []resolverCall
}

func (f *fakeResolver) LookupNetIP(_ context.Context, network, host string) ([]netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, resolverCall{network: network, host: host})
	if f.err != nil {
		return nil, f.err
	}
	out := make([]netip.Addr, len(f.addrs))
	copy(out, f.addrs)
	return out, nil
}

func (f *fakeResolver) Calls() []resolverCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]resolverCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func TestDialContextPrefersIPv6ForHostname(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	var got []string
	backend.dialFn = func(_ context.Context, network, addr string) (net.Conn, error) {
		got = append(got, network+" "+addr)
		conn, peer := net.Pipe()
		_ = peer.Close()
		return conn, nil
	}
	p := newTestPool(backend, "")
	resolver := &fakeResolver{addrs: []netip.Addr{netip.MustParseAddr("2a09:bac1:7500:28::84:a1")}}
	p.resolver = resolver

	conn, err := p.DialContext(context.Background(), "tcp", "example.com:443")
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.Equal(t, []string{"tcp [2a09:bac1:7500:28::84:a1]:443"}, got)
	require.Equal(t, []resolverCall{{network: "ip6", host: "example.com"}}, resolver.Calls())
}

func TestDialContextTriesNextIPv6OnDialFailure(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	var got []string
	backend.dialFn = func(_ context.Context, network, addr string) (net.Conn, error) {
		got = append(got, network+" "+addr)
		if addr == "[2a09:bac1:7500:28::1]:443" {
			return nil, errors.New("first v6 unreachable")
		}
		conn, peer := net.Pipe()
		_ = peer.Close()
		return conn, nil
	}
	p := newTestPool(backend, "")
	p.resolver = &fakeResolver{addrs: []netip.Addr{
		netip.MustParseAddr("2a09:bac1:7500:28::1"),
		netip.MustParseAddr("2a09:bac1:7500:28::2"),
	}}

	conn, err := p.DialContext(context.Background(), "tcp", "example.com:443")
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.Equal(t, []string{
		"tcp [2a09:bac1:7500:28::1]:443",
		"tcp [2a09:bac1:7500:28::2]:443",
	}, got)
}

func TestDialContextFallsBackWhenAllIPv6DialsFail(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	var got []string
	backend.dialFn = func(_ context.Context, network, addr string) (net.Conn, error) {
		got = append(got, network+" "+addr)
		if addr == "[2a09:bac1:7500:28::1]:443" {
			return nil, errors.New("v6 unreachable")
		}
		conn, peer := net.Pipe()
		_ = peer.Close()
		return conn, nil
	}
	p := newTestPool(backend, "")
	p.resolver = &fakeResolver{addrs: []netip.Addr{netip.MustParseAddr("2a09:bac1:7500:28::1")}}

	conn, err := p.DialContext(context.Background(), "tcp", "example.com:443")
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.Equal(t, []string{
		"tcp [2a09:bac1:7500:28::1]:443",
		"tcp example.com:443",
	}, got)
}

func TestDialContextFallsBackWhenNoAAAA(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	var got []string
	backend.dialFn = func(_ context.Context, network, addr string) (net.Conn, error) {
		got = append(got, network+" "+addr)
		conn, peer := net.Pipe()
		_ = peer.Close()
		return conn, nil
	}
	p := newTestPool(backend, "")
	p.resolver = &fakeResolver{}

	conn, err := p.DialContext(context.Background(), "tcp", "example.com:443")
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.Equal(t, []string{"tcp example.com:443"}, got)
}

func TestDialContextFallsBackWhenResolverFails(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	var got []string
	backend.dialFn = func(_ context.Context, network, addr string) (net.Conn, error) {
		got = append(got, network+" "+addr)
		conn, peer := net.Pipe()
		_ = peer.Close()
		return conn, nil
	}
	p := newTestPool(backend, "")
	p.resolver = &fakeResolver{err: errors.New("dns failed")}

	conn, err := p.DialContext(context.Background(), "tcp", "example.com:443")
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.Equal(t, []string{"tcp example.com:443"}, got)
}

func TestDialContextBypassesResolverForLiteralTargets(t *testing.T) {
	for _, addr := range []string{"203.0.113.5:443", "[2a09:bac1:7500:28::1]:443"} {
		t.Run(addr, func(t *testing.T) {
			backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
			var got []string
			backend.dialFn = func(_ context.Context, network, target string) (net.Conn, error) {
				got = append(got, network+" "+target)
				conn, peer := net.Pipe()
				_ = peer.Close()
				return conn, nil
			}
			p := newTestPool(backend, "")
			resolver := &fakeResolver{err: errors.New("resolver must not be called")}
			p.resolver = resolver

			conn, err := p.DialContext(context.Background(), "tcp", addr)
			require.NoError(t, err)
			require.NoError(t, conn.Close())

			require.Equal(t, []string{"tcp " + addr}, got)
			require.Empty(t, resolver.Calls())
		})
	}
}

func TestDefaultResolverDialsDNSThroughPoolOverTCP(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	backend.dialFn = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("network down")
	}
	p := newTestPool(backend, "")

	_, err := p.DialContext(context.Background(), "tcp", "example.com:443")
	require.Error(t, err)

	backend.mu.Lock()
	calls := append([]string(nil), backend.dialCalls...)
	backend.mu.Unlock()
	require.Contains(t, calls, "tcp 1.1.1.1:53")
	require.Contains(t, calls, "tcp example.com:443")
}
