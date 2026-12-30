package warp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	warppool "github.com/mzzsfy/warp-pool"
)

const (
	defaultVerifyURL   = "https://[2606:4700:4700::1111]/cdn-cgi/trace"
	defaultPollPeriod  = 100 * time.Millisecond
	defaultHealthLimit = 15 * time.Second
)

// Options configures the warp-pool-backed tunnel manager.
type Options struct {
	// PoolSize is the number of active tunnels kept by the underlying pool.
	PoolSize int
	// StateDir is the directory used by warp-pool for tunnel registration
	// state. Empty uses the library default.
	StateDir string
	// ListenBase is the loopback listener address base for warp-pool's local
	// proxy listeners. Empty uses the library default.
	ListenBase string
	// VerifyURL is fetched through the pool by Health. Empty uses the
	// Cloudflare trace endpoint.
	VerifyURL string
}

// tunnelStatus is the backend-neutral tunnel state used by Pool.
type tunnelStatus int

const (
	statusProbing tunnelStatus = iota
	statusNormal
	statusDraining
	statusDisabled
)

// backendInstance is a point-in-time view of one tunnel in the backend pool.
type backendInstance struct {
	ID     string
	Status tunnelStatus
	IP     string
}

// backend abstracts the underlying tunnel pool so Pool can be tested without
// live WARP tunnels.
type backend interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Instances() []backendInstance
	SetStatus(id string, status tunnelStatus) error
	Close() error
}

// Pool implements Manager over a tunnel pool backend.
type Pool struct {
	backend     backend
	resolver    ipResolver
	verifyURL   string
	pollPeriod  time.Duration
	healthLimit time.Duration

	mu           sync.Mutex
	generations  map[string]uint64
	logicalToRaw map[string]string
	since        map[string]time.Time
}

var _ backend = (*warpPoolBackend)(nil)

func newPoolWithBackend(b backend, verifyURL string, pollPeriod, healthLimit time.Duration) *Pool {
	if pollPeriod <= 0 {
		pollPeriod = defaultPollPeriod
	}
	if healthLimit <= 0 {
		healthLimit = defaultHealthLimit
	}
	return &Pool{
		backend:      b,
		resolver:     newTunnelResolver(b.DialContext),
		verifyURL:    verifyURL,
		pollPeriod:   pollPeriod,
		healthLimit:  healthLimit,
		generations:  make(map[string]uint64),
		logicalToRaw: make(map[string]string),
		since:        make(map[string]time.Time),
	}
}

// NewPool constructs a Manager backed by mzzsfy/warp-pool. The underlying
// pool starts registering tunnels asynchronously; Current reports an empty
// TunnelInfo until an instance appears.
func NewPool(opts Options) (*Pool, error) {
	if opts.PoolSize <= 0 {
		return nil, errors.New("warp: pool size must be at least 1")
	}
	raw, err := warppool.New(warpPoolOptions(opts))
	if err != nil {
		return nil, fmt.Errorf("warp: create pool: %w", err)
	}
	verifyURL := opts.VerifyURL
	if verifyURL == "" {
		verifyURL = defaultVerifyURL
	}
	return newPoolWithBackend(&warpPoolBackend{pool: raw}, verifyURL, defaultPollPeriod, defaultHealthLimit), nil
}

// warpPoolOptions converts warp.Options into warp-pool options. The fixed
// endpoint list lets warp-pool switch WARP ingress on each replay so the
// egress IP changes instead of reusing the same NAT address.
func warpPoolOptions(opts Options) warppool.Options {
	return warppool.Options{
		Min:        opts.PoolSize,
		Max:        opts.PoolSize,
		StateDir:   opts.StateDir,
		ListenBase: opts.ListenBase,
		Endpoints:  []string{"162.159.198.1:500", "162.159.198.2:500"},
	}
}

// DialContext dials through the current active tunnel, preferring IPv6 for
// hostname targets as described in ARCHITECTURE.md §5.4.
func (p *Pool) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return p.dialIPv6First(ctx, network, addr)
}

// Current returns the active tunnel's metadata without blocking.
func (p *Pool) Current() TunnelInfo {
	infos := p.backend.Instances()
	inst, ok := chooseActive(infos)
	if !ok {
		return TunnelInfo{}
	}

	p.mu.Lock()
	gen, ok := p.generations[inst.ID]
	if !ok {
		gen = 0
		p.generations[inst.ID] = gen
	}
	lid := logicalID(inst.ID, gen)
	if _, ok := p.logicalToRaw[lid]; !ok {
		p.logicalToRaw[lid] = inst.ID
	}
	since, ok := p.since[lid]
	if !ok {
		since = time.Now()
		p.since[lid] = since
	}
	p.mu.Unlock()

	return TunnelInfo{
		ID:      lid,
		IP:      normalizeEgress(inst.IP),
		Since:   since,
		Healthy: inst.Status == statusNormal,
	}
}

