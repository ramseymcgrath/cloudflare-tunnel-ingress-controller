// Command controller runs the Cloudflare tunnel ingress controller.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ramseymcgrath/cloudflare-tunnel-ingress-controller/internal/cloudflare"
	"github.com/ramseymcgrath/cloudflare-tunnel-ingress-controller/internal/controller"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		metricsAddr   string
		probeAddr     string
		leaderElect   bool
		clusterName   string
		image         string
		replicas      int
		resyncPeriod  time.Duration
		namespaceFlag string
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Address the metrics endpoint binds to. Use 0 to disable.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the health probe endpoint binds to.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Enable leader election so only one replica reconciles at a time.")
	flag.StringVar(&clusterName, "cluster-name", "kubernetes", "Name of this cluster, used in tunnel names and DNS record comments.")
	flag.StringVar(&image, "cloudflared-image", "cloudflare/cloudflared:latest", "Image for the cloudflared Deployments.")
	flag.IntVar(&replicas, "cloudflared-replicas", 2, "Replicas of each cloudflared Deployment.")
	flag.DurationVar(&resyncPeriod, "resync-period", 10*time.Minute, "How often each IngressClass is reconciled to repair drift in Cloudflare.")
	flag.StringVar(&namespaceFlag, "namespace", "", "Namespace for cloudflared Deployments and token Secrets. Defaults to $POD_NAMESPACE.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	namespace := namespaceFlag
	if namespace == "" {
		namespace = os.Getenv("POD_NAMESPACE")
	}
	if namespace == "" {
		return errors.New("set --namespace or POD_NAMESPACE")
	}
	if clusterName == "" {
		return errors.New("--cluster-name must not be empty")
	}
	if replicas < 1 || replicas > 100 {
		return fmt.Errorf("--cloudflared-replicas must be between 1 and 100, got %d", replicas)
	}
	if resyncPeriod <= 0 {
		return fmt.Errorf("--resync-period must be positive, got %s", resyncPeriod)
	}

	cf, err := cloudflare.NewClient(os.Getenv("CLOUDFLARE_API_TOKEN"), os.Getenv("CLOUDFLARE_ACCOUNT_ID"))
	if err != nil {
		return fmt.Errorf("%w (set CLOUDFLARE_API_TOKEN and CLOUDFLARE_ACCOUNT_ID)", err)
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}

	// RBAC for Secrets and Deployments is limited to our namespace, so only cache them there.
	inNamespace := map[string]cache.Config{namespace: {}}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "cloudflare-tunnel-ingress-controller.ramseymcgrath.github.io",
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}:     {Namespaces: inNamespace},
			&appsv1.Deployment{}: {Namespaces: inNamespace},
		}},
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}

	r := &controller.TunnelReconciler{
		Client:              mgr.GetClient(),
		Recorder:            mgr.GetEventRecorder("cloudflare-tunnel-ingress-controller"),
		Cloudflare:          cf,
		Namespace:           namespace,
		ClusterName:         clusterName,
		CloudflaredImage:    image,
		CloudflaredReplicas: int32(replicas),
		ResyncPeriod:        resyncPeriod,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up controller: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}

	ctrl.Log.WithName("setup").Info("starting manager", "namespace", namespace, "cluster", clusterName)
	return mgr.Start(ctrl.SetupSignalHandler())
}
