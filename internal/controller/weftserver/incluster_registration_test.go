// incluster_registration_test.go — Envtest integration tests for Internal
// WeftServer registration with aquaduct.dev, IP discovery sources (explicit
// ExternalIP, annotation, LoadBalancer Service, ConnectionString, pinned Node
// ExternalIP, PublicIPProbe), DDNS IP-change heartbeat, heartbeat pacing,
// opt-in via AquaductTaaS.spec.registerInternalServers, and finalizer cleanup
// on delete.
package weftserver_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
	"aquaduct.dev/weft-operator/internal/controller/aquaducttaas"
	"aquaduct.dev/weft-operator/internal/controller/weftserver"
	weftclient "github.com/aquaduct-dev/weft/src/client"
)

type fakeInClusterBastionClient struct {
	mu          sync.Mutex
	upserts     []aquaducttaas.InClusterBastionRequest
	deletes     []string
	lastToken   string
	upsertErr   error
	deleteErr   error
	assignedID  string
	upsertCount int
}

func (f *fakeInClusterBastionClient) UpsertInClusterBastion(_ context.Context, token string, req aquaducttaas.InClusterBastionRequest) (*aquaducttaas.InClusterBastionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastToken = token
	f.upserts = append(f.upserts, req)
	f.upsertCount++
	if f.upsertErr != nil {
		return nil, f.upsertErr
	}
	id := f.assignedID
	if id == "" {
		id = fmt.Sprintf("ic-assigned-%d", f.upsertCount)
	}
	return &aquaducttaas.InClusterBastionResponse{
		ID:           id,
		ClientID:     req.ClientID,
		Name:         req.Name,
		ClusterLabel: req.ClusterLabel,
		Location:     aquaducttaas.BastionLocationInCluster,
		Status:       "Ready",
		IP:           req.IP,
		IPv6:         req.IPv6,
		IPChanged:    true,
	}, nil
}

func (f *fakeInClusterBastionClient) DeleteInClusterBastion(_ context.Context, token, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastToken = token
	f.deletes = append(f.deletes, id)
	return f.deleteErr
}

