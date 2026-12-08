// Package controller reconciles IngressClasses handled by this controller
// into Cloudflare tunnels, and their Ingresses into tunnel ingress rules and
// DNS records.
package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/recorder"

	"github.com/ramseymcgrath/cloudflare-tunnel-ingress-controller/internal/cloudflare"
)

const (
	// ControllerName is the IngressClass spec.controller value this controller handles.
	ControllerName = "github.com/ramseymcgrath/cloudflare-tunnel-ingress-controller"
	// Finalizer guards IngressClasses (tunnel cleanup) and Ingresses (DNS cleanup).
	Finalizer = "cloudflare-tunnel.ramseymcgrath.github.io/cleanup"

	annotationDefaultClass = "ingressclass.kubernetes.io/is-default-class"
	annotationLegacyClass  = "kubernetes.io/ingress.class"
	ingressServiceIndex    = "cloudflare-tunnel.ingress.services"
)

// TunnelReconciler keeps one remotely managed Cloudflare tunnel per IngressClass,
// with a cloudflared Deployment running it and DNS records pointing at it.
type TunnelReconciler struct {
	client.Client
	Recorder   recorder.EventRecorder
	Cloudflare cloudflare.API

	// Namespace holds the cloudflared Deployments and token Secrets.
	Namespace string
	// ClusterName is part of each tunnel's name, so several clusters can share an account.
	ClusterName         string
	CloudflaredImage    string
	CloudflaredReplicas int32
	// ResyncPeriod is how often a healthy class is reconciled to repair drift in Cloudflare.
	ResyncPeriod time.Duration
}

// TunnelName is the Cloudflare tunnel name used for an IngressClass.
func TunnelName(clusterName, class string) string {
	return fmt.Sprintf("k8s-%s-%s", clusterName, class)
}

