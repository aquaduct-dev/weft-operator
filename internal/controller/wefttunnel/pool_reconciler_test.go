/*
pool_reconciler_test.go runs the tunnel pool against envtest: a pool is made
only for servers that support replicas, it carries every tunnel of its server
in its config Secret, per-tunnel Deployments go once the pool has served, and
they come back if the server turns out not to support replicas.
*/
package wefttunnel_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
	wefttunnel "aquaduct.dev/weft-operator/internal/controller/wefttunnel"
)

// fakeFeatures answers Supports from fields the test sets.
type fakeFeatures struct {
	mu        sync.Mutex
	supported bool
	known     bool
}

func (f *fakeFeatures) Supports(context.Context, string, string) (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.supported, f.known
}

func (f *fakeFeatures) set(supported, known bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.supported, f.known = supported, known
}

var _ = Describe("Tunnel pools", func() {
	var (
		ns       string
		features *fakeFeatures
		pool     *wefttunnel.Pool
		poolR    *wefttunnel.TunnelPoolReconciler
		tunnelR  *wefttunnel.WeftTunnelReconciler
		server   *weftv1alpha1.WeftServer
		n        int
	)

	reconcilePool := func(ctx context.Context) {
		_, err := poolR.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: server.Name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
	}
	reconcileTunnel := func(ctx context.Context, name string) {
		_, err := tunnelR.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
	}
	getPool := func(ctx context.Context) (*appsv1.Deployment, error) {
		var dep appsv1.Deployment
		err := k8sClient.Get(ctx, types.NamespacedName{Name: wefttunnel.PoolName(server.Name), Namespace: ns}, &dep)
		return &dep, err
	}
	legacyName := func(tunnel string) string { return fmt.Sprintf("tunnel-%s-to-%s", tunnel, server.Name) }
	legacyExists := func(ctx context.Context, tunnel string) bool {
		var dep appsv1.Deployment
		err := k8sClient.Get(ctx, types.NamespacedName{Name: legacyName(tunnel), Namespace: ns}, &dep)
		return err == nil
	}

	BeforeEach(func(ctx context.Context) {
		n++
		ns = fmt.Sprintf("pool-%d", n)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		features = &fakeFeatures{supported: true, known: true}
		pool = &wefttunnel.Pool{Replicas: 2, Features: features}
		poolR = &wefttunnel.TunnelPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), WeftImage: "ghcr.io/aquaduct-dev/weft:e2e", Pool: pool}
		tunnelR = &wefttunnel.WeftTunnelReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), WeftImage: "ghcr.io/aquaduct-dev/weft:e2e", Pool: pool}

		server = &weftv1alpha1.WeftServer{
			ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: ns},
			Spec: weftv1alpha1.WeftServerSpec{
				Location:         weftv1alpha1.WeftServerLocationExternal,
				ConnectionString: "weft://secret@203.0.113.7:9092",
			},
		}
		Expect(k8sClient.Create(ctx, server)).To(Succeed())
		for _, t := range []struct{ name, src string }{{"web", "http://web:80"}, {"ssh", "tcp://metis.ssh.svc:22"}} {
			Expect(k8sClient.Create(ctx, &weftv1alpha1.WeftTunnel{
				ObjectMeta: metav1.ObjectMeta{Name: t.name, Namespace: ns},
				// Pinned to this spec's server: other specs leave servers in
				// weft-system, which untargeted tunnels would also use.
				Spec: weftv1alpha1.WeftTunnelSpec{SrcURL: t.src, DstURL: "https://" + t.name + ".example", TargetServers: []string{"edge"}},
			})).To(Succeed())
		}
	})

	It("carries every tunnel of a server that supports replicas, then takes over from per-tunnel Deployments", func(ctx context.Context) {
		By("keeping per-tunnel Deployments until the pool has served")
		reconcileTunnel(ctx, "web")
		Expect(legacyExists(ctx, "web")).To(BeTrue())

		reconcilePool(ctx)
		dep, err := getPool(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(*dep.Spec.Replicas).To(Equal(int32(2)))
		Expect(dep.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
		Expect(dep.Spec.Strategy.RollingUpdate.MaxUnavailable.IntValue()).To(Equal(0))
		spread := dep.Spec.Template.Spec.TopologySpreadConstraints
		Expect(spread).To(HaveLen(1))
		Expect(spread[0].TopologyKey).To(Equal(corev1.LabelHostname))
		Expect(spread[0].MaxSkew).To(Equal(int32(1)))
		Expect(spread[0].WhenUnsatisfiable).To(Equal(corev1.DoNotSchedule))
		Expect(dep.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--config=/etc/weft/tunnels.json"))
		Expect(dep.Annotations).NotTo(HaveKey(wefttunnel.PoolServingAnnotation))

		var secret corev1.Secret
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wefttunnel.PoolName(server.Name), Namespace: ns}, &secret)).To(Succeed())
		var cfg struct {
			Tunnels []struct {
				Name, Server, Local, Remote string
				Replica                     bool
			} `json:"tunnels"`
		}
		Expect(json.Unmarshal(secret.Data["tunnels.json"], &cfg)).To(Succeed())
		Expect(cfg.Tunnels).To(HaveLen(2))
		Expect(cfg.Tunnels[0].Name).To(Equal("ssh"))
		Expect(cfg.Tunnels[1].Local).To(Equal("http://web." + ns + ".svc:80"))
		Expect(cfg.Tunnels[1].Replica).To(BeTrue())

		var pdb policyv1.PodDisruptionBudget
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wefttunnel.PoolName(server.Name), Namespace: ns}, &pdb)).To(Succeed())
		Expect(pdb.Spec.MinAvailable.IntValue()).To(Equal(1))

		reconcileTunnel(ctx, "web")
		Expect(legacyExists(ctx, "web")).To(BeTrue(), "a pool that never served must not replace per-tunnel Deployments")

		By("marking the pool serving once a replica is ready")
		dep.Status.Replicas = 1
		dep.Status.ReadyReplicas = 1
		dep.Status.AvailableReplicas = 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		reconcilePool(ctx)
		dep, err = getPool(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(dep.Annotations).To(HaveKeyWithValue(wefttunnel.PoolServingAnnotation, "true"))

		By("removing per-tunnel Deployments and reporting the tunnel available through the pool")
		reconcileTunnel(ctx, "web")
		Expect(legacyExists(ctx, "web")).To(BeFalse())
		var wt weftv1alpha1.WeftTunnel
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "web", Namespace: ns}, &wt)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(wt.Status.Conditions, "Available")).To(BeTrue(), "conditions: %+v", wt.Status.Conditions)

		By("following tunnel changes in the config, and stamping its hash on running pool pods")
		podTemplate := dep.Spec.Template
		poolPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-pod", Namespace: ns, Labels: podTemplate.Labels},
			Spec:       podTemplate.Spec,
		}
		Expect(k8sClient.Create(ctx, poolPod)).To(Succeed())
		reconcilePool(ctx)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "pool-pod", Namespace: ns}, poolPod)).To(Succeed())
		before := poolPod.Annotations[wefttunnel.PoolConfigHashAnnotation]
		Expect(before).NotTo(BeEmpty())

		Expect(k8sClient.Delete(ctx, &weftv1alpha1.WeftTunnel{ObjectMeta: metav1.ObjectMeta{Name: "ssh", Namespace: ns}})).To(Succeed())
		reconcilePool(ctx)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wefttunnel.PoolName(server.Name), Namespace: ns}, &secret)).To(Succeed())
		Expect(json.Unmarshal(secret.Data["tunnels.json"], &cfg)).To(Succeed())
		Expect(cfg.Tunnels).To(HaveLen(1))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "pool-pod", Namespace: ns}, poolPod)).To(Succeed())
		Expect(poolPod.Annotations[wefttunnel.PoolConfigHashAnnotation]).NotTo(Equal(before))
		dep, err = getPool(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(dep.Spec.Template.Annotations).NotTo(HaveKey(wefttunnel.PoolConfigHashAnnotation), "the template must not change, or the pool would roll")

		By("falling back to per-tunnel Deployments when the server does not support replicas")
		features.set(false, true)
		reconcilePool(ctx)
		_, err = getPool(ctx)
		Expect(errors.IsNotFound(err)).To(BeTrue())
		reconcileTunnel(ctx, "web")
		Expect(legacyExists(ctx, "web")).To(BeTrue())
	})

	It("keeps per-tunnel Deployments for servers without replica support", func(ctx context.Context) {
		features.set(false, true)
		reconcilePool(ctx)
		_, err := getPool(ctx)
		Expect(errors.IsNotFound(err)).To(BeTrue())
		reconcileTunnel(ctx, "web")
		Expect(legacyExists(ctx, "web")).To(BeTrue())
	})

	It("leaves an existing pool alone while the server cannot be asked", func(ctx context.Context) {
		reconcilePool(ctx)
		_, err := getPool(ctx)
		Expect(err).NotTo(HaveOccurred())
		features.set(false, false)
		reconcilePool(ctx)
		_, err = getPool(ctx)
		Expect(err).NotTo(HaveOccurred(), "an unreachable server must not tear its pool down")
	})

	It("makes no pool when pools are off", func(ctx context.Context) {
		pool.Replicas = 0
		reconcilePool(ctx)
		_, err := getPool(ctx)
		Expect(errors.IsNotFound(err)).To(BeTrue())
		reconcileTunnel(ctx, "web")
		Expect(legacyExists(ctx, "web")).To(BeTrue())
	})
})
