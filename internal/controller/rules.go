package controller

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"

	"github.com/ramseymcgrath/cloudflare-tunnel-ingress-controller/internal/cloudflare"
)

// Annotations read from Ingress objects.
const (
	AnnotationPrefix = "cloudflare-tunnel.ramseymcgrath.github.io/"
	// AnnotationBackendProtocol selects http (default) or https to reach the Service.
	AnnotationBackendProtocol = AnnotationPrefix + "backend-protocol"
	// AnnotationNoTLSVerify disables origin certificate verification when "true".
	AnnotationNoTLSVerify = AnnotationPrefix + "no-tls-verify"
	// AnnotationOriginServerName sets the SNI and certificate name expected from the origin.
	AnnotationOriginServerName = AnnotationPrefix + "origin-server-name"
	// AnnotationHTTPHostHeader overrides the Host header sent to the origin.
	AnnotationHTTPHostHeader = AnnotationPrefix + "http-host-header"
)

// ruleProblem is a configuration error on one Ingress that does not stop the
// rest of the tunnel from being reconciled. It is reported as an event.
type ruleProblem struct {
	ingress *networkingv1.Ingress
	reason  string
	message string
}

// desiredRule is an ingress rule with enough context to order and de-duplicate it.
type desiredRule struct {
	rule     cloudflare.IngressRule
	exact    bool
	rawPath  string
	ingress  *networkingv1.Ingress
	sortedAt int
}

// buildRules turns Ingresses into tunnel ingress rules. Ingresses must be
// sorted oldest first: on a duplicate hostname and path the oldest wins.
// services maps "namespace/name" to the Service.
func buildRules(ingresses []*networkingv1.Ingress, services map[string]*corev1.Service) ([]cloudflare.IngressRule, []string, []ruleProblem) {
	var (
		desired  []desiredRule
		problems []ruleProblem
		seen     = map[string]*networkingv1.Ingress{}
	)
	for idx, ing := range ingresses {
		proto, origin, err := originSettings(ing)
		if err != nil {
			problems = append(problems, ruleProblem{ing, "InvalidAnnotation", err.Error()})
			continue
		}
		for _, r := range ing.Spec.Rules {
			if r.HTTP == nil {
				continue
			}
			if r.Host == "" {
				problems = append(problems, ruleProblem{ing, "MissingHost",
					"rules without a host are not supported: Cloudflare routes tunnels by hostname"})
				continue
			}
			for _, p := range r.HTTP.Paths {
				svcURL, err := serviceURL(ing.Namespace, p.Backend, proto, services)
				if err != nil {
					problems = append(problems, ruleProblem{ing, "InvalidBackend", fmt.Sprintf("host %s path %q: %v", r.Host, p.Path, err)})
					continue
				}
				exact := p.PathType != nil && *p.PathType == networkingv1.PathTypeExact
				path := normalizePath(p.Path, exact)
				key := r.Host + "\x00" + strconv.FormatBool(exact) + "\x00" + path
				if owner, dup := seen[key]; dup {
					if owner != ing {
						problems = append(problems, ruleProblem{ing, "DuplicateRule",
							fmt.Sprintf("host %s path %q is already served by Ingress %s/%s", r.Host, p.Path, owner.Namespace, owner.Name)})
					}
					continue
				}
				seen[key] = ing
				desired = append(desired, desiredRule{
					rule: cloudflare.IngressRule{
						Hostname:      r.Host,
						Path:          pathRegex(path, exact),
						Service:       svcURL,
						OriginRequest: origin,
					},
					exact:    exact,
					rawPath:  path,
					ingress:  ing,
					sortedAt: idx,
				})
			}
		}
	}

	// cloudflared uses the first matching rule, so put more specific rules first:
	// explicit hosts before wildcard hosts, then group by host, then exact
	// before prefix, then longer paths first.
	sort.SliceStable(desired, func(i, j int) bool {
		a, b := desired[i], desired[j]
		aWild, bWild := strings.HasPrefix(a.rule.Hostname, "*"), strings.HasPrefix(b.rule.Hostname, "*")
		if aWild != bWild {
			return bWild
		}
		if a.rule.Hostname != b.rule.Hostname {
			return a.rule.Hostname < b.rule.Hostname
		}
		if a.exact != b.exact {
			return a.exact
		}
		if len(a.rawPath) != len(b.rawPath) {
			return len(a.rawPath) > len(b.rawPath)
		}
		return a.sortedAt < b.sortedAt
	})

	rules := make([]cloudflare.IngressRule, 0, len(desired))
	hostSet := map[string]struct{}{}
	for _, d := range desired {
		rules = append(rules, d.rule)
		hostSet[d.rule.Hostname] = struct{}{}
	}
	hosts := make([]string, 0, len(hostSet))
	for h := range hostSet {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	return rules, hosts, problems
}

func originSettings(ing *networkingv1.Ingress) (string, cloudflare.OriginRequest, error) {
	var o cloudflare.OriginRequest
	proto := "http"
	if v, ok := ing.Annotations[AnnotationBackendProtocol]; ok {
		switch strings.ToLower(v) {
		case "http", "https":
			proto = strings.ToLower(v)
		default:
			return "", o, fmt.Errorf("%s must be http or https, got %q", AnnotationBackendProtocol, v)
		}
	}
	if v, ok := ing.Annotations[AnnotationNoTLSVerify]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return "", o, fmt.Errorf("%s must be true or false, got %q", AnnotationNoTLSVerify, v)
		}
		o.NoTLSVerify = b
	}
	o.OriginServerName = ing.Annotations[AnnotationOriginServerName]
	o.HTTPHostHeader = ing.Annotations[AnnotationHTTPHostHeader]
	return proto, o, nil
}

