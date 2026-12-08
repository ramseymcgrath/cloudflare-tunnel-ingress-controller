// Package cloudflare wraps the parts of the Cloudflare API that the controller
// uses: remotely managed tunnels, their ingress configuration and DNS records.
package cloudflare

import (
	"context"
	"errors"
)

// ErrNotFound is returned when a requested object does not exist in Cloudflare.
var ErrNotFound = errors.New("cloudflare: not found")

// Tunnel is a remotely managed Cloudflare tunnel.
type Tunnel struct {
	ID   string
	Name string
}

// OriginRequest holds the per-rule origin settings the controller sets.
type OriginRequest struct {
	NoTLSVerify      bool
	HTTP2Origin      bool
	HTTPHostHeader   string
	OriginServerName string
}

// IngressRule is one entry of a tunnel's ingress configuration.
type IngressRule struct {
	Hostname      string
	Path          string
	Service       string
	OriginRequest OriginRequest
}

// DNSRecord is a CNAME record in a Cloudflare zone.
type DNSRecord struct {
	ID      string
	ZoneID  string
	Name    string
	Content string
	Comment string
}

// Zone is a Cloudflare zone in the configured account.
type Zone struct {
	ID   string
	Name string
}

// API is the set of Cloudflare operations the reconciler depends on.
type API interface {
	// FindTunnel returns the non-deleted tunnel with the given name, or ErrNotFound.
	FindTunnel(ctx context.Context, name string) (*Tunnel, error)
	// CreateTunnel creates a remotely managed tunnel.
	CreateTunnel(ctx context.Context, name string) (*Tunnel, error)
	// DeleteTunnel removes a tunnel and its connections. A missing tunnel is not an error.
	DeleteTunnel(ctx context.Context, tunnelID string) error
	// TunnelToken returns the token cloudflared uses to run the tunnel.
	TunnelToken(ctx context.Context, tunnelID string) (string, error)
	// UpdateTunnelConfig replaces the tunnel's ingress rules. A catch-all
	// rule returning 404 is appended by the implementation.
	UpdateTunnelConfig(ctx context.Context, tunnelID string, rules []IngressRule) error
	// ListZones returns all zones in the account.
	ListZones(ctx context.Context) ([]Zone, error)
	// ListCNAMEs returns CNAME records in a zone, filtered by exact name and/or
	// content when those are non-empty.
	ListCNAMEs(ctx context.Context, zoneID, name, content string) ([]DNSRecord, error)
	// CreateCNAME creates a proxied CNAME record.
	CreateCNAME(ctx context.Context, zoneID, name, target, comment string) error
	// DeleteDNSRecord deletes a record. A missing record is not an error.
	DeleteDNSRecord(ctx context.Context, zoneID, recordID string) error
}

// TunnelTarget returns the CNAME target that routes traffic to a tunnel.
func TunnelTarget(tunnelID string) string {
	return tunnelID + ".cfargotunnel.com"
}
