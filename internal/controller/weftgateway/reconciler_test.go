package weftgateway_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
	"aquaduct.dev/weft-operator/internal/controller/aquaducttaas"
	weftgateway "aquaduct.dev/weft-operator/internal/controller/weftgateway"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
)

// ptrTo returns a pointer to the given value.
func ptrTo[T any](v T) *T {
	return &v
}

var _ = Describe("WeftGateway Controller", func() {
	const (
		timeout  = time.Second * 10
		interval = time.Millisecond * 250
	)

	Context("When reconciling a Gateway", func() {
		It("Should create WeftTunnels with correct URL semantics for HTTP", func(ctx context.Context) {
			By("Creating GatewayClass")
			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "weft-gateway-class-http",
				},
				Spec: gatewayv1.GatewayClassSpec{
					ControllerName: weftgateway.ControllerName,
				},
			}
			Expect(k8sClient.Create(ctx, gwClass)).To(Succeed())

			By("Creating Gateway with HTTP listener")
			gwName := "my-gateway-http"
			hostname := gatewayv1.Hostname("test.example.com")
			gateway := &gatewayv1.Gateway{
				TypeMeta: metav1.TypeMeta{
					APIVersion: gatewayv1.GroupVersion.String(),
					Kind:       "Gateway",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      gwName,
					Namespace: "default",
				},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{
							Name:     "http",
							Port:     80,
							Protocol: gatewayv1.HTTPProtocolType,
							Hostname: &hostname,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, gateway)).To(Succeed())

			By("Creating HTTPRoute")
			pathMatch := gatewayv1.PathMatchPathPrefix
			pathValue := "/api"
			backendPort := gatewayv1.PortNumber(8080)
			backendKind := gatewayv1.Kind("Service")
			route := &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "api-route-http",
					Namespace: "default",
				},
				Spec: gatewayv1.HTTPRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{
							{
								Name: gatewayv1.ObjectName(gwName),
							},
						},
					},
					Rules: []gatewayv1.HTTPRouteRule{
						{
							Matches: []gatewayv1.HTTPRouteMatch{
								{
									Path: &gatewayv1.HTTPPathMatch{
										Type:  &pathMatch,
										Value: &pathValue,
									},
								},
							},
							BackendRefs: []gatewayv1.HTTPBackendRef{
								{
									BackendRef: gatewayv1.BackendRef{
										BackendObjectReference: gatewayv1.BackendObjectReference{
											Name: gatewayv1.ObjectName("my-service"),
											Port: &backendPort,
											Kind: &backendKind,
										},
									},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, route)).To(Succeed())

			r := &weftgateway.WeftGatewayReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			By("Reconciling")
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying WeftTunnel has correct URL semantics")
			var tunnelList weftv1alpha1.WeftTunnelList
			Eventually(func() int {
				k8sClient.List(ctx, &tunnelList, client.MatchingLabels{"gateway": gwName})
				return len(tunnelList.Items)
			}, timeout, interval).Should(Equal(1))

			tunnel := tunnelList.Items[0]
			// SrcURL should be the internal cluster service (always http)
			Expect(tunnel.Spec.SrcURL).To(Equal("http://my-service.default.svc:8080"))
			// DstURL should be the external hostname with http for HTTP listener
			Expect(tunnel.Spec.DstURL).To(Equal("http://test.example.com/api"))
		})

		It("Should attach each route only to its own listener, not every listener", func(ctx context.Context) {
			// Regression: the listener loop used to pair every attached route
			// with every listener on the Gateway. On a two-listener Gateway
			// that minted 4 tunnels for 2 routes, and the 2 bogus ones raced
			// the real ones for the same proxy on the weft server — the loser
			// crashlooping forever on "409 proxy conflicts with existing proxy".
			By("Creating GatewayClass")
			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "weft-gateway-class-sections",
				},
				Spec: gatewayv1.GatewayClassSpec{
					ControllerName: weftgateway.ControllerName,
				},
			}
			Expect(k8sClient.Create(ctx, gwClass)).To(Succeed())

			By("Creating a Gateway with two listeners on different hostnames")
			gwName := "multi-listener-gateway"
			primaryHost := gatewayv1.Hostname("primary.example.com")
			secondaryHost := gatewayv1.Hostname("secondary.example.com")
			gateway := &gatewayv1.Gateway{
				TypeMeta: metav1.TypeMeta{
					APIVersion: gatewayv1.GroupVersion.String(),
					Kind:       "Gateway",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      gwName,
					Namespace: "default",
				},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{
							Name:     "primary",
							Port:     80,
							Protocol: gatewayv1.HTTPProtocolType,
							Hostname: &primaryHost,
						},
						{
							Name:     "secondary",
							Port:     80,
							Protocol: gatewayv1.HTTPProtocolType,
							Hostname: &secondaryHost,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, gateway)).To(Succeed())

			By("Creating one HTTPRoute per listener, each pinned via sectionName")
			pathMatch := gatewayv1.PathMatchPathPrefix
			backendKind := gatewayv1.Kind("Service")
			backendPort := gatewayv1.PortNumber(8080)
			for _, tc := range []struct {
				name        string
				sectionName string
				hostname    string
				service     string
			}{
				{"primary-route", "primary", "primary.example.com", "primary-svc"},
				{"secondary-route", "secondary", "secondary.example.com", "secondary-svc"},
			} {
				route := &gatewayv1.HTTPRoute{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tc.name,
						Namespace: "default",
					},
					Spec: gatewayv1.HTTPRouteSpec{
						CommonRouteSpec: gatewayv1.CommonRouteSpec{
							ParentRefs: []gatewayv1.ParentReference{
								{
									Name:        gatewayv1.ObjectName(gwName),
									SectionName: ptrTo(gatewayv1.SectionName(tc.sectionName)),
								},
							},
						},
						Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(tc.hostname)},
						Rules: []gatewayv1.HTTPRouteRule{
							{
								Matches: []gatewayv1.HTTPRouteMatch{
									{
										Path: &gatewayv1.HTTPPathMatch{
											Type:  &pathMatch,
											Value: ptrTo("/"),
										},
									},
								},
								BackendRefs: []gatewayv1.HTTPBackendRef{
									{
										BackendRef: gatewayv1.BackendRef{
											BackendObjectReference: gatewayv1.BackendObjectReference{
												Name: gatewayv1.ObjectName(tc.service),
												Port: &backendPort,
												Kind: &backendKind,
											},
										},
									},
								},
							},
						},
					},
				}
				Expect(k8sClient.Create(ctx, route)).To(Succeed())
			}

			r := &weftgateway.WeftGatewayReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			By("Reconciling")
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying exactly one tunnel per route, not the 2x2 cross-product")
			var tunnelList weftv1alpha1.WeftTunnelList
			Eventually(func() int {
				k8sClient.List(ctx, &tunnelList, client.MatchingLabels{"gateway": gwName})
				return len(tunnelList.Items)
			}, timeout, interval).Should(Equal(2))

			By("Verifying each tunnel pairs its own route's backend with its own listener's hostname")
			pairs := map[string]string{}
			for _, t := range tunnelList.Items {
				pairs[t.Spec.DstURL] = t.Spec.SrcURL
			}
			Expect(pairs).To(Equal(map[string]string{
				"http://primary.example.com/":   "http://primary-svc.default.svc:8080",
				"http://secondary.example.com/": "http://secondary-svc.default.svc:8080",
			}))
		})

		It("Should use https in DstURL for HTTPS listeners", func(ctx context.Context) {
			// Use a fake client to bypass CRD validation for HTTPS listener TLS requirements
			fakeScheme := k8sClient.Scheme()

			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "weft-gateway-class-https-fake",
				},
				Spec: gatewayv1.GatewayClassSpec{
					ControllerName: weftgateway.ControllerName,
				},
			}

			gwName := "my-gateway-https-fake"
			hostname := gatewayv1.Hostname("secure.example.com")
			gateway := &gatewayv1.Gateway{
				TypeMeta: metav1.TypeMeta{
					APIVersion: gatewayv1.GroupVersion.String(),
					Kind:       "Gateway",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      gwName,
					Namespace: "default",
				},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{
							Name:     "https",
							Port:     443,
							Protocol: gatewayv1.HTTPSProtocolType,
							Hostname: &hostname,
						},
					},
				},
			}

			pathMatch := gatewayv1.PathMatchPathPrefix
			pathValue := "/secure"
			backendPort := gatewayv1.PortNumber(8443)
			backendKind := gatewayv1.Kind("Service")
			route := &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secure-route-fake",
					Namespace: "default",
				},
				Spec: gatewayv1.HTTPRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{
							{
								Name: gatewayv1.ObjectName(gwName),
							},
						},
					},
					Rules: []gatewayv1.HTTPRouteRule{
						{
							Matches: []gatewayv1.HTTPRouteMatch{
								{
									Path: &gatewayv1.HTTPPathMatch{
										Type:  &pathMatch,
										Value: &pathValue,
									},
								},
							},
							BackendRefs: []gatewayv1.HTTPBackendRef{
								{
									BackendRef: gatewayv1.BackendRef{
										BackendObjectReference: gatewayv1.BackendObjectReference{
											Name: gatewayv1.ObjectName("secure-service"),
											Port: &backendPort,
											Kind: &backendKind,
										},
									},
								},
							},
						},
					},
				},
			}

			// Use fakeclient which doesn't validate CRD schemas
			fakeClient := fakeclient.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(gwClass, gateway, route).
				WithStatusSubresource(gwClass, gateway).
				Build()

			r := &weftgateway.WeftGatewayReconciler{
				Client: fakeClient,
				Scheme: fakeScheme,
			}

			By("Reconciling")
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying WeftTunnel uses https in DstURL")
			var tunnelList weftv1alpha1.WeftTunnelList
			Eventually(func() int {
				fakeClient.List(ctx, &tunnelList, client.MatchingLabels{"gateway": gwName})
				return len(tunnelList.Items)
			}, timeout, interval).Should(Equal(1))

			tunnel := tunnelList.Items[0]
			// SrcURL should still be http (internal cluster service)
			Expect(tunnel.Spec.SrcURL).To(Equal("http://secure-service.default.svc:8443"))
			// DstURL should be https for HTTPS listener
			Expect(tunnel.Spec.DstURL).To(Equal("https://secure.example.com/secure"))
		})

		It("Should create WeftTunnels with tcp:// scheme for TCPRoute", func(ctx context.Context) {
			fakeScheme := k8sClient.Scheme()

			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "weft-gateway-class-tcp",
				},
				Spec: gatewayv1.GatewayClassSpec{
					ControllerName: weftgateway.ControllerName,
				},
			}

			gwName := "my-gateway-tcp"
			hostname := gatewayv1.Hostname("tcp.example.com")
			gateway := &gatewayv1.Gateway{
				TypeMeta: metav1.TypeMeta{
					APIVersion: gatewayv1.GroupVersion.String(),
					Kind:       "Gateway",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      gwName,
					Namespace: "default",
				},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{
							Name:     "tcp",
							Port:     5432,
							Protocol: gatewayv1.TCPProtocolType,
							Hostname: &hostname,
						},
					},
				},
			}

			backendPort := gatewayv1.PortNumber(5432)
			backendKind := gatewayv1.Kind("Service")
			tcpRoute := &gatewayv1alpha2.TCPRoute{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "postgres-route",
					Namespace: "default",
				},
				Spec: gatewayv1alpha2.TCPRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{
							{
								Name: gatewayv1.ObjectName(gwName),
							},
						},
					},
					Rules: []gatewayv1alpha2.TCPRouteRule{
						{
							BackendRefs: []gatewayv1.BackendRef{
								{
									BackendObjectReference: gatewayv1.BackendObjectReference{
										Name: gatewayv1.ObjectName("postgres-service"),
										Port: &backendPort,
										Kind: &backendKind,
									},
								},
							},
						},
					},
				},
			}

			fakeClient := fakeclient.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(gwClass, gateway, tcpRoute).
				WithStatusSubresource(gwClass, gateway).
				Build()

			r := &weftgateway.WeftGatewayReconciler{
				Client: fakeClient,
				Scheme: fakeScheme,
			}

			By("Reconciling")
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying WeftTunnel uses tcp:// scheme")
			var tunnelList weftv1alpha1.WeftTunnelList
			Eventually(func() int {
				fakeClient.List(ctx, &tunnelList, client.MatchingLabels{"gateway": gwName})
				return len(tunnelList.Items)
			}, timeout, interval).Should(Equal(1))

			tunnel := tunnelList.Items[0]
			Expect(tunnel.Spec.SrcURL).To(Equal("tcp://postgres-service.default.svc:5432"))
			Expect(tunnel.Spec.DstURL).To(Equal("tcp://tcp.example.com:5432"))
		})

		It("Should publish TCP and UDP routes only on the listener their sectionName names", func(ctx context.Context) {
			fakeScheme := k8sClient.Scheme()
			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{Name: "weft-gateway-class-l4-section"},
				Spec:       gatewayv1.GatewayClassSpec{ControllerName: weftgateway.ControllerName},
			}
			gwName := "my-gateway-l4-section"
			gateway := &gatewayv1.Gateway{
				TypeMeta:   metav1.TypeMeta{APIVersion: gatewayv1.GroupVersion.String(), Kind: "Gateway"},
				ObjectMeta: metav1.ObjectMeta{Name: gwName, Namespace: "default"},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{Name: "tcp-a", Port: 7000, Protocol: gatewayv1.TCPProtocolType},
						{Name: "tcp-b", Port: 7001, Protocol: gatewayv1.TCPProtocolType},
						{Name: "udp-a", Port: 7100, Protocol: gatewayv1.UDPProtocolType},
						{Name: "udp-b", Port: 7101, Protocol: gatewayv1.UDPProtocolType},
					},
				},
			}
			port := gatewayv1.PortNumber(9000)
			pinned := func(section string) gatewayv1.CommonRouteSpec {
				s := gatewayv1.SectionName(section)
				return gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: gatewayv1.ObjectName(gwName), SectionName: &s}}}
			}
			backend := []gatewayv1.BackendRef{{BackendObjectReference: gatewayv1.BackendObjectReference{Name: "echo", Port: &port}}}
			tcpRoute := &gatewayv1alpha2.TCPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "tcp-pinned", Namespace: "default"},
				Spec:       gatewayv1alpha2.TCPRouteSpec{CommonRouteSpec: pinned("tcp-b"), Rules: []gatewayv1alpha2.TCPRouteRule{{BackendRefs: backend}}},
			}
			udpRoute := &gatewayv1alpha2.UDPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "udp-pinned", Namespace: "default"},
				Spec:       gatewayv1alpha2.UDPRouteSpec{CommonRouteSpec: pinned("udp-a"), Rules: []gatewayv1alpha2.UDPRouteRule{{BackendRefs: backend}}},
			}
			fakeClient := fakeclient.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(gwClass, gateway, tcpRoute, udpRoute).
				WithStatusSubresource(gwClass, gateway).
				Build()
			r := &weftgateway.WeftGatewayReconciler{Client: fakeClient, Scheme: fakeScheme}

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			var tunnelList weftv1alpha1.WeftTunnelList
			Expect(fakeClient.List(ctx, &tunnelList, client.MatchingLabels{"gateway": gwName})).To(Succeed())
			var dsts []string
			for _, t := range tunnelList.Items {
				dsts = append(dsts, t.Spec.DstURL)
			}
			Expect(dsts).To(ConsistOf("tcp://:7001", "udp://:7100"))
		})

		It("Should create WeftTunnels with https:// scheme for TLSRoute (passthrough)", func(ctx context.Context) {
			fakeScheme := k8sClient.Scheme()

			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "weft-gateway-class-tls",
				},
				Spec: gatewayv1.GatewayClassSpec{
					ControllerName: weftgateway.ControllerName,
				},
			}

			gwName := "my-gateway-tls"
			hostname := gatewayv1.Hostname("passthrough.example.com")
			gateway := &gatewayv1.Gateway{
				TypeMeta: metav1.TypeMeta{
					APIVersion: gatewayv1.GroupVersion.String(),
					Kind:       "Gateway",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      gwName,
					Namespace: "default",
				},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{
							Name:     "tls",
							Port:     443,
							Protocol: gatewayv1.TLSProtocolType,
							Hostname: &hostname,
						},
					},
				},
			}

			backendPort := gatewayv1.PortNumber(8443)
			backendKind := gatewayv1.Kind("Service")
			tlsRoute := &gatewayv1alpha2.TLSRoute{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "tls-passthrough-route",
					Namespace: "default",
				},
				Spec: gatewayv1alpha2.TLSRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{
							{
								Name: gatewayv1.ObjectName(gwName),
							},
						},
					},
					Rules: []gatewayv1alpha2.TLSRouteRule{
						{
							BackendRefs: []gatewayv1.BackendRef{
								{
									BackendObjectReference: gatewayv1.BackendObjectReference{
										Name: gatewayv1.ObjectName("backend-tls-service"),
										Port: &backendPort,
										Kind: &backendKind,
									},
								},
							},
						},
					},
				},
			}

			fakeClient := fakeclient.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(gwClass, gateway, tlsRoute).
				WithStatusSubresource(gwClass, gateway).
				Build()

			r := &weftgateway.WeftGatewayReconciler{
				Client: fakeClient,
				Scheme: fakeScheme,
			}

			By("Reconciling")
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying WeftTunnel uses https:// for TLS passthrough")
			var tunnelList weftv1alpha1.WeftTunnelList
			Eventually(func() int {
				fakeClient.List(ctx, &tunnelList, client.MatchingLabels{"gateway": gwName})
				return len(tunnelList.Items)
			}, timeout, interval).Should(Equal(1))

			tunnel := tunnelList.Items[0]
			// TLS passthrough uses https:// for both src and dst
			Expect(tunnel.Spec.SrcURL).To(Equal("https://backend-tls-service.default.svc:8443"))
			Expect(tunnel.Spec.DstURL).To(Equal("https://passthrough.example.com"))
		})

		It("Should create WeftTunnels with udp:// scheme for UDPRoute", func(ctx context.Context) {
			fakeScheme := k8sClient.Scheme()

			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "weft-gateway-class-udp",
				},
				Spec: gatewayv1.GatewayClassSpec{
					ControllerName: weftgateway.ControllerName,
				},
			}

			gwName := "my-gateway-udp"
			gateway := &gatewayv1.Gateway{
				TypeMeta: metav1.TypeMeta{
					APIVersion: gatewayv1.GroupVersion.String(),
					Kind:       "Gateway",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      gwName,
					Namespace: "default",
				},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{
							Name:     "udp",
							Port:     53,
							Protocol: gatewayv1.UDPProtocolType,
						},
					},
				},
			}

			backendPort := gatewayv1.PortNumber(53)
			backendKind := gatewayv1.Kind("Service")
			udpRoute := &gatewayv1alpha2.UDPRoute{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dns-route",
					Namespace: "default",
				},
				Spec: gatewayv1alpha2.UDPRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{
							{
								Name: gatewayv1.ObjectName(gwName),
							},
						},
					},
					Rules: []gatewayv1alpha2.UDPRouteRule{
						{
							BackendRefs: []gatewayv1.BackendRef{
								{
									BackendObjectReference: gatewayv1.BackendObjectReference{
										Name: gatewayv1.ObjectName("dns-service"),
										Port: &backendPort,
										Kind: &backendKind,
									},
								},
							},
						},
					},
				},
			}

			fakeClient := fakeclient.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(gwClass, gateway, udpRoute).
				WithStatusSubresource(gwClass, gateway).
				Build()

			r := &weftgateway.WeftGatewayReconciler{
				Client: fakeClient,
				Scheme: fakeScheme,
			}

			By("Reconciling")
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying WeftTunnel uses udp:// scheme")
			var tunnelList weftv1alpha1.WeftTunnelList
			Eventually(func() int {
				fakeClient.List(ctx, &tunnelList, client.MatchingLabels{"gateway": gwName})
				return len(tunnelList.Items)
			}, timeout, interval).Should(Equal(1))

			tunnel := tunnelList.Items[0]
			Expect(tunnel.Spec.SrcURL).To(Equal("udp://dns-service.default.svc:53"))
			Expect(tunnel.Spec.DstURL).To(Equal("udp://:53"))
		})

		It("Should fan L7 hostnames to all bastions and pin L4 hostnames to one", func(ctx context.Context) {
			// CRD validation rejects hostnames on TCP/UDP listeners,
			// so this test (and the matching empty-bastion case below)
			// uses fakeclient like the existing TCP-route test does.
			fakeScheme := k8sClient.Scheme()

			taasNS := "weft-system-bastion-test"
			taas := &weftv1alpha1.AquaductTaaS{
				ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: taasNS},
				Status: weftv1alpha1.AquaductTaaSStatus{
					Bastions: []weftv1alpha1.BastionInfo{
						{ID: "bastion-a", Name: "a", IP: "10.0.0.1"},
						{ID: "bastion-b", Name: "b", IP: "10.0.0.2"},
						{ID: "bastion-c", Name: "c", IP: "10.0.0.3"},
						{ID: "bastion-suspended", Name: "s", IP: "10.0.0.9", Suspended: true},
					},
					LastSyncTime: ptrTo(metav1.Now()),
				},
			}

			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{Name: "weft-gateway-class-bastion"},
				Spec: gatewayv1.GatewayClassSpec{
					ControllerName: weftgateway.ControllerName,
				},
			}

			gwName := "gw-bastion-assoc"
			webHost := gatewayv1.Hostname("web.bastion-test.example.com")
			tlsHost := gatewayv1.Hostname("tls.bastion-test.example.com")
			tcpHost := gatewayv1.Hostname("ssh.bastion-test.example.com")
			udpHost := gatewayv1.Hostname("dns.bastion-test.example.com")
			gateway := &gatewayv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{Name: gwName, Namespace: "default"},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &webHost},
						{Name: "tls", Port: 443, Protocol: gatewayv1.TLSProtocolType, Hostname: &tlsHost},
						{Name: "ssh", Port: 22, Protocol: gatewayv1.TCPProtocolType, Hostname: &tcpHost},
						{Name: "dns", Port: 53, Protocol: gatewayv1.UDPProtocolType, Hostname: &udpHost},
					},
				},
			}

			fakeClient := fakeclient.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(gwClass, gateway, taas).
				WithStatusSubresource(gwClass, gateway, taas).
				Build()

			r := &weftgateway.WeftGatewayReconciler{Client: fakeClient, Scheme: fakeScheme}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gwName, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying one DNSRecord per hostname, in the TaaS namespace")
			var records weftv1alpha1.DNSRecordList
			Eventually(func() int {
				fakeClient.List(ctx, &records, client.InNamespace(taasNS), client.MatchingLabels{
					"weft.aquaduct.dev/gateway-name":      gwName,
					"weft.aquaduct.dev/gateway-namespace": gateway.Namespace,
				})
				return len(records.Items)
			}, timeout, interval).Should(Equal(4))

			byHost := map[string]weftv1alpha1.DNSRecord{}
			for _, dr := range records.Items {
				byHost[dr.Spec.DomainName] = dr
			}

			eligibleIDs := map[string]bool{
				"bastion-a": true,
				"bastion-b": true,
				"bastion-c": true,
			}

			By("L7 hostnames keep TargetBastionIDs nil (fan to all)")
			for _, h := range []string{string(webHost), string(tlsHost)} {
				dr, ok := byHost[h]
				Expect(ok).To(BeTrue(), "expected DNSRecord for %s", h)
				Expect(dr.Spec.TargetBastionIDs).To(BeNil(), "L7 hostname %s should fan to all bastions", h)
			}

			By("L4 hostnames are pinned to exactly one eligible bastion")
			for _, h := range []string{string(tcpHost), string(udpHost)} {
				dr, ok := byHost[h]
				Expect(ok).To(BeTrue(), "expected DNSRecord for %s", h)
				Expect(dr.Spec.TargetBastionIDs).To(HaveLen(1), "L4 hostname %s must pin to one bastion", h)
				Expect(eligibleIDs[dr.Spec.TargetBastionIDs[0]]).To(BeTrue(),
					"L4 hostname %s pinned to non-eligible bastion %q", h, dr.Spec.TargetBastionIDs[0])
				Expect(dr.Spec.TargetBastionIDs[0]).NotTo(Equal("bastion-suspended"),
					"suspended bastion must never be picked")
			}

			By("Re-reconcile leaves the same pin (deterministic)")
			before := byHost[string(tcpHost)].Spec.TargetBastionIDs[0]
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gwName, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())
			var afterRecord weftv1alpha1.DNSRecord
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      byHost[string(tcpHost)].Name,
				Namespace: taasNS,
			}, &afterRecord)).To(Succeed())
			Expect(afterRecord.Spec.TargetBastionIDs).To(ConsistOf(before))
		})

		It("Should NOT stamp a DNSRecord for an L4 hostname when no bastion is eligible", func(ctx context.Context) {
			// We can't safely write an explicit-empty TargetBastionIDs
			// (omitempty collapses []vs nil through serialization, which
			// would silently degrade to "fan to all"), so when no
			// bastion is eligible we just don't create the record. The
			// AquaductTaaS watch will re-enqueue this Gateway when a
			// bastion comes online and the record materializes then.
			fakeScheme := k8sClient.Scheme()

			taasNS := "weft-system-empty-bastion-test"
			taas := &weftv1alpha1.AquaductTaaS{
				ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: taasNS},
				Status: weftv1alpha1.AquaductTaaSStatus{
					Bastions: []weftv1alpha1.BastionInfo{
						{ID: "b1", IP: "10.1.0.1", Suspended: true},
					},
					LastSyncTime: ptrTo(metav1.Now()),
				},
			}

			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{Name: "weft-gateway-class-empty-bastion"},
				Spec: gatewayv1.GatewayClassSpec{
					ControllerName: weftgateway.ControllerName,
				},
			}

			gwName := "gw-empty-bastion"
			tcpHost := gatewayv1.Hostname("ssh.empty.example.com")
			gateway := &gatewayv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{Name: gwName, Namespace: "default"},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{Name: "ssh", Port: 22, Protocol: gatewayv1.TCPProtocolType, Hostname: &tcpHost},
					},
				},
			}

			fakeClient := fakeclient.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(gwClass, gateway, taas).
				WithStatusSubresource(gwClass, gateway, taas).
				Build()

			r := &weftgateway.WeftGatewayReconciler{Client: fakeClient, Scheme: fakeScheme}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gwName, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			var records weftv1alpha1.DNSRecordList
			Expect(fakeClient.List(ctx, &records, client.InNamespace(taasNS), client.MatchingLabels{
				"weft.aquaduct.dev/gateway-name": gwName,
			})).To(Succeed())
			Expect(records.Items).To(BeEmpty(),
				"L4 hostname with no eligible bastion must not produce a DNSRecord (would silently fan-out wrong)")
		})

		It("Should pin Gateway DNSRecords to local in-cluster BastionID across reconciles when targetLocalInClusterBastions is true", func(ctx context.Context) {
			fakeScheme := k8sClient.Scheme()
			taasNS := "weft-system-local-pin-test"
			taas := &weftv1alpha1.AquaductTaaS{
				ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: taasNS},
				Spec: weftv1alpha1.AquaductTaaSSpec{
					RegisterInternalServers:      true,
					TargetLocalInClusterBastions: true,
				},
				Status: weftv1alpha1.AquaductTaaSStatus{
					Bastions: []weftv1alpha1.BastionInfo{
						{ID: "hosted-lab0", IP: "5.78.28.244", Location: aquaducttaas.BastionLocationHosted},
						{ID: "ic-atlas", IP: "64.98.1.168", Location: aquaducttaas.BastionLocationInCluster},
					},
					LastSyncTime: ptrTo(metav1.Now()),
				},
			}
			localWS := &weftv1alpha1.WeftServer{
				ObjectMeta: metav1.ObjectMeta{Name: "node-atlas", Namespace: taasNS},
				Spec: weftv1alpha1.WeftServerSpec{
					Location: weftv1alpha1.WeftServerLocationInternal,
				},
				Status: weftv1alpha1.WeftServerStatus{
					BastionID: "ic-atlas",
				},
			}
			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{Name: "weft-gateway-class-local-pin"},
				Spec:       gatewayv1.GatewayClassSpec{ControllerName: weftgateway.ControllerName},
			}
			httpsHost := gatewayv1.Hostname("aperture.brahma-s.dev")
			tcpHost := gatewayv1.Hostname("tcp.brahma-s.dev")
			gateway := &gatewayv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{Name: "gw-local-pin", Namespace: "default"},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{Name: "https", Port: 443, Protocol: gatewayv1.HTTPSProtocolType, Hostname: &httpsHost},
						{Name: "tcp", Port: 9000, Protocol: gatewayv1.TCPProtocolType, Hostname: &tcpHost},
					},
				},
			}

			fakeClient := fakeclient.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(gwClass, gateway, taas, localWS).
				WithStatusSubresource(gwClass, gateway, taas, localWS).
				Build()

			r := &weftgateway.WeftGatewayReconciler{Client: fakeClient, Scheme: fakeScheme}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}}

			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			var records weftv1alpha1.DNSRecordList
			Expect(fakeClient.List(ctx, &records, client.InNamespace(taasNS), client.MatchingLabels{
				"weft.aquaduct.dev/gateway-name": gateway.Name,
			})).To(Succeed())
			Expect(records.Items).To(HaveLen(2))
			for _, rec := range records.Items {
				Expect(rec.Spec.TargetBastionIDs).To(Equal([]string{"ic-atlas"}),
					"record %s should stay pinned to ic-atlas", rec.Spec.DomainName)
			}
		})

		It("Should defer DNSRecord creation when targetLocalInClusterBastions is true and no local BastionID is registered yet", func(ctx context.Context) {
			fakeScheme := k8sClient.Scheme()
			taasNS := "weft-system-local-defer-test"
			taas := &weftv1alpha1.AquaductTaaS{
				ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: taasNS},
				Spec: weftv1alpha1.AquaductTaaSSpec{
					RegisterInternalServers:      true,
					TargetLocalInClusterBastions: true,
				},
				Status: weftv1alpha1.AquaductTaaSStatus{
					Bastions: []weftv1alpha1.BastionInfo{
						{ID: "hosted-lab0", IP: "5.78.28.244", Location: aquaducttaas.BastionLocationHosted},
					},
					LastSyncTime: ptrTo(metav1.Now()),
				},
			}
			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{Name: "weft-gateway-class-local-defer"},
				Spec:       gatewayv1.GatewayClassSpec{ControllerName: weftgateway.ControllerName},
			}
			httpsHost := gatewayv1.Hostname("defer.brahma-s.dev")
			gateway := &gatewayv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{Name: "gw-local-defer", Namespace: "default"},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{Name: "https", Port: 443, Protocol: gatewayv1.HTTPSProtocolType, Hostname: &httpsHost},
					},
				},
			}

			fakeClient := fakeclient.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(gwClass, gateway, taas).
				WithStatusSubresource(gwClass, gateway, taas).
				Build()

			r := &weftgateway.WeftGatewayReconciler{Client: fakeClient, Scheme: fakeScheme}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			var records weftv1alpha1.DNSRecordList
			Expect(fakeClient.List(ctx, &records, client.InNamespace(taasNS), client.MatchingLabels{
				"weft.aquaduct.dev/gateway-name": gateway.Name,
			})).To(Succeed())
			Expect(records.Items).To(BeEmpty(), "must not fall back to hosted fan-out while waiting for local BastionID")
		})

		It("Should exclude in-cluster bastions from L4 picking when targetLocalInClusterBastions is false", func(ctx context.Context) {
			fakeScheme := k8sClient.Scheme()
			taasNS := "weft-system-l4-hosted-only"
			taas := &weftv1alpha1.AquaductTaaS{
				ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: taasNS},
				Status: weftv1alpha1.AquaductTaaSStatus{
					Bastions: []weftv1alpha1.BastionInfo{
						{ID: "hosted-lab0", IP: "5.78.28.244", Location: aquaducttaas.BastionLocationHosted},
						{ID: "ic-other-cluster", IP: "64.98.1.168", Location: aquaducttaas.BastionLocationInCluster},
					},
					LastSyncTime: ptrTo(metav1.Now()),
				},
			}
			gwClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{Name: "weft-gateway-class-l4-hosted-only"},
				Spec:       gatewayv1.GatewayClassSpec{ControllerName: weftgateway.ControllerName},
			}
			tcpHost := gatewayv1.Hostname("ssh.lab0.us")
			gateway := &gatewayv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{Name: "gw-l4-hosted-only", Namespace: "default"},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(gwClass.Name),
					Listeners: []gatewayv1.Listener{
						{Name: "ssh", Port: 22, Protocol: gatewayv1.TCPProtocolType, Hostname: &tcpHost},
					},
				},
			}

			fakeClient := fakeclient.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(gwClass, gateway, taas).
				WithStatusSubresource(gwClass, gateway, taas).
				Build()

			r := &weftgateway.WeftGatewayReconciler{Client: fakeClient, Scheme: fakeScheme}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			var records weftv1alpha1.DNSRecordList
			Expect(fakeClient.List(ctx, &records, client.InNamespace(taasNS), client.MatchingLabels{
				"weft.aquaduct.dev/gateway-name": gateway.Name,
			})).To(Succeed())
			Expect(records.Items).To(HaveLen(1))
			Expect(records.Items[0].Spec.TargetBastionIDs).To(Equal([]string{"hosted-lab0"}))
		})
	})
})
