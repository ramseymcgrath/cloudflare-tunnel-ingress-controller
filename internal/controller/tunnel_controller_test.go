package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/ramseymcgrath/cloudflare-tunnel-ingress-controller/internal/cloudflare"
)

const waitTimeout = 20 * time.Second

var runSeq atomic.Int64

// uniqueNames returns a namespace and IngressClass name that are unique
// within the test process, so tests can run with -count greater than 1.
func uniqueNames(base string) (ns, class string) {
	ns = fmt.Sprintf("%s-%d", base, runSeq.Add(1))
	return ns, "cf-" + ns
}

func eventually(t *testing.T, what string, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	var err error
	for time.Now().Before(deadline) {
		if err = fn(); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %v", what, err)
}

func createNamespace(t *testing.T, name string) {
	t.Helper()
	if err := k8sClient.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
}

func createClass(t *testing.T, name string) {
	t.Helper()
	c := &networkingv1.IngressClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       networkingv1.IngressClassSpec{Controller: ControllerName},
	}
	if err := k8sClient.Create(context.Background(), c); err != nil {
		t.Fatal(err)
	}
}

func createService(t *testing.T, ns, name string) {
	t.Helper()
	s := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": name},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 8080}},
		},
	}
	if err := k8sClient.Create(context.Background(), s); err != nil {
		t.Fatal(err)
	}
}

func newIngress(ns, name, class, hostname, svcName string) *networkingv1.Ingress {
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: networkingv1.IngressSpec{
			IngressClassName: ptr.To(class),
			Rules: []networkingv1.IngressRule{host(hostname,
				path("/", networkingv1.PathTypePrefix, svcName, networkingv1.ServiceBackendPort{Name: "http"}))},
		},
	}
}

// waitForTunnel returns the tunnel ID once the class's tunnel, Secret and
// cloudflared Deployment exist.
func waitForTunnel(t *testing.T, class string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	eventually(t, "tunnel, Secret and Deployment", func() error {
		tun, err := fakeCF.FindTunnel(ctx, TunnelName(testClusterName, class))
		if err != nil {
			return err
		}
		s := &corev1.Secret{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: secretName(class)}, s); err != nil {
			return err
		}
		if got := string(s.Data[secretKeyTunnelID]); got != tun.ID {
			return fmt.Errorf("Secret tunnel ID %q, want %q", got, tun.ID)
		}
		if string(s.Data[secretKeyToken]) != "token-"+tun.ID {
			return errors.New("Secret has the wrong token")
		}
		d := &appsv1.Deployment{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: deploymentName(class)}, d); err != nil {
			return err
		}
		if len(d.OwnerReferences) != 1 || d.OwnerReferences[0].Name != class || d.OwnerReferences[0].Kind != "IngressClass" {
			return fmt.Errorf("Deployment owner references = %+v", d.OwnerReferences)
		}
		env := d.Spec.Template.Spec.Containers[0].Env[0]
		if env.Name != "TUNNEL_TOKEN" || env.ValueFrom.SecretKeyRef.Name != secretName(class) {
			return fmt.Errorf("Deployment token env = %+v", env)
		}
		ic := &networkingv1.IngressClass{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: class}, ic); err != nil {
			return err
		}
		if !controllerutil.ContainsFinalizer(ic, Finalizer) {
			return errors.New("IngressClass has no finalizer")
		}
		id = tun.ID
		return nil
	})
	return id
}

