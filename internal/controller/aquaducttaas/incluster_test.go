// incluster_test.go — Unit and envtest tests verifying HTTPAPIClient in-cluster
// bastion upsert/delete endpoints and AquaductTaaSReconciler handling of mixed
// hosted + in-cluster bastions (never mirroring or suspending in-cluster ones,
// while publishing them on AquaductTaaS.status.bastions for DNSRecord).
package aquaducttaas_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
	"aquaduct.dev/weft-operator/internal/controller/aquaducttaas"
)

var _ = Describe("HTTPAPIClient InClusterBastion", func() {
	It("upserts, lists mixed hosted+incluster, and deletes (including 404 idempotency)", func() {
		var upsertCalls, deleteCalls atomic.Int32
		var lastReq aquaducttaas.InClusterBastionRequest

		mux := http.NewServeMux()
		mux.HandleFunc("/api/auth/access-token", func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("Authorization")).To(Equal("Bearer tok-ic"))
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "jwt-ic", "expires_in": 3600})
		})
		mux.HandleFunc("/api/bastion/incluster", func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("Authorization")).To(Equal("Bearer jwt-ic"))
			Expect(r.Method).To(Equal(http.MethodPut))
			upsertCalls.Add(1)
			Expect(json.NewDecoder(r.Body).Decode(&lastReq)).To(Succeed())
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(aquaducttaas.InClusterBastionResponse{
				ID:                "ic-uuid-1",
				ClientID:          lastReq.ClientID,
				Name:              lastReq.Name,
				ClusterLabel:      lastReq.ClusterLabel,
				Location:          aquaducttaas.BastionLocationInCluster,
				Status:            "Ready",
				IP:                lastReq.IP,
				IPv6:              lastReq.IPv6,
				IPChanged:         true,
				ReconciledDomains: []string{"home.example.com"},
			})
		})
		mux.HandleFunc("/api/bastion/incluster/ic-uuid-1", func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("Authorization")).To(Equal("Bearer jwt-ic"))
			Expect(r.Method).To(Equal(http.MethodDelete))
			n := deleteCalls.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusNoContent)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		})
		mux.HandleFunc("/api/bastion", func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("Authorization")).To(Equal("Bearer jwt-ic"))
			Expect(r.URL.Query().Get("include_incluster")).To(Equal("true"))
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":                "hosted-1",
					"name":              "eu-bastion",
					"ip":                "5.78.28.244",
					"location":          "hosted",
					"connection_secret": "sec123",
					"suspended":         false,
				},
				{
					"id":            "ic-uuid-1",
					"name":          "lab0-edge",
					"ip":            "203.0.113.42",
					"ipv6":          "2001:db8::42",
					"location":      "incluster",
					"cluster_label": "lab0",
					"suspended":     false,
				},
			})
		})

		srv := httptest.NewServer(mux)
		defer srv.Close()

		cl := aquaducttaas.NewHTTPAPIClient(srv.URL, srv.URL)
		ctx := context.Background()

		resp, err := cl.UpsertInClusterBastion(ctx, "tok-ic", aquaducttaas.InClusterBastionRequest{
			ClientID:     "lab0/weft-system/lab0-edge",
			Name:         "lab0-edge",
			ClusterLabel: "lab0",
			IP:           "203.0.113.42",
			IPv6:         "2001:db8::42",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.ID).To(Equal("ic-uuid-1"))
		Expect(resp.IPChanged).To(BeTrue())
		Expect(resp.ReconciledDomains).To(Equal([]string{"home.example.com"}))
		Expect(upsertCalls.Load()).To(Equal(int32(1)))

		servers, err := cl.ListExternalServers(ctx, "tok-ic")
		Expect(err).NotTo(HaveOccurred())
		Expect(servers).To(HaveLen(2))
		Expect(servers[0].Location).To(Equal("hosted"))
		Expect(servers[0].ConnectionString).To(Equal("weft://sec123@5.78.28.244:9092"))
		Expect(servers[1].Location).To(Equal("incluster"))
		Expect(servers[1].ClusterLabel).To(Equal("lab0"))
		Expect(servers[1].IPv6).To(Equal("2001:db8::42"))
		Expect(servers[1].ConnectionString).To(BeEmpty())

		Expect(cl.DeleteInClusterBastion(ctx, "tok-ic", "ic-uuid-1")).To(Succeed())
		// Second delete returning 404 is also idempotent success.
		Expect(cl.DeleteInClusterBastion(ctx, "tok-ic", "ic-uuid-1")).To(Succeed())
		Expect(deleteCalls.Load()).To(Equal(int32(2)))
	})
})

type mixedFakeClient struct {
	servers   []aquaducttaas.ExternalServer
	suspended []string
}

func (f *mixedFakeClient) ListExternalServers(_ context.Context, _ string) ([]aquaducttaas.ExternalServer, error) {
	return f.servers, nil
}

func (f *mixedFakeClient) SuspendServer(_ context.Context, _, id string) error {
	f.suspended = append(f.suspended, id)
	return nil
}

