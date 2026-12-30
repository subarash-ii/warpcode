// Package warp manages the pool of Cloudflare WARP tunnels.
package warp

import (
	"context"
	"net"
	"time"
)

// TunnelInfo describes the active tunnel managed by a Manager.
type TunnelInfo struct {
	// ID is a stable identifier for the current tunnel generation.
	ID string
	// IP is the last observed egress IP; empty until verified.
	IP string
	// Since is when this tunnel generation became current.
	Since time.Time
	// Healthy reports whether the tunnel currently accepts new dials.
	Healthy bool
}

// Manager manages the lifecycle of WARP tunnels used for outbound egress.
type Manager interface {
	// DialContext dials through the current active tunnel.
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	// Current returns the active tunnel's metadata. Never blocks.
	Current() TunnelInfo
	// Drain marks the given tunnel for re-registration and blocks until the
	// pool has a fresh healthy tunnel (or ctx is done). On a nil return,
	// Current().ID differs from id.
	Drain(ctx context.Context, id string) error
	// Health runs a connectivity check across the pool.
	Health(ctx context.Context) error
}

var _ Manager = (*Pool)(nil)