// recordsFor returns "name -> content" for every DNS record pointing at the tunnel.
func recordsFor(tunnelID string) []string {
	var out []string
	for _, r := range fakeCF.Records() {
		if r.Content == cloudflare.TunnelTarget(tunnelID) {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out
}

func expectRecords(t *testing.T, tunnelID string, want ...string) {
	t.Helper()
	sort.Strings(want)
	eventually(t, fmt.Sprintf("DNS records %v", want), func() error {
		if got := recordsFor(tunnelID); !reflect.DeepEqual(got, want) && (len(got) != 0 || len(want) != 0) {
			return fmt.Errorf("records = %v", got)
		}
		return nil
	})
}

func expectHosts(t *testing.T, tunnelID string, want ...string) {
	t.Helper()
	eventually(t, fmt.Sprintf("tunnel config hosts %v", want), func() error {
		var got []string
		for _, r := range fakeCF.Config(tunnelID) {
			got = append(got, r.Hostname)
		}
		if !reflect.DeepEqual(got, want) && (len(got) != 0 || len(want) != 0) {
			return fmt.Errorf("config hosts = %v", got)
		}
		return nil
	})
}

func TestIngressLifecycle(t *testing.T) {
	ctx := context.Background()
	ns, cls := uniqueNames("lifecycle")
	createNamespace(t, ns)
	createClass(t, cls)
	tunnelID := waitForTunnel(t, cls)
	target := cloudflare.TunnelTarget(tunnelID)

	createService(t, ns, "web")
	ing := newIngress(ns, "web", cls, "a-"+ns+".example.com", "web")
	if err := k8sClient.Create(ctx, ing); err != nil {
		t.Fatal(err)
	}

	eventually(t, "tunnel config", func() error {
		want := []cloudflare.IngressRule{{Hostname: "a-" + ns + ".example.com", Service: "http://web." + ns + ".svc:8080"}}
		if got := fakeCF.Config(tunnelID); !reflect.DeepEqual(got, want) {
			return fmt.Errorf("config = %+v", got)
		}
		return nil
	})
	expectRecords(t, tunnelID, "a-"+ns+".example.com")
	key := client.ObjectKeyFromObject(ing)
	eventually(t, "Ingress status and finalizer", func() error {
		if err := k8sClient.Get(ctx, key, ing); err != nil {
			return err
		}
		if !controllerutil.ContainsFinalizer(ing, Finalizer) {
			return errors.New("no finalizer")
		}
		lb := ing.Status.LoadBalancer.Ingress
		if len(lb) != 1 || lb[0].Hostname != target {
			return fmt.Errorf("status = %+v", lb)
		}
		return nil
	})

	// Changing the hostname moves the DNS record.
	if err := k8sClient.Get(ctx, key, ing); err != nil {
		t.Fatal(err)
	}
	ing.Spec.Rules[0].Host = "b-" + ns + ".example.com"
	if err := k8sClient.Update(ctx, ing); err != nil {
		t.Fatal(err)
	}
	expectHosts(t, tunnelID, "b-"+ns+".example.com")
	expectRecords(t, tunnelID, "b-"+ns+".example.com")

	// Deleting the Ingress removes its rule and DNS, then lets it go.
	if err := k8sClient.Delete(ctx, ing); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Ingress deletion", func() error {
		err := k8sClient.Get(ctx, key, &networkingv1.Ingress{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("Ingress still exists: %w", err)
	})
	expectHosts(t, tunnelID)
	expectRecords(t, tunnelID)

	// Deleting the class deletes the tunnel and everything that pointed at it.
	second := newIngress(ns, "second", cls, "c-"+ns+".example.com", "web")
	if err := k8sClient.Create(ctx, second); err != nil {
		t.Fatal(err)
	}
	expectRecords(t, tunnelID, "c-"+ns+".example.com")
	if err := k8sClient.Delete(ctx, &networkingv1.IngressClass{ObjectMeta: metav1.ObjectMeta{Name: cls}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "IngressClass teardown", func() error {
		err := k8sClient.Get(ctx, types.NamespacedName{Name: cls}, &networkingv1.IngressClass{})
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("IngressClass still exists: %w", err)
		}
		if _, err := fakeCF.FindTunnel(ctx, TunnelName(testClusterName, cls)); !errors.Is(err, cloudflare.ErrNotFound) {
			return fmt.Errorf("tunnel still exists: %w", err)
		}
		if recs := recordsFor(tunnelID); len(recs) != 0 {
			return fmt.Errorf("records left: %v", recs)
		}
		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: secretName(cls)}, &corev1.Secret{})
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("Secret still exists: %w", err)
		}
		got := &networkingv1.Ingress{}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(second), got); err != nil {
			return err
		}
		if controllerutil.ContainsFinalizer(got, Finalizer) {
			return errors.New("remaining Ingress still has the finalizer")
		}
		if len(got.Status.LoadBalancer.Ingress) != 0 {
			return fmt.Errorf("remaining Ingress status not cleared: %+v", got.Status.LoadBalancer.Ingress)
		}
		return nil
	})
}

func TestDNSConflictIsNotOverwritten(t *testing.T) {
	ctx := context.Background()
	ns, cls := uniqueNames("conflict")
	createNamespace(t, ns)
	createClass(t, cls)
	tunnelID := waitForTunnel(t, cls)
	fakeCF.AddRecord(cloudflare.DNSRecord{ZoneID: "zone-example", Name: "taken-" + ns + ".example.com", Content: "elsewhere.example.net"})

	createService(t, ns, "web")
	ing := newIngress(ns, "web", cls, "taken-"+ns+".example.com", "web")
	if err := k8sClient.Create(ctx, ing); err != nil {
		t.Fatal(err)
	}
	expectHosts(t, tunnelID, "taken-"+ns+".example.com")
	eventually(t, "DNSConflict event", func() error {
		var evs eventsv1.EventList
		if err := k8sClient.List(ctx, &evs, client.InNamespace(ns)); err != nil {
			return err
		}
		for _, e := range evs.Items {
			if e.Reason == "DNSConflict" && e.Regarding.Name == "web" {
				return nil
			}
		}
		return fmt.Errorf("no DNSConflict event among %d events", len(evs.Items))
	})
	for _, r := range fakeCF.Records() {
		if r.Name == "taken-"+ns+".example.com" && r.Content != "elsewhere.example.net" {
			t.Fatalf("foreign record was overwritten: %+v", r)
		}
	}
	if recs := recordsFor(tunnelID); len(recs) != 0 {
		t.Fatalf("records created despite conflict: %v", recs)
	}
}