// Drain marks the given tunnel for re-registration and waits until a fresh
// healthy tunnel is available. On success the current logical tunnel ID
// differs from id.
func (p *Pool) Drain(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	p.mu.Lock()
	rawID, ok := p.logicalToRaw[id]
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("warp: unknown tunnel %q", id)
	}

	oldIP := ""
	if inst, found := findInstance(p.backend.Instances(), rawID); found {
		oldIP = inst.IP
	}

	if err := p.backend.SetStatus(rawID, statusDraining); err != nil {
		return fmt.Errorf("warp: drain tunnel %q: %w", id, err)
	}

	sawTransition := false
	ticker := time.NewTicker(p.pollPeriod)
	defer ticker.Stop()

	for {
		infos := p.backend.Instances()
		if inst, found := findInstance(infos, rawID); found {
			if inst.Status != statusNormal {
				sawTransition = true
			}
			fresh := inst.Status == statusNormal && (sawTransition || inst.IP != oldIP)
			if fresh {
				p.markDrained(rawID, rawID, id)
				return nil
			}
		} else if replacement, found := findNormal(infos); found {
			p.markDrained(rawID, replacement.ID, id)
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (p *Pool) markDrained(oldRawID, newRawID, oldLogicalID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.logicalToRaw, oldLogicalID)
	if _, ok := p.generations[newRawID]; !ok {
		p.generations[newRawID] = 0
	}
	if newRawID == oldRawID {
		p.generations[newRawID]++
	}
	gen := p.generations[newRawID]
	newLogicalID := logicalID(newRawID, gen)
	p.logicalToRaw[newLogicalID] = newRawID
	p.since[newLogicalID] = time.Now()
}

// Health runs an HTTP connectivity check through the pool.
func (p *Pool) Health(ctx context.Context) error {
	if p.verifyURL == "" {
		return errors.New("warp: verify URL is empty")
	}
	checkCtx, cancel := context.WithTimeout(ctx, p.healthLimit)
	defer cancel()

	req, err := http.NewRequestWithContext(checkCtx, http.MethodGet, p.verifyURL, nil)
	if err != nil {
		return fmt.Errorf("warp: health request: %w", err)
	}
	transport := &http.Transport{
		DialContext:       p.DialContext,
		ForceAttemptHTTP2: true,
	}
	defer transport.CloseIdleConnections()

	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return fmt.Errorf("warp: health check: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("warp: health check: HTTP %d", resp.StatusCode)
	}
	return nil
}

// Close shuts down the underlying tunnel pool.
func (p *Pool) Close() error {
	return p.backend.Close()
}

func logicalID(rawID string, gen uint64) string {
	return rawID + "#" + strconv.FormatUint(gen, 10)
}

func chooseActive(infos []backendInstance) (backendInstance, bool) {
	for _, inst := range infos {
		if inst.Status == statusNormal {
			return inst, true
		}
	}
	if len(infos) > 0 {
		return infos[0], true
	}
	return backendInstance{}, false
}

func findInstance(infos []backendInstance, id string) (backendInstance, bool) {
	for _, inst := range infos {
		if inst.ID == id {
			return inst, true
		}
	}
	return backendInstance{}, false
}

func findNormal(infos []backendInstance) (backendInstance, bool) {
	for _, inst := range infos {
		if inst.Status == statusNormal {
			return inst, true
		}
	}
	return backendInstance{}, false
}

// warpPoolBackend adapts mzzsfy/warp-pool to the internal backend interface.
type warpPoolBackend struct {
	pool *warppool.Pool
}

func (b *warpPoolBackend) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return b.pool.DialContext(ctx, network, addr)
}

func (b *warpPoolBackend) Instances() []backendInstance {
	infos := b.pool.Instances()
	out := make([]backendInstance, 0, len(infos))
	for _, info := range infos {
		out = append(out, backendInstance{
			ID:     string(info.ID),
			Status: fromWarpStatus(info.Status),
			IP:     egressIP(info.Egress),
		})
	}
	return out
}

func (b *warpPoolBackend) SetStatus(id string, status tunnelStatus) error {
	return b.pool.SetStatus(warppool.ID(id), toWarpStatus(status))
}

func (b *warpPoolBackend) Close() error {
	return b.pool.Close()
}

func fromWarpStatus(s warppool.Status) tunnelStatus {
	switch s {
	case warppool.StatusNormal:
		return statusNormal
	case warppool.StatusDraining:
		return statusDraining
	case warppool.StatusDisabled:
		return statusDisabled
	default:
		return statusProbing
	}
}

func toWarpStatus(s tunnelStatus) warppool.Status {
	switch s {
	case statusNormal:
		return warppool.StatusNormal
	case statusDraining:
		return warppool.StatusDraining
	case statusDisabled:
		return warppool.StatusDisabled
	default:
		return warppool.StatusProbing
	}
}

func egressIP(e warppool.Egress) string {
	if e.V6.IsValid() {
		if v6 := e.V6.Unmap(); v6.Is6() {
			return normalizeEgressAddr(v6)
		}
	}
	if e.V4.IsValid() {
		return normalizeEgressAddr(e.V4.Unmap())
	}
	return ""
}

// normalizeEgress normalizes a quota-relevant egress identity string: IPv6
// addresses are masked to their /64 prefix, IPv4 addresses are kept in full.
// Empty or unparsable input is returned unchanged.
func normalizeEgress(raw string) string {
	if raw == "" {
		return ""
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return raw
	}
	return normalizeEgressAddr(addr)
}

func normalizeEgressAddr(addr netip.Addr) string {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return ""
	}
	if addr.Is6() {
		if prefix, err := addr.Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}
