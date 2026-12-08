package controller

import (
	"reflect"
	"regexp"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/ramseymcgrath/cloudflare-tunnel-ingress-controller/internal/cloudflare"
)

func svc(ns, name string, ports ...corev1.ServicePort) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       corev1.ServiceSpec{Ports: ports},
	}
}

func path(p string, t networkingv1.PathType, svcName string, port networkingv1.ServiceBackendPort) networkingv1.HTTPIngressPath {
	return networkingv1.HTTPIngressPath{
		Path:     p,
		PathType: ptr.To(t),
		Backend:  networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: svcName, Port: port}},
	}
}

func ingress(ns, name string, annotations map[string]string, rules ...networkingv1.IngressRule) *networkingv1.Ingress {
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Annotations: annotations},
		Spec:       networkingv1.IngressSpec{Rules: rules},
	}
}

func host(h string, paths ...networkingv1.HTTPIngressPath) networkingv1.IngressRule {
	return networkingv1.IngressRule{Host: h, IngressRuleValue: networkingv1.IngressRuleValue{
		HTTP: &networkingv1.HTTPIngressRuleValue{Paths: paths},
	}}
}

func TestBuildRules(t *testing.T) {
	services := map[string]*corev1.Service{
		"app/web": svc("app", "web", corev1.ServicePort{Name: "http", Port: 8080}),
		"app/api": svc("app", "api", corev1.ServicePort{Name: "grpc", Port: 9000}),
		"app/ext": {
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "ext"},
			Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: "origin.example.net"},
		},
	}
	byNumber := networkingv1.ServiceBackendPort{Number: 80}
	byName := networkingv1.ServiceBackendPort{Name: "http"}

	older := ingress("app", "web", nil,
		host("www.example.com",
			path("/", networkingv1.PathTypePrefix, "web", byName),
			path("/api/", networkingv1.PathTypePrefix, "api", networkingv1.ServiceBackendPort{Number: 9000}),
			path("/healthz", networkingv1.PathTypeExact, "web", byName),
		),
	)
	newer := ingress("app", "dup", map[string]string{
		AnnotationBackendProtocol: "https",
		AnnotationNoTLSVerify:     "true",
	},
		host("www.example.com", path("/", networkingv1.PathTypePrefix, "api", byNumber)),
		host("a.example.com", path("", networkingv1.PathTypeImplementationSpecific, "ext", networkingv1.ServiceBackendPort{Number: 443})),
	)
	broken := ingress("app", "broken", nil,
		host("", path("/", networkingv1.PathTypePrefix, "web", byName)),
		host("b.example.com",
			path("/", networkingv1.PathTypePrefix, "missing", byNumber),
			path("/x", networkingv1.PathTypePrefix, "web", networkingv1.ServiceBackendPort{Name: "nope"}),
		),
	)
	badAnnotation := ingress("app", "bad", map[string]string{AnnotationBackendProtocol: "ftp"},
		host("c.example.com", path("/", networkingv1.PathTypePrefix, "web", byName)))

	rules, hosts, problems := buildRules([]*networkingv1.Ingress{older, newer, broken, badAnnotation}, services)

	want := []cloudflare.IngressRule{
		{Hostname: "a.example.com", Service: "https://origin.example.net:443", OriginRequest: cloudflare.OriginRequest{NoTLSVerify: true}},
		{Hostname: "www.example.com", Path: `^/healthz$`, Service: "http://web.app.svc:8080"},
		{Hostname: "www.example.com", Path: `^/api(/.*)?$`, Service: "http://api.app.svc:9000"},
		{Hostname: "www.example.com", Service: "http://web.app.svc:8080"},
	}
	if !reflect.DeepEqual(rules, want) {
		t.Errorf("rules:\n got %+v\nwant %+v", rules, want)
	}
	if wantHosts := []string{"a.example.com", "www.example.com"}; !reflect.DeepEqual(hosts, wantHosts) {
		t.Errorf("hosts = %v, want %v", hosts, wantHosts)
	}

	reasons := map[string]int{}
	for _, p := range problems {
		reasons[p.ingress.Name+"/"+p.reason]++
	}
	wantReasons := map[string]int{
		"dup/DuplicateRule":     1,
		"broken/MissingHost":    1,
		"broken/InvalidBackend": 2,
		"bad/InvalidAnnotation": 1,
	}
	if !reflect.DeepEqual(reasons, wantReasons) {
		t.Errorf("problems = %v, want %v", reasons, wantReasons)
	}
}