func TestServiceCreatedAfterIngress(t *testing.T) {
	ctx := context.Background()
	ns, cls := uniqueNames("late")
	createNamespace(t, ns)
	createClass(t, cls)
	tunnelID := waitForTunnel(t, cls)

	ing := newIngress(ns, "web", cls, ns+".example.com", "web")
	if err := k8sClient.Create(ctx, ing); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Ingress finalizer", func() error {
		got := &networkingv1.Ingress{}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ing), got); err != nil {
			return err
		}
		if !controllerutil.ContainsFinalizer(got, Finalizer) {
			return errors.New("no finalizer yet")
		}
		return nil
	})
	if cfg := fakeCF.Config(tunnelID); len(cfg) != 0 {
		t.Fatalf("rule published for a missing Service: %+v", cfg)
	}

	createService(t, ns, "web")
	expectHosts(t, tunnelID, ns+".example.com")
	expectRecords(t, tunnelID, ns+".example.com")
}

func TestIngressMovedToAnotherController(t *testing.T) {
	ctx := context.Background()
	ns, cls := uniqueNames("moved")
	createNamespace(t, ns)
	createClass(t, cls)
	tunnelID := waitForTunnel(t, cls)

	createService(t, ns, "web")
	ing := newIngress(ns, "web", cls, ns+".example.com", "web")
	if err := k8sClient.Create(ctx, ing); err != nil {
		t.Fatal(err)
	}
	expectRecords(t, tunnelID, ns+".example.com")

	key := client.ObjectKeyFromObject(ing)
	if err := k8sClient.Get(ctx, key, ing); err != nil {
		t.Fatal(err)
	}
	ing.Spec.IngressClassName = ptr.To("some-other-controller")
	if err := k8sClient.Update(ctx, ing); err != nil {
		t.Fatal(err)
	}
	expectHosts(t, tunnelID)
	expectRecords(t, tunnelID)
	eventually(t, "Ingress released", func() error {
		got := &networkingv1.Ingress{}
		if err := k8sClient.Get(ctx, key, got); err != nil {
			return err
		}
		if controllerutil.ContainsFinalizer(got, Finalizer) {
			return errors.New("finalizer still present")
		}
		if len(got.Status.LoadBalancer.Ingress) != 0 {
			return fmt.Errorf("status not cleared: %+v", got.Status.LoadBalancer.Ingress)
		}
		return nil
	})
}

func TestTunnelDeletedOutOfBand(t *testing.T) {
	ctx := context.Background()
	ns, cls := uniqueNames("oob")
	createNamespace(t, ns)
	createClass(t, cls)
	oldID := waitForTunnel(t, cls)

	createService(t, ns, "web")
	if err := k8sClient.Create(ctx, newIngress(ns, "web", cls, ns+".example.com", "web")); err != nil {
		t.Fatal(err)
	}
	expectRecords(t, oldID, ns+".example.com")

	if err := fakeCF.DeleteTunnel(ctx, oldID); err != nil {
		t.Fatal(err)
	}
	// Touch the class to trigger a reconcile instead of waiting for the resync.
	ic := &networkingv1.IngressClass{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: cls}, ic); err != nil {
		t.Fatal(err)
	}
	ic.Labels = map[string]string{"touched": "true"}
	if err := k8sClient.Update(ctx, ic); err != nil {
		t.Fatal(err)
	}

	var newID string
	eventually(t, "replacement tunnel", func() error {
		tun, err := fakeCF.FindTunnel(ctx, TunnelName(testClusterName, cls))
		if err != nil {
			return err
		}
		if tun.ID == oldID {
			return errors.New("still the old tunnel")
		}
		newID = tun.ID
		return nil
	})
	expectHosts(t, newID, ns+".example.com")
	expectRecords(t, newID, ns+".example.com")
	eventually(t, "cloudflared pods rolled to the new tunnel", func() error {
		d := &appsv1.Deployment{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: deploymentName(cls)}, d); err != nil {
			return err
		}
		if got := d.Spec.Template.Annotations[AnnotationTunnelID]; got != newID {
			return fmt.Errorf("pod template tunnel ID = %q, want %q", got, newID)
		}
		return nil
	})
}