// Reconcile implements reconcile.Reconciler.
func (r *TunnelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	class := &networkingv1.IngressClass{}
	if err := r.Get(ctx, req.NamespacedName, class); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if class.Spec.Controller != ControllerName {
		return ctrl.Result{}, nil
	}

	ours, defaultClass, err := r.ourClasses(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	mine, orphans, err := r.classIngresses(ctx, class.Name, ours, defaultClass)
	if err != nil {
		return ctrl.Result{}, err
	}

	if !class.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalizeClass(ctx, class, mine, orphans)
	}

	if controllerutil.AddFinalizer(class, Finalizer) {
		if err := r.Update(ctx, class); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer to IngressClass: %w", err)
		}
	}

	tunnelID, err := r.ensureTunnel(ctx, class)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.ensureDeployment(ctx, class, tunnelID); err != nil {
		return ctrl.Result{}, err
	}

	var live, deleting []*networkingv1.Ingress
	for _, ing := range mine {
		if ing.DeletionTimestamp.IsZero() {
			live = append(live, ing)
		} else {
			deleting = append(deleting, ing)
		}
	}
	for _, ing := range live {
		if err := r.addIngressFinalizer(ctx, ing); err != nil {
			return ctrl.Result{}, err
		}
	}

	services, err := r.referencedServices(ctx, live)
	if err != nil {
		return ctrl.Result{}, err
	}
	rules, hosts, problems := buildRules(live, services)
	for _, p := range problems {
		r.Recorder.Eventf(p.ingress, class, corev1.EventTypeWarning, p.reason, "Reconcile", "%s", p.message)
	}

	if err := r.Cloudflare.UpdateTunnelConfig(ctx, tunnelID, rules); err != nil {
		if errors.Is(err, cloudflare.ErrNotFound) {
			// The tunnel was deleted outside the controller. Forget it so the
			// next reconcile finds or creates a tunnel and a fresh token.
			logger.Info("tunnel no longer exists in Cloudflare, recreating", "tunnelID", tunnelID)
			// Its CNAMEs would otherwise look like foreign records to the new tunnel.
			if err := r.deleteTunnelDNS(ctx, tunnelID); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.deleteSecret(ctx, class.Name); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}

	dnsErr := r.syncDNS(ctx, class, tunnelID, hosts, hostOwners(live))

	target := cloudflare.TunnelTarget(tunnelID)
	for _, ing := range live {
		if err := r.setIngressStatus(ctx, ing, target); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Only release deleted and orphaned Ingresses once DNS no longer points at them.
	if dnsErr != nil {
		return ctrl.Result{}, dnsErr
	}
	for _, ing := range deleting {
		if err := r.removeIngressFinalizer(ctx, ing); err != nil {
			return ctrl.Result{}, err
		}
	}
	for _, ing := range orphans {
		if err := r.releaseOrphan(ctx, ing); err != nil {
			return ctrl.Result{}, err
		}
	}

	logger.V(1).Info("reconciled tunnel", "tunnelID", tunnelID, "rules", len(rules), "hostnames", len(hosts))
	return ctrl.Result{RequeueAfter: r.ResyncPeriod}, nil
}

// ourClasses returns the names of IngressClasses handled by this controller
// and the name of the default one among them, if any.
func (r *TunnelReconciler) ourClasses(ctx context.Context) (map[string]bool, string, error) {
	var list networkingv1.IngressClassList
	if err := r.List(ctx, &list); err != nil {
		return nil, "", fmt.Errorf("list IngressClasses: %w", err)
	}
	ours := map[string]bool{}
	var defaults []string
	for i := range list.Items {
		c := &list.Items[i]
		if c.Spec.Controller != ControllerName {
			continue
		}
		ours[c.Name] = true
		if c.Annotations[annotationDefaultClass] == "true" && c.DeletionTimestamp.IsZero() {
			defaults = append(defaults, c.Name)
		}
	}
	// Kubernetes rejects new class-less Ingresses when several defaults exist,
	// so only a single default class picks up existing class-less ones.
	if len(defaults) == 1 {
		return ours, defaults[0], nil
	}
	return ours, "", nil
}

// ingressClassName returns the class an Ingress asks for, falling back to
// the legacy annotation and then to the default class.
func ingressClassName(ing *networkingv1.Ingress, defaultClass string) string {
	if ing.Spec.IngressClassName != nil && *ing.Spec.IngressClassName != "" {
		return *ing.Spec.IngressClassName
	}
	if v := ing.Annotations[annotationLegacyClass]; v != "" {
		return v
	}
	return defaultClass
}

// classIngresses returns the Ingresses of a class, sorted oldest first, and
// the Ingresses that carry this controller's finalizer but no longer use any
// of its classes.
func (r *TunnelReconciler) classIngresses(ctx context.Context, class string, ours map[string]bool, defaultClass string) (mine, orphans []*networkingv1.Ingress, err error) {
	var list networkingv1.IngressList
	if err := r.List(ctx, &list); err != nil {
		return nil, nil, fmt.Errorf("list Ingresses: %w", err)
	}
	for i := range list.Items {
		ing := &list.Items[i]
		name := ingressClassName(ing, defaultClass)
		switch {
		case name == class:
			mine = append(mine, ing)
		case !ours[name] && controllerutil.ContainsFinalizer(ing, Finalizer):
			orphans = append(orphans, ing)
		}
	}
	sort.SliceStable(mine, func(i, j int) bool {
		a, b := mine[i], mine[j]
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	return mine, orphans, nil
}

// ensureTunnel returns the class's tunnel ID, creating the tunnel and the
// token Secret when needed.
func (r *TunnelReconciler) ensureTunnel(ctx context.Context, class *networkingv1.IngressClass) (string, error) {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: r.Namespace, Name: secretName(class.Name)}
	err := r.Get(ctx, key, secret)
	if err == nil && len(secret.Data[secretKeyTunnelID]) > 0 && len(secret.Data[secretKeyToken]) > 0 {
		return string(secret.Data[secretKeyTunnelID]), nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("get tunnel Secret: %w", err)
	}

	name := TunnelName(r.ClusterName, class.Name)
	tunnel, err := r.Cloudflare.FindTunnel(ctx, name)
	if errors.Is(err, cloudflare.ErrNotFound) {
		tunnel, err = r.Cloudflare.CreateTunnel(ctx, name)
		if err == nil {
			r.Recorder.Eventf(class, nil, corev1.EventTypeNormal, "TunnelCreated", "Reconcile", "Created Cloudflare tunnel %s (%s)", name, tunnel.ID)
		}
	}
	if err != nil {
		return "", err
	}
	token, err := r.Cloudflare.TunnelToken(ctx, tunnel.ID)
	if err != nil {
		return "", err
	}

	secret = &corev1.Secret{ObjectMeta: metav1ObjectMeta(key)}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		for k, v := range commonLabels(class.Name) {
			secret.Labels[k] = v
		}
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{
			secretKeyTunnelID: []byte(tunnel.ID),
			secretKeyToken:    []byte(token),
		}
		return controllerutil.SetControllerReference(class, secret, r.Scheme())
	}); err != nil {
		return "", fmt.Errorf("write tunnel Secret: %w", err)
	}
	return tunnel.ID, nil
}

