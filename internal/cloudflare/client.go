package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/dns"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/zero_trust"
	"github.com/cloudflare/cloudflare-go/v7/zones"
)

// Client implements API with the official Cloudflare Go SDK.
type Client struct {
	cf        *cf.Client
	accountID string
}

var _ API = (*Client)(nil)

// NewClient builds a Client authenticated with an API token. Extra request
// options, such as option.WithBaseURL, are passed to the SDK.
func NewClient(apiToken, accountID string, opts ...option.RequestOption) (*Client, error) {
	if apiToken == "" {
		return nil, errors.New("cloudflare API token is required")
	}
	if accountID == "" {
		return nil, errors.New("cloudflare account ID is required")
	}
	opts = append([]option.RequestOption{option.WithAPIToken(apiToken)}, opts...)
	return &Client{cf: cf.NewClient(opts...), accountID: accountID}, nil
}

func isNotFound(err error) bool {
	var apiErr *cf.Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// FindTunnel implements API.
func (c *Client) FindTunnel(ctx context.Context, name string) (*Tunnel, error) {
	iter := c.cf.ZeroTrust.Tunnels.Cloudflared.ListAutoPaging(ctx, zero_trust.TunnelCloudflaredListParams{
		AccountID: cf.F(c.accountID),
		Name:      cf.F(name),
		IsDeleted: cf.F(false),
	})
	for iter.Next() {
		t := iter.Current()
		if t.Name == name && t.DeletedAt.IsZero() {
			return &Tunnel{ID: t.ID, Name: t.Name}, nil
		}
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("list tunnels: %w", err)
	}
	return nil, ErrNotFound
}

// CreateTunnel implements API.
func (c *Client) CreateTunnel(ctx context.Context, name string) (*Tunnel, error) {
	t, err := c.cf.ZeroTrust.Tunnels.Cloudflared.New(ctx, zero_trust.TunnelCloudflaredNewParams{
		AccountID: cf.F(c.accountID),
		Name:      cf.F(name),
		ConfigSrc: cf.F(zero_trust.TunnelCloudflaredNewParamsConfigSrcCloudflare),
	})
	if err != nil {
		return nil, fmt.Errorf("create tunnel %q: %w", name, err)
	}
	return &Tunnel{ID: t.ID, Name: t.Name}, nil
}

// DeleteTunnel implements API. Stale connections are cleaned up first,
// because Cloudflare refuses to delete a tunnel that still has connections.
func (c *Client) DeleteTunnel(ctx context.Context, tunnelID string) error {
	_, err := c.cf.ZeroTrust.Tunnels.Cloudflared.Connections.Delete(ctx, tunnelID, zero_trust.TunnelCloudflaredConnectionDeleteParams{
		AccountID: cf.F(c.accountID),
	})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("clean up tunnel %s connections: %w", tunnelID, err)
	}
	_, err = c.cf.ZeroTrust.Tunnels.Cloudflared.Delete(ctx, tunnelID, zero_trust.TunnelCloudflaredDeleteParams{
		AccountID: cf.F(c.accountID),
	})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("delete tunnel %s: %w", tunnelID, err)
	}
	return nil
}

// TunnelToken implements API.
func (c *Client) TunnelToken(ctx context.Context, tunnelID string) (string, error) {
	tok, err := c.cf.ZeroTrust.Tunnels.Cloudflared.Token.Get(ctx, tunnelID, zero_trust.TunnelCloudflaredTokenGetParams{
		AccountID: cf.F(c.accountID),
	})
	if err != nil {
		if isNotFound(err) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("get tunnel %s token: %w", tunnelID, err)
	}
	if tok == nil || *tok == "" {
		return "", fmt.Errorf("get tunnel %s token: empty response", tunnelID)
	}
	return *tok, nil
}

