/*
pool_resources.go builds the objects behind a tunnel pool: the Secret holding
the pool's tunnel config (it carries the server's connection secret), the
Deployment running `weft tunnel --config` replicas spread over different
nodes, and the PodDisruptionBudget that keeps one replica up through drains.
*/
package wefttunnel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
	weftresource "aquaduct.dev/weft-operator/internal/resource"
)

const (
	// PoolAppLabel marks tunnel pool pods and Deployments.
	PoolAppLabel = "weft-tunnel-pool"
	// PoolServerLabel names the WeftServer a pool serves.
	PoolServerLabel = "weft.aquaduct.dev/server"
	// PoolServingAnnotation is set on a pool Deployment once it has had a
	// ready replica. From then on the pool, not per-tunnel Deployments,
	// carries the server's tunnels, even while the pool rolls.
	PoolServingAnnotation = "weft.aquaduct.dev/pool-serving"
	// PoolConfigHashAnnotation is set on running pool pods (not the
	// template) to the hash of the config they should have; changing it
	// makes the kubelet refresh the pod's config volume at once.
	PoolConfigHashAnnotation = "weft.aquaduct.dev/config-hash"
	// poolConfigKey is the Secret key and file name of the config.
	poolConfigKey  = "tunnels.json"
	poolConfigDir  = "/etc/weft"
	poolHealthPort = 8080
)

// PoolName is the name of the Deployment, Secret and PDB of the pool for a
// WeftServer. Long server names are shortened with a hash so pod names stay
// valid.
func PoolName(serverName string) string {
	name := "weft-tunnels-" + serverName
	if len(name) <= 52 {
		return name
	}
	sum := sha256.Sum256([]byte(serverName))
	return name[:43] + "-" + hex.EncodeToString(sum[:])[:8]
}

func poolLabels(serverName string) map[string]string {
	return map[string]string{
		"app":           PoolAppLabel,
		PoolServerLabel: serverName,
		"created-by":    "weft-operator",
	}
}

// poolTunnel is one entry of the config file `weft tunnel --config` reads.
type poolTunnel struct {
	Name    string `json:"name"`
	Server  string `json:"server"`
	Local   string `json:"local"`
	Remote  string `json:"remote"`
	Replica bool   `json:"replica"`
}

// qualifySrcURL makes a bare Service host ("web:80") resolvable from the pool's
// namespace by adding the tunnel's namespace ("web.<ns>.svc:80"). Hosts with
// a dot, IP addresses and localhost are left alone.
func qualifySrcURL(src, namespace string) string {
	u, err := url.Parse(src)
	if err != nil || u.Host == "" {
		return src
	}
	host := u.Hostname()
	if host == "" || strings.Contains(host, ".") || host == "localhost" || net.ParseIP(host) != nil {
		return src
	}
	q := host + "." + namespace + ".svc"
	if p := u.Port(); p != "" {
		u.Host = net.JoinHostPort(q, p)
	} else {
		u.Host = q
	}
	return u.String()
}

// poolConfig renders the config for every tunnel of server. Tunnels missing a
// URL are skipped, and a name already taken by another namespace's tunnel is
// skipped (the server knows tunnels by name only); skipped reports both.
func poolConfig(server *weftv1alpha1.WeftServer, tunnels []weftv1alpha1.WeftTunnel, replica bool) ([]byte, []string, error) {
	sorted := append([]weftv1alpha1.WeftTunnel(nil), tunnels...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Name != sorted[j].Name {
			return sorted[i].Name < sorted[j].Name
		}
		return sorted[i].Namespace < sorted[j].Namespace
	})
	var cfg struct {
		Tunnels []poolTunnel `json:"tunnels"`
	}
	cfg.Tunnels = []poolTunnel{}
	seen := make(map[string]string)
	var skipped []string
	for _, t := range sorted {
		if t.DeletionTimestamp != nil {
			continue
		}
		if t.Spec.SrcURL == "" || t.Spec.DstURL == "" {
			skipped = append(skipped, fmt.Sprintf("%s/%s: srcURL or dstURL is empty", t.Namespace, t.Name))
			continue
		}
		if ns, dup := seen[t.Name]; dup {
			skipped = append(skipped, fmt.Sprintf("%s/%s: tunnel name already used by %s/%s", t.Namespace, t.Name, ns, t.Name))
			continue
		}
		seen[t.Name] = t.Namespace
		cfg.Tunnels = append(cfg.Tunnels, poolTunnel{
			Name:    t.Name,
			Server:  server.Spec.ConnectionString,
			Local:   qualifySrcURL(t.Spec.SrcURL, t.Namespace),
			Remote:  t.Spec.DstURL,
			Replica: replica,
		})
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	return b, skipped, err
}

