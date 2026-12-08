package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v7/option"
)

type recorded struct {
	method, path, query string
	body                map[string]any
}

func newTestClient(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*Client, *[]recorded) {
	t.Helper()
	var reqs []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := recorded{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery}
		if b, _ := io.ReadAll(r.Body); len(b) > 0 {
			if err := json.Unmarshal(b, &rec.body); err != nil {
				t.Errorf("request body is not JSON: %v", err)
			}
		}
		reqs = append(reqs, rec)
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient("test-token", "acct", option.WithBaseURL(srv.URL+"/"), option.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	return c, &reqs
}

func ok(w http.ResponseWriter, result any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": result})
}

func TestUpdateTunnelConfigAddsCatchAll(t *testing.T) {
	c, reqs := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { ok(w, map[string]any{}) })

	err := c.UpdateTunnelConfig(context.Background(), "tid", []IngressRule{
		{Hostname: "a.example.com", Path: "^/x$", Service: "http://web.app.svc:80", OriginRequest: OriginRequest{NoTLSVerify: true}},
		{Hostname: "b.example.com", Service: "http://web.app.svc:80"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(*reqs))
	}
	r := (*reqs)[0]
	if r.method != http.MethodPut || r.path != "/accounts/acct/cfd_tunnel/tid/configurations" {
		t.Fatalf("unexpected request %s %s", r.method, r.path)
	}
	ingress := r.body["config"].(map[string]any)["ingress"].([]any)
	if len(ingress) != 3 {
		t.Fatalf("got %d ingress rules, want 3", len(ingress))
	}
	first := ingress[0].(map[string]any)
	if first["hostname"] != "a.example.com" || first["path"] != "^/x$" || first["service"] != "http://web.app.svc:80" {
		t.Errorf("first rule = %v", first)
	}
	if first["originRequest"].(map[string]any)["noTLSVerify"] != true {
		t.Errorf("first rule origin request = %v", first["originRequest"])
	}
	second := ingress[1].(map[string]any)
	if _, has := second["path"]; has {
		t.Errorf("rule without a path must not send one: %v", second)
	}
	if _, has := second["originRequest"]; has {
		t.Errorf("rule without origin settings must not send them: %v", second)
	}
	last := ingress[2].(map[string]any)
	if _, has := last["hostname"]; has || last["service"] != "http_status:404" {
		t.Errorf("catch-all rule = %v", last)
	}
}

func TestUpdateTunnelConfigNotFound(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": 1003, "message": "not found"}}})
	})
	err := c.UpdateTunnelConfig(context.Background(), "tid", nil)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestCreateCNAME(t *testing.T) {
	c, reqs := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		ok(w, map[string]any{"id": "rec", "type": "CNAME", "name": "a.example.com"})
	})
	if err := c.CreateCNAME(context.Background(), "zone", "a.example.com", "tid.cfargotunnel.com", "managed"); err != nil {
		t.Fatal(err)
	}
	r := (*reqs)[0]
	if r.method != http.MethodPost || r.path != "/zones/zone/dns_records" {
		t.Fatalf("unexpected request %s %s", r.method, r.path)
	}
	want := map[string]any{"name": "a.example.com", "type": "CNAME", "content": "tid.cfargotunnel.com", "ttl": 1.0, "proxied": true, "comment": "managed"}
	for k, v := range want {
		if r.body[k] != v {
			t.Errorf("body[%q] = %v, want %v", k, r.body[k], v)
		}
	}
}

func TestDeleteTunnelIgnoresMissing(t *testing.T) {
	c, reqs := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": 1003, "message": "not found"}}})
	})
	if err := c.DeleteTunnel(context.Background(), "tid"); err != nil {
		t.Fatalf("DeleteTunnel on a missing tunnel: %v", err)
	}
	if len(*reqs) != 2 || (*reqs)[0].path != "/accounts/acct/cfd_tunnel/tid/connections" || (*reqs)[1].path != "/accounts/acct/cfd_tunnel/tid" {
		t.Errorf("unexpected requests %+v", *reqs)
	}
}

func TestListCNAMEsFilters(t *testing.T) {
	c, reqs := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		// The SDK pages until it receives an empty page.
		if r.URL.Query().Get("page") == "2" {
			ok(w, []any{})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true, "errors": []any{}, "messages": []any{},
			"result":      []any{map[string]any{"id": "r1", "name": "a.example.com", "type": "CNAME", "content": "tid.cfargotunnel.com"}},
			"result_info": map[string]any{"page": 1, "per_page": 100, "count": 1, "total_count": 1, "total_pages": 1},
		})
	})
	recs, err := c.ListCNAMEs(context.Background(), "zone", "", "tid.cfargotunnel.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].ID != "r1" || recs[0].ZoneID != "zone" || recs[0].Content != "tid.cfargotunnel.com" {
		t.Errorf("records = %+v", recs)
	}
	if len(*reqs) != 2 {
		t.Errorf("got %d requests, want 2 (one page and the empty page that ends paging)", len(*reqs))
	}
	q := (*reqs)[0].query
	for _, want := range []string{"type=CNAME", "content.exact=tid.cfargotunnel.com"} {
		if !strings.Contains(q, want) {
			t.Errorf("query %q missing %q", q, want)
		}
	}
}
