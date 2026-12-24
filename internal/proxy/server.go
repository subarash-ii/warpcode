// Package proxy implements the loopback HTTP forward proxy used by OpenCode.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/subarash-ii/warpcode/internal/config"
)

// DialContextFunc opens an outbound connection for the proxy. It has the
// same shape as net.Dialer.DialContext and warp.Manager.DialContext.
type DialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Options configures optional Server behavior.
type Options struct {
	// AllowNonLoopback permits binding the proxy to a non-loopback address.
	AllowNonLoopback bool
	// DialContext opens every outbound connection. When nil, a default
	// net.Dialer is used (direct egress).
	DialContext DialContextFunc
}

// Server is the loopback HTTP forward proxy. It handles plain HTTP requests
// via http.Transport.RoundTrip and opaque CONNECT tunnels via Hijack.
type Server struct {
	cfg       config.ProxyConfig
	opts      Options
	dial      DialContextFunc
	transport *http.Transport
	http      *http.Server

	mu           sync.Mutex
	shuttingDown bool
	tunnels      map[*tunnelConn]struct{}
	tunnelsWG    sync.WaitGroup
}

type tunnelConn struct {
	client   net.Conn
	upstream net.Conn
}

// New creates a proxy server from cfg and opts. Call Listen to bind the
// listener and Serve to start serving requests.
func New(cfg config.ProxyConfig, opts Options) *Server {
	dial := opts.DialContext
	if dial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		dial = d.DialContext
	}
	transport := &http.Transport{
		DialContext:           dial,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
	}
	s := &Server{
		cfg:       cfg,
		opts:      opts,
		dial:      dial,
		transport: transport,
		tunnels:   make(map[*tunnelConn]struct{}),
	}
	s.http = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

// Listen validates that cfg.ListenAddr is a loopback address (unless
// AllowNonLoopback is set) and binds a TCP listener on it.
func (s *Server) Listen() (net.Listener, error) {
	if err := checkLoopback(s.cfg.ListenAddr, s.opts.AllowNonLoopback); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("proxy listen %s: %w", s.cfg.ListenAddr, err)
	}
	return ln, nil
}

// Serve serves proxy requests on ln until ctx is canceled, then gracefully
// shuts down within cfg.DrainTimeout. It returns nil after a clean shutdown.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	serveErr := make(chan error, 1)
	go func() {
		err := s.http.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	s.mu.Lock()
	s.shuttingDown = true
	s.mu.Unlock()

	drainCtx, cancel := context.WithTimeout(context.Background(), s.cfg.DrainTimeout)
	defer cancel()

	shutdownErr := s.http.Shutdown(drainCtx)
	tunnelErr := s.waitTunnels(drainCtx)
	if err := errors.Join(shutdownErr, tunnelErr); err != nil {
		_ = s.http.Close()
		return fmt.Errorf("proxy shutdown: %w", err)
	}
	s.transport.CloseIdleConnections()
	return <-serveErr
}

func (s *Server) registerTunnel(client, upstream net.Conn) (*tunnelConn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shuttingDown {
		return nil, false
	}
	tr := &tunnelConn{client: client, upstream: upstream}
	s.tunnels[tr] = struct{}{}
	s.tunnelsWG.Add(1)
	return tr, true
}

func (s *Server) unregisterTunnel(tr *tunnelConn) {
	s.mu.Lock()
	delete(s.tunnels, tr)
	s.mu.Unlock()
	s.tunnelsWG.Done()
}

func (s *Server) waitTunnels(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.tunnelsWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.closeTunnels()
		<-done
		return ctx.Err()
	}
}

func (s *Server) closeTunnels() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for tr := range s.tunnels {
		_ = tr.client.Close()
		_ = tr.upstream.Close()
	}
}

// ServeHTTP handles plain HTTP forward-proxy requests and CONNECT tunnels.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		s.handleConnect(w, r)
		return
	}
	s.handleHTTP(w, r)
}

func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil || r.URL.Scheme == "" || r.URL.Host == "" {
		http.Error(w, "proxy requests require an absolute URL", http.StatusBadRequest)
		return
	}

	out := r.Clone(r.Context())
	out.RequestURI = ""
	removeHopByHopHeaders(out.Header)

	resp, err := s.transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	removeHopByHopHeaders(resp.Header)
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	target := r.Host
	if target == "" && r.URL != nil {
		target = r.URL.Host
	}
	if target == "" {
		http.Error(w, "CONNECT request missing target", http.StatusBadRequest)
		return
	}

	upstream, err := s.dial(r.Context(), "tcp", target)
	if err != nil {
		http.Error(w, "upstream dial failed", http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, rw, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	_ = clientConn.SetDeadline(time.Time{})

	tr, ok := s.registerTunnel(clientConn, upstream)
	if !ok {
		_ = clientConn.Close()
		_ = upstream.Close()
		return
	}
	defer s.unregisterTunnel(tr)

	if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = clientConn.Close()
		_ = upstream.Close()
		return
	}
	if err := rw.Flush(); err != nil {
		_ = clientConn.Close()
		_ = upstream.Close()
		return
	}
	tunnel(clientConn, rw.Reader, upstream)
}

// tunnel copies bytes in both directions between client and upstream until
// either side closes, then tears both connections down.
func tunnel(client net.Conn, clientReader io.Reader, upstream net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(upstream, clientReader)
		if closer, ok := upstream.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		} else {
			_ = upstream.Close()
		}
	}()
	_, _ = io.Copy(client, upstream)
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// removeHopByHopHeaders strips headers that apply only to a single transport
// hop, including any headers nominated by Connection.
func removeHopByHopHeaders(h http.Header) {
	for _, value := range h.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range hopByHopHeaders {
		h.Del(name)
	}
}

func copyHeaders(dst, src http.Header) {
	for key, values := range src {
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func checkLoopback(addr string, allowNonLoopback bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid proxy listen_addr %q: %w", addr, err)
	}
	if allowNonLoopback {
		return nil
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("proxy listen_addr %q is not a loopback address; pass --allow-non-loopback to override", addr)
}