// UpdateTunnelConfig implements API.
func (c *Client) UpdateTunnelConfig(ctx context.Context, tunnelID string, rules []IngressRule) error {
	ingress := make([]zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress, 0, len(rules)+1)
	for _, r := range rules {
		entry := zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress{
			Hostname: cf.F(r.Hostname),
			Service:  cf.F(r.Service),
		}
		if r.Path != "" {
			entry.Path = cf.F(r.Path)
		}
		if or := toOriginRequest(r.OriginRequest); or != nil {
			entry.OriginRequest = cf.F(*or)
		}
		ingress = append(ingress, entry)
	}
	// cloudflared requires the last rule to match every request.
	ingress = append(ingress, zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress{
		Service: cf.F("http_status:404"),
	})
	_, err := c.cf.ZeroTrust.Tunnels.Cloudflared.Configurations.Update(ctx, tunnelID, zero_trust.TunnelCloudflaredConfigurationUpdateParams{
		AccountID: cf.F(c.accountID),
		Config: cf.F(zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfig{
			Ingress: cf.F(ingress),
		}),
	})
	if err != nil {
		if isNotFound(err) {
			return fmt.Errorf("update tunnel %s configuration: %w", tunnelID, errors.Join(ErrNotFound, err))
		}
		return fmt.Errorf("update tunnel %s configuration: %w", tunnelID, err)
	}
	return nil
}

func toOriginRequest(o OriginRequest) *zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngressOriginRequest {
	if o == (OriginRequest{}) {
		return nil
	}
	var p zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngressOriginRequest
	if o.NoTLSVerify {
		p.NoTLSVerify = cf.F(true)
	}
	if o.HTTP2Origin {
		p.HTTP2Origin = cf.F(true)
	}
	if o.HTTPHostHeader != "" {
		p.HTTPHostHeader = cf.F(o.HTTPHostHeader)
	}
	if o.OriginServerName != "" {
		p.OriginServerName = cf.F(o.OriginServerName)
	}
	return &p
}

// ListZones implements API.
func (c *Client) ListZones(ctx context.Context) ([]Zone, error) {
	iter := c.cf.Zones.ListAutoPaging(ctx, zones.ZoneListParams{
		Account: cf.F(zones.ZoneListParamsAccount{ID: cf.F(c.accountID)}),
		PerPage: cf.F(50.0),
	})
	var out []Zone
	for iter.Next() {
		z := iter.Current()
		out = append(out, Zone{ID: z.ID, Name: z.Name})
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("list zones: %w", err)
	}
	return out, nil
}

// ListCNAMEs implements API.
func (c *Client) ListCNAMEs(ctx context.Context, zoneID, name, content string) ([]DNSRecord, error) {
	params := dns.RecordListParams{
		ZoneID:  cf.F(zoneID),
		Type:    cf.F(dns.RecordListParamsTypeCNAME),
		PerPage: cf.F(100.0),
	}
	if name != "" {
		params.Name = cf.F(dns.RecordListParamsName{Exact: cf.F(name)})
	}
	if content != "" {
		params.Content = cf.F(dns.RecordListParamsContent{Exact: cf.F(content)})
	}
	iter := c.cf.DNS.Records.ListAutoPaging(ctx, params)
	var out []DNSRecord
	for iter.Next() {
		r := iter.Current()
		out = append(out, DNSRecord{ID: r.ID, ZoneID: zoneID, Name: r.Name, Content: r.Content, Comment: r.Comment})
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("list CNAME records in zone %s: %w", zoneID, err)
	}
	return out, nil
}

// CreateCNAME implements API.
func (c *Client) CreateCNAME(ctx context.Context, zoneID, name, target, comment string) error {
	_, err := c.cf.DNS.Records.New(ctx, dns.RecordNewParams{
		ZoneID: cf.F(zoneID),
		Body: dns.CNAMERecordParam{
			Name:    cf.F(name),
			Type:    cf.F(dns.CNAMERecordTypeCNAME),
			Content: cf.F(target),
			TTL:     cf.F(dns.TTL1),
			Proxied: cf.F(true),
			Comment: cf.F(comment),
		},
	})
	if err != nil {
		return fmt.Errorf("create CNAME %s in zone %s: %w", name, zoneID, err)
	}
	return nil
}

// DeleteDNSRecord implements API.
func (c *Client) DeleteDNSRecord(ctx context.Context, zoneID, recordID string) error {
	_, err := c.cf.DNS.Records.Delete(ctx, recordID, dns.RecordDeleteParams{ZoneID: cf.F(zoneID)})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("delete DNS record %s in zone %s: %w", recordID, zoneID, err)
	}
	return nil
}
