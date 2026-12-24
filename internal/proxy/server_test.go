package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/config"
)

func startProxy(t *testing.T, opts Options) string {
	t.Helper()
	srv := New(config.ProxyConfig{
		ListenAddr:   "127.0.0.1:0",
		DrainTimeout: 2 * time.Second,
	}, opts)
	ln, err := srv.Listen()
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("proxy did not shut down")
		}
	})
	return ln.Addr().String()
}

func proxyURL(t *testing.T, addr string) *url.URL {
	t.Helper()
	u, err := url.Parse("http://" + addr)
	require.NoError(t, err)
	return u
}

func TestPlainHTTPForward(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "plain-ok")
	}))
	t.Cleanup(upstream.Close)

	dialed := make(chan string, 1)
	proxyAddr := startProxy(t, Options{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			select {
			case dialed <- addr:
			default:
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	})

	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL(t, proxyAddr))}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}

	resp, err := client.Get(upstream.URL)
	require.NoError(t, err)
	body, readErr := io.ReadAll(resp.Body)
	require.NoError(t, readErr)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "plain-ok", string(body))

	upstreamURL, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	select {
	case addr := <-dialed:
		require.Equal(t, upstreamURL.Host, addr)
	case <-time.After(time.Second):
		t.Fatal("injected DialContext was not used")
	}
}

func TestConnectTunnel(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "tls-ok")
	}))
	t.Cleanup(upstream.Close)

	proxyAddr := startProxy(t, Options{})

	transport := upstream.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxyURL(t, proxyAddr))
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}

	resp, err := client.Get(upstream.URL)
	require.NoError(t, err)
	body, readErr := io.ReadAll(resp.Body)
	require.NoError(t, readErr)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "tls-ok", string(body))
}

func TestParallelConnectTunnels(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)

	var dials atomic.Int64
	proxyAddr := startProxy(t, Options{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	})

	transport := upstream.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxyURL(t, proxyAddr))
	transport.DisableKeepAlives = true
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}

	const requests = 50
	var wg sync.WaitGroup
	errs := make(chan error, requests)
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(upstream.URL)
			if err != nil {
				errs <- err
				return
			}
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				errs <- readErr
				return
			}
			if resp.StatusCode != http.StatusOK || string(body) != "ok" {
				errs <- fmt.Errorf("unexpected response: status=%d body=%q", resp.StatusCode, body)
			}
		}()
	}
	wg.Wait()
	close(errs)

	var failures []error
	for err := range errs {
		failures = append(failures, err)
	}
	require.Empty(t, failures)
	require.Equal(t, int64(requests), dials.Load())
}

func TestListenRejectsNonLoopback(t *testing.T) {
	srv := New(config.ProxyConfig{
		ListenAddr:   "0.0.0.0:0",
		DrainTimeout: time.Second,
	}, Options{})

	ln, err := srv.Listen()
	require.Error(t, err)
	require.Nil(t, ln)
	require.Contains(t, err.Error(), "loopback")
}

func TestListenAllowsNonLoopbackWhenEnabled(t *testing.T) {
	srv := New(config.ProxyConfig{
		ListenAddr:   "0.0.0.0:0",
		DrainTimeout: time.Second,
	}, Options{AllowNonLoopback: true})

	ln, err := srv.Listen()
	require.NoError(t, err)
	require.NotNil(t, ln)
	require.NoError(t, ln.Close())
}

func TestServeStopsOnContextCancel(t *testing.T) {
	srv := New(config.ProxyConfig{
		ListenAddr:   "127.0.0.1:0",
		DrainTimeout: time.Second,
	}, Options{})
	ln, err := srv.Listen()
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("proxy did not stop after context cancellation")
	}

	_, err = net.DialTimeout("tcp", ln.Addr().String(), 200*time.Millisecond)
	require.Error(t, err)
}

type runningProxy struct {
	addr   string
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

func launchProxy(t *testing.T, drain time.Duration) *runningProxy {
	t.Helper()
	srv := New(config.ProxyConfig{
		ListenAddr:   "127.0.0.1:0",
		DrainTimeout: drain,
	}, Options{})
	ln, err := srv.Listen()
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	rp := &runningProxy{
		addr:   ln.Addr().String(),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go func() {
		rp.err = srv.Serve(ctx, ln)
		close(rp.done)
	}()
	t.Cleanup(func() {
		cancel()
		<-rp.done
	})
	return rp
}

func (p *runningProxy) wait(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case <-p.done:
		return p.err
	case <-time.After(timeout):
		t.Fatal("proxy did not stop")
		return nil
	}
}

// startDiscardServer listens on loopback and drains every accepted
// connection until the client closes it.
func startDiscardServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var (
		mu         sync.Mutex
		conns      = map[net.Conn]struct{}{}
		wg         sync.WaitGroup
		acceptDone = make(chan struct{})
	)
	go func() {
		defer close(acceptDone)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns[conn] = struct{}{}
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					mu.Lock()
					delete(conns, conn)
					mu.Unlock()
					_ = conn.Close()
				}()
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-acceptDone
		mu.Lock()
		for conn := range conns {
			_ = conn.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return ln.Addr().String()
}

func openTunnel(t *testing.T, proxyAddr, target string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", proxyAddr)
	require.NoError(t, err)
	_, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	require.NoError(t, err)

	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1 200 Connection Established\r\n", status)
	for {
		line, err := br.ReadString('\n')
		require.NoError(t, err)
		if line == "\r\n" {
			break
		}
	}
	return conn
}

func TestServeDrainsActiveTunnel(t *testing.T) {
	target := startDiscardServer(t)
	rp := launchProxy(t, 2*time.Second)
	clientConn := openTunnel(t, rp.addr, target)

	rp.cancel()
	select {
	case <-rp.done:
		t.Fatalf("proxy shut down with active tunnel: %v", rp.err)
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, clientConn.Close())
	require.NoError(t, rp.wait(t, 3*time.Second))
}

func TestServeForceClosesTunnelsAfterDrainTimeout(t *testing.T) {
	target := startDiscardServer(t)
	rp := launchProxy(t, 100*time.Millisecond)
	clientConn := openTunnel(t, rp.addr, target)

	rp.cancel()
	require.Error(t, rp.wait(t, 3*time.Second))

	require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(time.Second)))
	_, err := clientConn.Read(make([]byte, 1))
	require.Error(t, err)
	require.NoError(t, clientConn.Close())
}