func (r *TunnelReconciler) ensureDeployment(ctx context.Context, class *networkingv1.IngressClass, tunnelID string) error {
	d := &appsv1.Deployment{ObjectMeta: metav1ObjectMeta(types.NamespacedName{Namespace: r.Namespace, Name: deploymentName(class.Name)})}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, d, func() error {
		mutateDeployment(d, class.Name, tunnelID, r.CloudflaredImage, r.CloudflaredReplicas)
		return controllerutil.SetControllerReference(class, d, r.Scheme())
	})
	if err != nil {
		return fmt.Errorf("write cloudflared Deployment: %w", err)
	}
	return nil
}

func (r *TunnelReconciler) deleteSecret(ctx context.Context, class string) error {
	s := &corev1.Secret{ObjectMeta: metav1ObjectMeta(types.NamespacedName{Namespace: r.Namespace, Name: secretName(class)})}
	if err := r.Delete(ctx, s); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete tunnel Secret: %w", err)
	}
	return nil
}

func (r *TunnelReconciler) referencedServices(ctx context.Context, ingresses []*networkingv1.Ingress) (map[string]*corev1.Service, error) {
	out := map[string]*corev1.Service{}
	for _, ing := range ingresses {
		for _, key := range serviceKeys(ing) {
			if _, done := out[key]; done {
				continue
			}
			ns, name, _ := strings.Cut(key, "/")
			svc := &corev1.Service{}
			err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, svc)
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("get Service %s: %w", key, err)
			}
			out[key] = svc
		}
	}
	return out, nil
}

// serviceKeys lists the "namespace/name" of every Service an Ingress routes to.
func serviceKeys(ing *networkingv1.Ingress) []string {
	var keys []string
	for _, rule := range ing.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, p := range rule.HTTP.Paths {
			if p.Backend.Service != nil {
				keys = append(keys, ing.Namespace+"/"+p.Backend.Service.Name)
			}
		}
	}
	return keys
}

func hostOwners(ingresses []*networkingv1.Ingress) map[string][]*networkingv1.Ingress {
	out := map[string][]*networkingv1.Ingress{}
	for _, ing := range ingresses {
		for _, rule := range ing.Spec.Rules {
			if rule.Host != "" && !containsIngress(out[rule.Host], ing) {
				out[rule.Host] = append(out[rule.Host], ing)
			}
		}
	}
	return out
}

func containsIngress(list []*networkingv1.Ingress, ing *networkingv1.Ingress) bool {
	for _, i := range list {
		if i == ing {
			return true
		}
	}
	return false
}

// zoneFor returns the zone with the longest name that is a suffix of host.
func zoneFor(host string, zones []cloudflare.Zone) *cloudflare.Zone {
	host = strings.TrimPrefix(strings.ToLower(host), "*.")
	var best *cloudflare.Zone
	for i := range zones {
		z := &zones[i]
		name := strings.ToLower(z.Name)
		if (host == name || strings.HasSuffix(host, "."+name)) && (best == nil || len(name) > len(best.Name)) {
			best = z
		}
	}
	return best
}