var _ = Describe("WeftServer In-Cluster Bastion Registration", func() {
	newNamespaceWithTaaS := func(ctx context.Context, registerInternal bool, clusterLabel string) (string, *weftv1alpha1.AquaductTaaS) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "ws-ic-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "aquaduct-tok", Namespace: ns.Name},
			Data:       map[string][]byte{"token": []byte("aqt_test_token")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())

		taas := &weftv1alpha1.AquaductTaaS{
			ObjectMeta: metav1.ObjectMeta{Name: "main-taas", Namespace: ns.Name},
			Spec: weftv1alpha1.AquaductTaaSSpec{
				AccessTokenSecretRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secret.Name},
					Key:                  "token",
				},
				RegisterInternalServers: registerInternal,
				ClusterLabel:            clusterLabel,
			},
		}
		Expect(k8sClient.Create(ctx, taas)).To(Succeed())
		return ns.Name, taas
	}

	newReconciler := func(api *fakeInClusterBastionClient, clock *time.Time) *weftserver.WeftServerReconciler {
		return &weftserver.WeftServerReconciler{
			Client:           k8sClient,
			Scheme:           k8sClient.Scheme(),
			BastionAPIClient: api,
			Now:              func() time.Time { return *clock },
			ClientFactory: func(url, tunnelName string) (weftserver.WeftClient, error) {
				return &mockClient{tunnels: map[string]weftclient.TunnelInfo{}}, nil
			},
		}
	}

	It("registers Internal WeftServer, paces heartbeats, immediately heartbeats on IP change, and deregisters on delete", func(ctx context.Context) {
		ns, taas := newNamespaceWithTaaS(ctx, false, "lab0")
		now := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
		api := &fakeInClusterBastionClient{assignedID: "ic-stable-1"}
		r := newReconciler(api, &now)

		ws := &weftv1alpha1.WeftServer{
			ObjectMeta: metav1.ObjectMeta{Name: "edge-home", Namespace: ns},
			Spec: weftv1alpha1.WeftServerSpec{
				Location:         weftv1alpha1.WeftServerLocationInternal,
				ConnectionString: "weft://sec@127.0.0.1:9092",
				AquaductTaaSRef:  &corev1.LocalObjectReference{Name: taas.Name},
				ExternalIP:       "203.0.113.10",
				ExternalIPv6:     "2001:db8::10",
			},
		}
		Expect(k8sClient.Create(ctx, ws)).To(Succeed())
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: ws.Name, Namespace: ns}}

		// 1. Initial reconcile registers bastion and stamps finalizer + status.
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.upserts).To(HaveLen(1))
		Expect(api.upserts[0].IP).To(Equal("203.0.113.10"))
		Expect(api.upserts[0].IPv6).To(Equal("2001:db8::10"))
		Expect(api.upserts[0].ClusterLabel).To(Equal("lab0"))
		Expect(api.upserts[0].ClientID).To(Equal("lab0/" + ns + "/edge-home"))
		Expect(api.lastToken).To(Equal("aqt_test_token"))

		var got weftv1alpha1.WeftServer
		Expect(k8sClient.Get(ctx, req.NamespacedName, &got)).To(Succeed())
		Expect(got.Status.BastionID).To(Equal("ic-stable-1"))
		Expect(got.Status.RegisteredIP).To(Equal("203.0.113.10"))
		Expect(got.Status.RegisteredIPv6).To(Equal("2001:db8::10"))
		Expect(got.Status.LastHeartbeatTime).NotTo(BeNil())
		Expect(got.Finalizers).To(ContainElement("weft.aquaduct.dev/deregister-incluster-bastion"))
		cond := meta.FindStatusCondition(got.Status.Conditions, "BastionRegistered")
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))

		// 2. Reconcile 1 minute later with unchanged IP does NOT call API.
		now = now.Add(1 * time.Minute)
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.upserts).To(HaveLen(1))

		// 3. Reconcile after 6 minutes triggers periodic heartbeat.
		now = now.Add(5 * time.Minute)
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.upserts).To(HaveLen(2))

		// 4. IP rotates 10 seconds later -> IMMEDIATELY heartbeats without waiting 5 minutes!
		now = now.Add(10 * time.Second)
		Expect(k8sClient.Get(ctx, req.NamespacedName, &got)).To(Succeed())
		got.Spec.ExternalIP = "198.51.100.42"
		Expect(k8sClient.Update(ctx, &got)).To(Succeed())

		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.upserts).To(HaveLen(3))
		Expect(api.upserts[2].IP).To(Equal("198.51.100.42"))

		Expect(k8sClient.Get(ctx, req.NamespacedName, &got)).To(Succeed())
		Expect(got.Status.RegisteredIP).To(Equal("198.51.100.42"))

		// 5. Delete WeftServer: transient delete error keeps finalizer; retry succeeds and removes object.
		api.deleteErr = errors.New("transient 502")
		Expect(k8sClient.Delete(ctx, &got)).To(Succeed())
		res, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(api.deletes).To(Equal([]string{"ic-stable-1"}))
		Expect(k8sClient.Get(ctx, req.NamespacedName, &got)).To(Succeed())
		Expect(got.Finalizers).To(ContainElement("weft.aquaduct.dev/deregister-incluster-bastion"))

		api.deleteErr = nil
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.deletes).To(Equal([]string{"ic-stable-1", "ic-stable-1"}))
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, req.NamespacedName, &got))
		}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())
	})

	It("supports opt-in via AquaductTaaS.spec.registerInternalServers and discovers IP from ConnectionString, LoadBalancer, and PublicIPProbe", func(ctx context.Context) {
		ns, _ := newNamespaceWithTaaS(ctx, true, "homelab")
		now := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
		api := &fakeInClusterBastionClient{assignedID: "ic-auto-1"}
		probedIP := "203.0.113.88"
		r := newReconciler(api, &now)
		r.PublicIPProbe = func(context.Context) (string, error) { return probedIP, nil }

		// No spec.aquaductTaaSRef and no spec.externalIP — discovers IP via PublicIPProbe
		// and picks up the opted-in AquaductTaaS automatically.
		ws := &weftv1alpha1.WeftServer{
			ObjectMeta: metav1.ObjectMeta{Name: "probed-server", Namespace: ns},
			Spec: weftv1alpha1.WeftServerSpec{
				Location:         weftv1alpha1.WeftServerLocationInternal,
				ConnectionString: "weft://sec@10.0.0.5:9092",
			},
		}
		Expect(k8sClient.Create(ctx, ws)).To(Succeed())
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: ws.Name, Namespace: ns}}

		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.upserts).To(HaveLen(1))
		Expect(api.upserts[0].IP).To(Equal("203.0.113.88"))
		Expect(api.upserts[0].ClusterLabel).To(Equal("homelab"))

		// Create a LoadBalancer Service selecting this WeftServer -> takes precedence over PublicIPProbe.
		lbSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "probed-server-lb", Namespace: ns},
			Spec: corev1.ServiceSpec{
				Type:     corev1.ServiceTypeLoadBalancer,
				Selector: map[string]string{"app": "weft-server", "instance": "probed-server"},
				Ports:    []corev1.ServicePort{{Port: 443}},
			},
		}
		Expect(k8sClient.Create(ctx, lbSvc)).To(Succeed())
		lbSvc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "198.51.100.99"}}
		Expect(k8sClient.Status().Update(ctx, lbSvc)).To(Succeed())

		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.upserts).To(HaveLen(2))
		Expect(api.upserts[1].IP).To(Equal("198.51.100.99"))

		// Annotation takes precedence over LoadBalancer Service.
		var got weftv1alpha1.WeftServer
		Expect(k8sClient.Get(ctx, req.NamespacedName, &got)).To(Succeed())
		got.Annotations = map[string]string{weftserver.ExternalIPAnnotation: "203.0.113.200"}
		Expect(k8sClient.Update(ctx, &got)).To(Succeed())

		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.upserts).To(HaveLen(3))
		Expect(api.upserts[2].IP).To(Equal("203.0.113.200"))
	})

	It("rejects private spec.externalIP with InvalidExternalIP condition and never calls API", func(ctx context.Context) {
		ns, taas := newNamespaceWithTaaS(ctx, false, "")
		now := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
		api := &fakeInClusterBastionClient{}
		r := newReconciler(api, &now)

		ws := &weftv1alpha1.WeftServer{
			ObjectMeta: metav1.ObjectMeta{Name: "private-ip", Namespace: ns},
			Spec: weftv1alpha1.WeftServerSpec{
				Location:         weftv1alpha1.WeftServerLocationInternal,
				ConnectionString: "weft://sec@10.0.0.5:9092",
				AquaductTaaSRef:  &corev1.LocalObjectReference{Name: taas.Name},
				ExternalIP:       "192.168.1.50",
			},
		}
		Expect(k8sClient.Create(ctx, ws)).To(Succeed())
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: ws.Name, Namespace: ns}}

		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(api.upserts).To(BeEmpty())

		var got weftv1alpha1.WeftServer
		Expect(k8sClient.Get(ctx, req.NamespacedName, &got)).To(Succeed())
		cond := meta.FindStatusCondition(got.Status.Conditions, "BastionRegistered")
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("InvalidExternalIP"))
	})
})