// mutatePoolDeployment sets the fields of the pool Deployment the operator
// owns, leaving API-server defaults in place so updates are no-ops when
// nothing changed.
func mutatePoolDeployment(dep *appsv1.Deployment, serverName string, replicas int32, image string) {
	labels := poolLabels(serverName)
	name := PoolName(serverName)
	dep.Labels = labels
	dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
	dep.Spec.Replicas = &replicas
	dep.Spec.MinReadySeconds = 10
	maxUnavailable := intstr.FromInt32(0)
	maxSurge := intstr.FromInt32(1)
	dep.Spec.Strategy = appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{
			MaxUnavailable: &maxUnavailable,
			MaxSurge:       &maxSurge,
		},
	}
	tmpl := &dep.Spec.Template
	tmpl.Labels = labels

	// Never two replicas on one node while another schedulable node exists.
	// A spread constraint, not anti-affinity: on a one-node cluster both
	// replicas still run, and a rolling update can still surge.
	honor := corev1.NodeInclusionPolicyHonor
	tmpl.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
		MaxSkew:           1,
		TopologyKey:       corev1.LabelHostname,
		WhenUnsatisfiable: corev1.DoNotSchedule,
		LabelSelector:     &metav1.LabelSelector{MatchLabels: labels},
		NodeTaintsPolicy:  &honor,
	}}

	if len(tmpl.Spec.Volumes) == 0 {
		tmpl.Spec.Volumes = []corev1.Volume{{Name: "config"}}
	}
	vol := &tmpl.Spec.Volumes[0]
	vol.Name = "config"
	if vol.Secret == nil {
		vol.Secret = &corev1.SecretVolumeSource{}
	}
	vol.Secret.SecretName = name

	c := containerByName(&tmpl.Spec.Containers, "tunnels")
	c.Image = image
	c.ImagePullPolicy = weftresource.PullPolicy(image)
	c.Args = []string{
		"tunnel",
		"--config=" + poolConfigDir + "/" + poolConfigKey,
		fmt.Sprintf("--health-addr=:%d", poolHealthPort),
	}
	c.Ports = []corev1.ContainerPort{{Name: "health", ContainerPort: poolHealthPort, Protocol: corev1.ProtocolTCP}}
	c.VolumeMounts = []corev1.VolumeMount{{Name: "config", MountPath: poolConfigDir, ReadOnly: true}}
	setProbe := func(p **corev1.Probe, path string, period, failures int32) {
		if *p == nil {
			*p = &corev1.Probe{}
		}
		if (*p).HTTPGet == nil {
			(*p).HTTPGet = &corev1.HTTPGetAction{}
		}
		(*p).HTTPGet.Path = path
		(*p).HTTPGet.Port = intstr.FromString("health")
		(*p).PeriodSeconds = period
		(*p).FailureThreshold = failures
	}
	setProbe(&c.ReadinessProbe, "/readyz", 5, 3)
	setProbe(&c.LivenessProbe, "/healthz", 20, 3)
	if c.Resources.Requests == nil {
		c.Resources.Requests = corev1.ResourceList{}
	}
	c.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("20m")
	c.Resources.Requests[corev1.ResourceMemory] = resource.MustParse("64Mi")
	if c.Resources.Limits == nil {
		c.Resources.Limits = corev1.ResourceList{}
	}
	c.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("1Gi")
}
