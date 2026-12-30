package rotator

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

const (
	verifyTimeout   = 10 * time.Second
	verifyBodyLimit = 64 << 10
)

// fetchIdentity retrieves the egress trace through the tunnel manager's
// DialContext and returns the normalized quota-relevant egress identity.
func (r *Rotator) fetchIdentity(ctx context.Context) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, r.verifyURL, nil)
	if err != nil {
		return "", fmt.Errorf("verify request: %w", err)
	}
	transport := &http.Transport{
		DialContext:       r.manager.DialContext,
		ForceAttemptHTTP2: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("verify fetch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return "", fmt.Errorf("verify fetch: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, verifyBodyLimit))
	if err != nil {
		return "", fmt.Errorf("verify read: %w", err)
	}
	return parseTraceIdentity(string(body))
}

// parseTraceIdentity parses a Cloudflare trace body and returns the
// normalized egress identity. A missing ip field, an explicit warp=off, or an
// unparsable IP is an error.
func parseTraceIdentity(body string) (string, error) {
	var ip, warp string
	var sawWarp bool
	for _, line := range strings.Split(body, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "ip":
			ip = strings.TrimSpace(value)
		case "warp":
			warp = strings.TrimSpace(value)
			sawWarp = true
		}
	}
	if ip == "" {
		return "", fmt.Errorf("verify trace: missing ip")
	}
	if sawWarp && strings.EqualFold(warp, "off") {
		return "", fmt.Errorf("verify trace: warp=off")
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "", fmt.Errorf("verify trace: invalid ip %q: %w", ip, err)
	}
	return normalizeIdentityAddr(addr), nil
}

func normalizeIdentity(raw string) string {
	if raw == "" {
		return ""
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	return normalizeIdentityAddr(addr)
}

func normalizeIdentityAddr(addr netip.Addr) string {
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