// syncDNS makes every hostname a proxied CNAME to the tunnel, and removes
// CNAMEs pointing at the tunnel that no Ingress asks for any more. A record
// that points elsewhere is never overwritten.
func (r *TunnelReconciler) syncDNS(ctx context.Context, class *networkingv1.IngressClass, tunnelID string, hosts []string, owners map[string][]*networkingv1.Ingress) error {
	zones, err := r.Cloudflare.ListZones(ctx)
	if err != nil {
		return err
	}
	target := cloudflare.TunnelTarget(tunnelID)
	comment := fmt.Sprintf("Managed by cloudflare-tunnel-ingress-controller (cluster %s, IngressClass %s)", r.ClusterName, class.Name)
	warn := func(host, reason, msg string, args ...any) {
		for _, ing := range owners[host] {
			r.Recorder.Eventf(ing, class, corev1.EventTypeWarning, reason, "SyncDNS", msg, args...)
		}
	}

	var errs []error
	desired := map[string]bool{}
	for _, host := range hosts {
		host = strings.ToLower(host)
		desired[host] = true
		zone := zoneFor(host, zones)
		if zone == nil {
			warn(host, "NoZone", "No Cloudflare zone in the account matches hostname %s", host)
			continue
		}
		existing, err := r.Cloudflare.ListCNAMEs(ctx, zone.ID, host, "")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		owned, foreign := false, ""
		for _, rec := range existing {
			if strings.EqualFold(rec.Content, target) {
				owned = true
			} else {
				foreign = rec.Content
			}
		}
		switch {
		case owned:
		case foreign != "":
			warn(host, "DNSConflict", "CNAME %s already points to %s; not overwriting it", host, foreign)
		default:
			if err := r.Cloudflare.CreateCNAME(ctx, zone.ID, host, target, comment); err != nil {
				warn(host, "DNSError", "Creating CNAME %s failed: %v", host, err)
				errs = append(errs, err)
				continue
			}
			for _, ing := range owners[host] {
				r.Recorder.Eventf(ing, class, corev1.EventTypeNormal, "DNSRecordCreated", "SyncDNS", "Created CNAME %s -> %s", host, target)
			}
		}
	}

	for _, zone := range zones {
		recs, err := r.Cloudflare.ListCNAMEs(ctx, zone.ID, "", target)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, rec := range recs {
			if desired[strings.ToLower(rec.Name)] {
				continue
			}
			if err := r.Cloudflare.DeleteDNSRecord(ctx, zone.ID, rec.ID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// deleteTunnelDNS removes every CNAME pointing at the tunnel.
func (r *TunnelReconciler) deleteTunnelDNS(ctx context.Context, tunnelID string) error {
	zones, err := r.Cloudflare.ListZones(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, zone := range zones {
		recs, err := r.Cloudflare.ListCNAMEs(ctx, zone.ID, "", cloudflare.TunnelTarget(tunnelID))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, rec := range recs {
			if err := r.Cloudflare.DeleteDNSRecord(ctx, zone.ID, rec.ID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// finalizeClass tears down DNS, cloudflared and the tunnel, then releases the
// class's Ingresses and the class itself.
func (r *TunnelReconciler) finalizeClass(ctx context.Context, class *networkingv1.IngressClass, mine, orphans []*networkingv1.Ingress) error {
	if !controllerutil.ContainsFinalizer(class, Finalizer) {
		return nil
	}

	tunnelID := ""
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: secretName(class.Name)}, secret)
	switch {
	case err == nil && len(secret.Data[secretKeyTunnelID]) > 0:
		tunnelID = string(secret.Data[secretKeyTunnelID])
	case err != nil && !apierrors.IsNotFound(err):
		return fmt.Errorf("get tunnel Secret: %w", err)
	default:
		t, err := r.Cloudflare.FindTunnel(ctx, TunnelName(r.ClusterName, class.Name))
		if err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			return err
		}
		if t != nil {
			tunnelID = t.ID
		}
	}

	if tunnelID != "" {
		if err := r.deleteTunnelDNS(ctx, tunnelID); err != nil {
			return err
		}
	}
	d := &appsv1.Deployment{ObjectMeta: metav1ObjectMeta(types.NamespacedName{Namespace: r.Namespace, Name: deploymentName(class.Name)})}
	if err := r.Delete(ctx, d, client.PropagationPolicy("Foreground")); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete cloudflared Deployment: %w", err)
	}
	if tunnelID != "" {
		if err := r.Cloudflare.DeleteTunnel(ctx, tunnelID); err != nil {
			return err
		}
		r.Recorder.Eventf(class, nil, corev1.EventTypeNormal, "TunnelDeleted", "Finalize", "Deleted Cloudflare tunnel %s", tunnelID)
	}
	if err := r.deleteSecret(ctx, class.Name); err != nil {
		return err
	}

	for _, ing := range append(mine, orphans...) {
		if err := r.releaseOrphan(ctx, ing); err != nil {
			return err
		}
	}

	controllerutil.RemoveFinalizer(class, Finalizer)
	if err := r.Update(ctx, class); err != nil {
		return fmt.Errorf("remove finalizer from IngressClass: %w", err)
	}
	return nil
}

func (r *TunnelReconciler) addIngressFinalizer(ctx context.Context, ing *networkingv1.Ingress) error {
	if controllerutil.ContainsFinalizer(ing, Finalizer) {
		return nil
	}
	patch := client.MergeFromWithOptions(ing.DeepCopy(), client.MergeFromWithOptimisticLock{})
	controllerutil.AddFinalizer(ing, Finalizer)
	if err := r.Patch(ctx, ing, patch); err != nil {
		return fmt.Errorf("add finalizer to Ingress %s/%s: %w", ing.Namespace, ing.Name, err)
	}
	return nil
}

func (r *TunnelReconciler) removeIngressFinalizer(ctx context.Context, ing *networkingv1.Ingress) error {
	if !controllerutil.ContainsFinalizer(ing, Finalizer) {
		return nil
	}
	patch := client.MergeFromWithOptions(ing.DeepCopy(), client.MergeFromWithOptimisticLock{})
	controllerutil.RemoveFinalizer(ing, Finalizer)
	if err := r.Patch(ctx, ing, patch); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("remove finalizer from Ingress %s/%s: %w", ing.Namespace, ing.Name, err)
	}
	return nil
}

// releaseOrphan clears the load balancer status this controller wrote and
// removes the finalizer. Any of our classes may release an orphan, so the
// status is recognised by its tunnel hostname rather than a specific tunnel.
func (r *TunnelReconciler) releaseOrphan(ctx context.Context, ing *networkingv1.Ingress) error {
	if ing.DeletionTimestamp.IsZero() {
		lb := ing.Status.LoadBalancer.Ingress
		if len(lb) == 1 && strings.HasSuffix(lb[0].Hostname, cloudflare.TunnelTarget("")) {
			if err := r.setIngressStatus(ctx, ing, ""); err != nil {
				return err
			}
		}
	}
	return r.removeIngressFinalizer(ctx, ing)
}

// setIngressStatus points the Ingress's load balancer status at the tunnel,
// or clears it when target is empty.
func (r *TunnelReconciler) setIngressStatus(ctx context.Context, ing *networkingv1.Ingress, target string) error {
	var want []networkingv1.IngressLoadBalancerIngress
	if target != "" {
		want = []networkingv1.IngressLoadBalancerIngress{{Hostname: target}}
	}
	if equality.Semantic.DeepEqual(ing.Status.LoadBalancer.Ingress, want) {
		return nil
	}
	patch := client.MergeFrom(ing.DeepCopy())
	ing.Status.LoadBalancer.Ingress = want
	if err := r.Status().Patch(ctx, ing, patch); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("update status of Ingress %s/%s: %w", ing.Namespace, ing.Name, err)
	}
	return nil
}

// SetupWithManager registers the controller and its watches.
func (r *TunnelReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ctx := context.Background()
	if err := mgr.GetFieldIndexer().IndexField(ctx, &networkingv1.Ingress{}, ingressServiceIndex, func(o client.Object) []string {
		return serviceKeys(o.(*networkingv1.Ingress))
	}); err != nil {
		return fmt.Errorf("index Ingresses by Service: %w", err)
	}

	isOurs := predicate.NewPredicateFuncs(func(o client.Object) bool {
		c, ok := o.(*networkingv1.IngressClass)
		return ok && c.Spec.Controller == ControllerName
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("tunnel").
		For(&networkingv1.IngressClass{}, builder.WithPredicates(isOurs)).
		Owns(&appsv1.Deployment{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&corev1.Secret{}, builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		Watches(&networkingv1.Ingress{}, handler.EnqueueRequestsFromMapFunc(r.mapIngress)).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(r.mapService)).
		Complete(r)
}

// mapIngress enqueues the class an Ingress belongs to. An Ingress that holds
// the finalizer but names none of our classes enqueues all of them, so the
// class that used to own it can release it.
func (r *TunnelReconciler) mapIngress(ctx context.Context, o client.Object) []reconcile.Request {
	ing, ok := o.(*networkingv1.Ingress)
	if !ok {
		return nil
	}
	ours, defaultClass, err := r.ourClasses(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "map Ingress to IngressClass")
		return nil
	}
	if name := ingressClassName(ing, defaultClass); ours[name] {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name}}}
	}
	if !controllerutil.ContainsFinalizer(ing, Finalizer) {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(ours))
	for name := range ours {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	}
	return reqs
}

// mapService enqueues the classes of Ingresses routing to a Service.
func (r *TunnelReconciler) mapService(ctx context.Context, o client.Object) []reconcile.Request {
	var list networkingv1.IngressList
	if err := r.List(ctx, &list, client.MatchingFields{ingressServiceIndex: o.GetNamespace() + "/" + o.GetName()}); err != nil {
		log.FromContext(ctx).Error(err, "map Service to Ingresses")
		return nil
	}
	ours, defaultClass, err := r.ourClasses(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "map Service to IngressClass")
		return nil
	}
	seen := map[string]bool{}
	var reqs []reconcile.Request
	for i := range list.Items {
		name := ingressClassName(&list.Items[i], defaultClass)
		if ours[name] && !seen[name] {
			seen[name] = true
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
		}
	}
	return reqs
}