func TestPathRegex(t *testing.T) {
	cases := []struct {
		path    string
		exact   bool
		match   []string
		noMatch []string
	}{
		{path: "/foo", match: []string{"/foo", "/foo/", "/foo/bar"}, noMatch: []string{"/foobar", "/", "/fo"}},
		{path: "/foo/", match: []string{"/foo", "/foo/bar"}, noMatch: []string{"/foobar"}},
		{path: "/a.b", match: []string{"/a.b"}, noMatch: []string{"/axb"}},
		{path: "/foo", exact: true, match: []string{"/foo"}, noMatch: []string{"/foo/", "/foo/bar"}},
	}
	for _, c := range cases {
		re := regexp.MustCompile(pathRegex(normalizePath(c.path, c.exact), c.exact))
		for _, m := range c.match {
			if !re.MatchString(m) {
				t.Errorf("path %q exact=%v: expected %q to match %s", c.path, c.exact, m, re)
			}
		}
		for _, m := range c.noMatch {
			if re.MatchString(m) {
				t.Errorf("path %q exact=%v: expected %q not to match %s", c.path, c.exact, m, re)
			}
		}
	}
	if got := pathRegex(normalizePath("/", false), false); got != "" {
		t.Errorf("prefix / should match everything without a path rule, got %q", got)
	}
}

func TestZoneFor(t *testing.T) {
	zones := []cloudflare.Zone{{ID: "1", Name: "example.com"}, {ID: "2", Name: "sub.example.com"}, {ID: "3", Name: "other.org"}}
	cases := map[string]string{
		"example.com":         "1",
		"www.example.com":     "1",
		"a.sub.example.com":   "2",
		"*.sub.example.com":   "2",
		"notexample.com":      "",
		"www.other.org":       "3",
		"www.unknown.example": "",
	}
	for h, want := range cases {
		got := ""
		if z := zoneFor(h, zones); z != nil {
			got = z.ID
		}
		if got != want {
			t.Errorf("zoneFor(%q) = %q, want %q", h, got, want)
		}
	}
}

func TestResourceName(t *testing.T) {
	long := "a-very-long-ingress-class-name-that-goes-well-past-the-dns-label-limit"
	got := deploymentName(long)
	if len(got) != 63 {
		t.Errorf("len(%q) = %d, want 63", got, len(got))
	}
	if deploymentName(long) != got || deploymentName(long+"x") == got {
		t.Error("truncated names must be stable and distinct")
	}
	if deploymentName("cloudflare-tunnel") != "cloudflared-cloudflare-tunnel" {
		t.Error("short names must not be changed")
	}
}

func TestWildcardHostsComeAfterExplicitHosts(t *testing.T) {
	services := map[string]*corev1.Service{"app/web": svc("app", "web", corev1.ServicePort{Name: "http", Port: 80})}
	port := networkingv1.ServiceBackendPort{Number: 80}
	ing := ingress("app", "web", nil,
		host("*.example.com", path("/", networkingv1.PathTypePrefix, "web", port)),
		host("app.example.com", path("/", networkingv1.PathTypePrefix, "web", port)),
		host("zzz.example.com", path("/", networkingv1.PathTypePrefix, "web", port)),
	)
	rules, _, _ := buildRules([]*networkingv1.Ingress{ing}, services)
	var got []string
	for _, r := range rules {
		got = append(got, r.Hostname)
	}
	if want := []string{"app.example.com", "zzz.example.com", "*.example.com"}; !reflect.DeepEqual(got, want) {
		t.Errorf("host order = %v, want %v", got, want)
	}
}
