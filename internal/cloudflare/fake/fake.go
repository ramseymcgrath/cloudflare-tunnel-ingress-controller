// Package fake provides an in-memory implementation of cloudflare.API for tests.
package fake

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/ramseymcgrath/cloudflare-tunnel-ingress-controller/internal/cloudflare"
)

// API is a thread-safe in-memory Cloudflare account.
type API struct {
	mu      sync.Mutex
	seq     int
	tunnels map[string]*cloudflare.Tunnel
	configs map[string][]cloudflare.IngressRule
	zones   []cloudflare.Zone
	records map[string]cloudflare.DNSRecord
}

var _ cloudflare.API = (*API)(nil)

// New returns an empty account holding the given zones.
func New(zones ...cloudflare.Zone) *API {
	return &API{
		tunnels: map[string]*cloudflare.Tunnel{},
		configs: map[string][]cloudflare.IngressRule{},
		zones:   zones,
		records: map[string]cloudflare.DNSRecord{},
	}
}

func (f *API) nextID(prefix string) string {
	f.seq++
	return fmt.Sprintf("%s-%04d", prefix, f.seq)
}

// FindTunnel implements cloudflare.API.
func (f *API) FindTunnel(_ context.Context, name string) (*cloudflare.Tunnel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.tunnels {
		if t.Name == name {
			c := *t
			return &c, nil
		}
	}
	return nil, cloudflare.ErrNotFound
}

// CreateTunnel implements cloudflare.API.
func (f *API) CreateTunnel(_ context.Context, name string) (*cloudflare.Tunnel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := &cloudflare.Tunnel{ID: f.nextID("tunnel"), Name: name}
	f.tunnels[t.ID] = t
	c := *t
	return &c, nil
}

// DeleteTunnel implements cloudflare.API.
func (f *API) DeleteTunnel(_ context.Context, tunnelID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.tunnels, tunnelID)
	delete(f.configs, tunnelID)
	return nil
}

// TunnelToken implements cloudflare.API.
func (f *API) TunnelToken(_ context.Context, tunnelID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.tunnels[tunnelID]; !ok {
		return "", cloudflare.ErrNotFound
	}
	return "token-" + tunnelID, nil
}

// UpdateTunnelConfig implements cloudflare.API.
func (f *API) UpdateTunnelConfig(_ context.Context, tunnelID string, rules []cloudflare.IngressRule) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.tunnels[tunnelID]; !ok {
		return cloudflare.ErrNotFound
	}
	f.configs[tunnelID] = slices.Clone(rules)
	return nil
}

// ListZones implements cloudflare.API.
func (f *API) ListZones(context.Context) ([]cloudflare.Zone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.zones), nil
}

// ListCNAMEs implements cloudflare.API.
func (f *API) ListCNAMEs(_ context.Context, zoneID, name, content string) ([]cloudflare.DNSRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []cloudflare.DNSRecord
	for _, r := range f.records {
		if r.ZoneID != zoneID || (name != "" && r.Name != name) || (content != "" && r.Content != content) {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// CreateCNAME implements cloudflare.API.
func (f *API) CreateCNAME(_ context.Context, zoneID, name, target, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.records {
		if r.ZoneID == zoneID && r.Name == name {
			return fmt.Errorf("record %s already exists", name)
		}
	}
	id := f.nextID("record")
	f.records[id] = cloudflare.DNSRecord{ID: id, ZoneID: zoneID, Name: name, Content: target, Comment: comment}
	return nil
}

// DeleteDNSRecord implements cloudflare.API.
func (f *API) DeleteDNSRecord(_ context.Context, _, recordID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.records, recordID)
	return nil
}

// Tunnels returns a copy of all tunnels.
func (f *API) Tunnels() []cloudflare.Tunnel {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]cloudflare.Tunnel, 0, len(f.tunnels))
	for _, t := range f.tunnels {
		out = append(out, *t)
	}
	return out
}

// Config returns the ingress rules last written to a tunnel.
func (f *API) Config(tunnelID string) []cloudflare.IngressRule {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.configs[tunnelID])
}

// Records returns a copy of all DNS records.
func (f *API) Records() []cloudflare.DNSRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]cloudflare.DNSRecord, 0, len(f.records))
	for _, r := range f.records {
		out = append(out, r)
	}
	return out
}

// AddRecord seeds a DNS record, e.g. one owned by something else.
func (f *API) AddRecord(r cloudflare.DNSRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.ID == "" {
		r.ID = f.nextID("record")
	}
	f.records[r.ID] = r
}