var _ = Describe("AquaductTaaSReconciler mixed hosted and in-cluster bastions", func() {
	It("publishes in-cluster bastions on status without mirroring or suspending them", func() {
		ctx := context.Background()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "taas-ic-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "taas-tok", Namespace: ns.Name},
			Data:       map[string][]byte{"token": []byte("tok-secret")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())

		taas := &weftv1alpha1.AquaductTaaS{
			ObjectMeta: metav1.ObjectMeta{Name: "my-taas", Namespace: ns.Name},
			Spec: weftv1alpha1.AquaductTaaSSpec{
				AccessTokenSecretRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secret.Name},
					Key:                  "token",
				},
			},
		}
		Expect(k8sClient.Create(ctx, taas)).To(Succeed())

		fake := &mixedFakeClient{
			servers: []aquaducttaas.ExternalServer{
				{
					ID:               "hosted-1",
					Name:             "hosted-eu",
					IP:               "5.78.28.244",
					Location:         aquaducttaas.BastionLocationHosted,
					ConnectionString: "weft://sec@5.78.28.244:9092",
				},
				{
					ID:           "ic-1",
					Name:         "lab0-internal",
					IP:           "203.0.113.77",
					IPv6:         "2001:db8::77",
					Location:     aquaducttaas.BastionLocationInCluster,
					ClusterLabel: "lab0",
				},
			},
		}
		r := &aquaducttaas.AquaductTaaSReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			APIClient: fake,
		}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: taas.Name, Namespace: ns.Name}}

		// Pass 1 adds finalizer, pass 2 syncs.
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		var got weftv1alpha1.AquaductTaaS
		Expect(k8sClient.Get(ctx, req.NamespacedName, &got)).To(Succeed())
		// Only the hosted server is mirrored as an External WeftServer.
		Expect(got.Status.SyncedServers).To(Equal([]string{"hosted-eu"}))
		// Both hosted and in-cluster bastions are published on Status.Bastions.
		Expect(got.Status.Bastions).To(HaveLen(2))
		Expect(got.Status.Bastions[0].ID).To(Equal("hosted-1"))
		Expect(got.Status.Bastions[0].Location).To(Equal("hosted"))
		Expect(got.Status.Bastions[1].ID).To(Equal("ic-1"))
		Expect(got.Status.Bastions[1].Location).To(Equal("incluster"))
		Expect(got.Status.Bastions[1].IP).To(Equal("203.0.113.77"))
		Expect(got.Status.Bastions[1].IPv6).To(Equal("2001:db8::77"))
		Expect(got.Status.Bastions[1].ClusterLabel).To(Equal("lab0"))

		// Verify only hosted-eu WeftServer was created, never lab0-internal.
		var wsList weftv1alpha1.WeftServerList
		Expect(k8sClient.List(ctx, &wsList)).To(Succeed())
		for _, ws := range wsList.Items {
			if ws.Namespace == ns.Name {
				Expect(ws.Name).To(Equal("hosted-eu"))
			}
		}

		// Delete AquaductTaaS -> only hosted-1 is suspended, NEVER ic-1!
		Expect(k8sClient.Delete(ctx, &got)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.suspended).To(Equal([]string{"hosted-1"}))
	})

	It("skips mirroring, prunes stale hosted WeftServers, and does not suspend hosted bastions when syncHostedServers is false", func() {
		ctx := context.Background()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "taas-nohost-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "taas-tok", Namespace: ns.Name},
			Data:       map[string][]byte{"token": []byte("tok-secret")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())

		taas := &weftv1alpha1.AquaductTaaS{
			ObjectMeta: metav1.ObjectMeta{Name: "my-taas", Namespace: ns.Name},
			Spec: weftv1alpha1.AquaductTaaSSpec{
				AccessTokenSecretRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secret.Name},
					Key:                  "token",
				},
			},
		}
		Expect(k8sClient.Create(ctx, taas)).To(Succeed())

		fake := &mixedFakeClient{
			servers: []aquaducttaas.ExternalServer{
				{
					ID:               "hosted-1",
					Name:             "hosted-eu",
					IP:               "5.78.28.244",
					Location:         aquaducttaas.BastionLocationHosted,
					ConnectionString: "weft://sec@5.78.28.244:9092",
				},
				{
					ID:           "ic-1",
					Name:         "brahma-atlas",
					IP:           "64.98.1.168",
					Location:     aquaducttaas.BastionLocationInCluster,
					ClusterLabel: "brahma-s",
				},
			},
		}
		r := &aquaducttaas.AquaductTaaSReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			APIClient: fake,
		}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: taas.Name, Namespace: ns.Name}}

		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		var ws weftv1alpha1.WeftServer
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "hosted-eu", Namespace: ns.Name}, &ws)).To(Succeed())

		var got weftv1alpha1.AquaductTaaS
		Expect(k8sClient.Get(ctx, req.NamespacedName, &got)).To(Succeed())
		disabled := false
		got.Spec.SyncHostedServers = &disabled
		Expect(k8sClient.Update(ctx, &got)).To(Succeed())

		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, req.NamespacedName, &got)).To(Succeed())
		Expect(got.Status.SyncedServers).To(BeEmpty())
		Expect(got.Status.Bastions).To(HaveLen(2))

		err = k8sClient.Get(ctx, types.NamespacedName{Name: "hosted-eu", Namespace: ns.Name}, &ws)
		Expect(err).To(HaveOccurred(), "stale hosted WeftServer should be pruned when syncHostedServers=false")

		Expect(k8sClient.Delete(ctx, &got)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.suspended).To(BeEmpty())
	})
})
