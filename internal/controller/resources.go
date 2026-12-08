package controller

import (
	"crypto/sha256"
	"encoding/hex"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const (
	// AnnotationTunnelID on the cloudflared pod template records the tunnel the pods run.
	AnnotationTunnelID = AnnotationPrefix + "tunnel-id"

	secretKeyToken    = "token"
	secretKeyTunnelID = "tunnel-id"
	metricsPort       = 2000
)

// resourceName builds a DNS-1123 label of at most 63 characters from a
// prefix and an IngressClass name, adding a hash when it has to truncate.
func resourceName(prefix, class string) string {
	name := prefix + class
	if len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(class))
	suffix := "-" + hex.EncodeToString(sum[:])[:8]
	return name[:63-len(suffix)] + suffix
}

func metav1ObjectMeta(key types.NamespacedName) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}
}

func deploymentName(class string) string { return resourceName("cloudflared-", class) }
func secretName(class string) string     { return resourceName("cloudflared-token-", class) }

func selectorLabels(class string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":     "cloudflared",
		"app.kubernetes.io/instance": resourceName("", class),
	}
}

func commonLabels(class string) map[string]string {
	l := selectorLabels(class)
	l["app.kubernetes.io/managed-by"] = "cloudflare-tunnel-ingress-controller"
	return l
}

// mutateDeployment sets the desired state of the cloudflared Deployment while
// keeping fields the API server defaults.
// The tunnel ID goes into the pod template so that a replaced tunnel, whose
// token Secret keeps its name, rolls the pods onto the new token.
func mutateDeployment(d *appsv1.Deployment, class, tunnelID, image string, replicas int32) {
	if d.Labels == nil {
		d.Labels = map[string]string{}
	}
	for k, v := range commonLabels(class) {
		d.Labels[k] = v
	}
	d.Spec.Replicas = ptr.To(replicas)
	d.Spec.Selector = &metav1.LabelSelector{MatchLabels: selectorLabels(class)}
	d.Spec.Template.Labels = commonLabels(class)
	if d.Spec.Template.Annotations == nil {
		d.Spec.Template.Annotations = map[string]string{}
	}
	d.Spec.Template.Annotations[AnnotationTunnelID] = tunnelID

	pod := &d.Spec.Template.Spec
	pod.AutomountServiceAccountToken = ptr.To(false)
	pod.SecurityContext = &corev1.PodSecurityContext{
		RunAsNonRoot:   ptr.To(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}

	var c *corev1.Container
	for i := range pod.Containers {
		if pod.Containers[i].Name == "cloudflared" {
			c = &pod.Containers[i]
		}
	}
	if c == nil || len(pod.Containers) != 1 {
		pod.Containers = []corev1.Container{{Name: "cloudflared"}}
		c = &pod.Containers[0]
	}
	c.Image = image
	c.Command = []string{"cloudflared"}
	c.Args = []string{"tunnel", "--no-autoupdate", "--loglevel", "info", "--metrics", "0.0.0.0:2000", "run"}
	c.Env = []corev1.EnvVar{
		{
			Name: "TUNNEL_TOKEN",
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName(class)},
				Key:                  secretKeyToken,
			}},
		},
		// Normalize request paths before matching ingress rules, so encoded or
		// dot-segment paths cannot slip past path-based rules.
		{Name: "TUNNEL_DISABLE_PATH_NORMALIZATION", Value: "false"},
	}
	c.Ports = []corev1.ContainerPort{{Name: "metrics", ContainerPort: metricsPort, Protocol: corev1.ProtocolTCP}}
	probe := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
		Path:   "/ready",
		Port:   intstr.FromInt32(metricsPort),
		Scheme: corev1.URISchemeHTTP,
	}}
	c.LivenessProbe = &corev1.Probe{ProbeHandler: probe, InitialDelaySeconds: 10, PeriodSeconds: 10, FailureThreshold: 3, TimeoutSeconds: 1, SuccessThreshold: 1}
	c.ReadinessProbe = &corev1.Probe{ProbeHandler: probe, PeriodSeconds: 10, FailureThreshold: 1, TimeoutSeconds: 1, SuccessThreshold: 1}
	c.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	c.SecurityContext = &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		RunAsNonRoot:             ptr.To(true),
		RunAsUser:                ptr.To[int64](65532),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}