func serviceURL(namespace string, b networkingv1.IngressBackend, proto string, services map[string]*corev1.Service) (string, error) {
	if b.Service == nil {
		return "", fmt.Errorf("only Service backends are supported")
	}
	svc, ok := services[namespace+"/"+b.Service.Name]
	if !ok {
		return "", fmt.Errorf("service %s/%s not found", namespace, b.Service.Name)
	}
	port := b.Service.Port.Number
	if b.Service.Port.Name != "" {
		for _, sp := range svc.Spec.Ports {
			if sp.Name == b.Service.Port.Name {
				port = sp.Port
				break
			}
		}
		if port == 0 {
			return "", fmt.Errorf("service %s/%s has no port named %q", namespace, svc.Name, b.Service.Port.Name)
		}
	}
	if port == 0 {
		return "", fmt.Errorf("service %s/%s: backend port is not set", namespace, svc.Name)
	}
	host := fmt.Sprintf("%s.%s.svc", svc.Name, namespace)
	if svc.Spec.Type == corev1.ServiceTypeExternalName {
		host = svc.Spec.ExternalName
	}
	return fmt.Sprintf("%s://%s:%d", proto, host, port), nil
}

// normalizePath applies Kubernetes path semantics: prefix paths ignore a
// trailing slash, and an empty path means "/".
func normalizePath(p string, exact bool) string {
	if p == "" {
		return "/"
	}
	if !exact && len(p) > 1 {
		p = strings.TrimRight(p, "/")
		if p == "" {
			p = "/"
		}
	}
	return p
}

// pathRegex converts a Kubernetes path into the regular expression cloudflared
// matches against the request path. Prefix matching is element-wise, so
// /foo matches /foo and /foo/bar but not /foobar.
func pathRegex(p string, exact bool) string {
	if exact {
		return "^" + regexp.QuoteMeta(p) + "$"
	}
	if p == "/" {
		return ""
	}
	return "^" + regexp.QuoteMeta(p) + "(/.*)?$"
}
