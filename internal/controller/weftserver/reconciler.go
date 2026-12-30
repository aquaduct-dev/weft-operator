/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package weftserver

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
	"aquaduct.dev/weft-operator/internal/controller/aquaducttaas"
	"aquaduct.dev/weft-operator/internal/resource"
	weftclient "github.com/aquaduct-dev/weft/src/client"
)

// statusRefreshInterval is how often we re-poll a server for its tunnel
// list. Status carries live Tx/Rx counters, so it can never be "converged" —
// it has to be refreshed on a timer rather than by re-triggering on our own
// writes.
const statusRefreshInterval = 30 * time.Second

// defaultServerPort is weft server's own default listen port, used when the
// connection string has none.
const defaultServerPort = 9092

// WeftClient defines the interface for interacting with the weft server
type WeftClient interface {
	ListTunnels() (map[string]weftclient.TunnelInfo, error)
}

// WeftClientFactory defines a function to create a WeftClient
type WeftClientFactory func(url string, tunnelName string) (WeftClient, error)

// defaultClientFactory is the default implementation using the actual weftclient
func defaultClientFactory(urlStr string, tunnelName string) (WeftClient, error) {
	return weftclient.NewClient(urlStr, tunnelName)
}

// WeftServerReconciler reconciles a WeftServer object
type WeftServerReconciler struct {
	client.Client
	Scheme        *runtime.Scheme
	ClientFactory WeftClientFactory
	Clientset     kubernetes.Interface
	// WeftImage runs the server and the node probes; empty means
	// resource.DefaultWeftImage.
	WeftImage string
	// DisableNodeProber skips the NodeProber, which otherwise makes a
	// WeftServer for every node that can answer ACME challenges.
	DisableNodeProber bool
	// BastionAPIClient registers and heartbeats Internal WeftServers with
	// aquaduct.dev when linked to an AquaductTaaS. Optional (nil disables
	// in-cluster bastion registration).
	BastionAPIClient aquaducttaas.InClusterBastionAPIClient
	// PublicIPProbe optionally discovers the egress public IPv4 address when
	// no explicit ExternalIP, annotation, LoadBalancer ingress, connectionString
	// IP, or pinned Node ExternalIP is available.
	PublicIPProbe func(ctx context.Context) (string, error)
	// Now overrides time.Now in tests for deterministic heartbeat pacing.
	Now func() time.Time

	// weftClients keeps one logged-in client per connection string. Each
	// weft client owns its own http.Transport, which keeps its keep-alive
	// connection to the server open and can't be closed from here, so
	// building a new client every 30s refresh leaked one connection (and two
	// goroutines) per reconcile: ~4.7k idle connections and ~340Mi after a day.
	clientsMu   sync.Mutex
	weftClients map[string]WeftClient
}

// weftClientFor returns the cached client for connStr, creating it on first use.
func (r *WeftServerReconciler) weftClientFor(connStr string) (WeftClient, error) {
	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()
	if c, ok := r.weftClients[connStr]; ok {
		return c, nil
	}
	c, err := r.ClientFactory(connStr, "")
	if err != nil {
		return nil, err
	}
	if r.weftClients == nil {
		r.weftClients = map[string]WeftClient{}
	}
	r.weftClients[connStr] = c
	return c, nil
}

// forgetWeftClient drops the cached client for connStr so the next reconcile
// logs in again, e.g. after the server was re-provisioned with a new cert.
func (r *WeftServerReconciler) forgetWeftClient(connStr string) {
	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()
	delete(r.weftClients, connStr)
}

//+kubebuilder:rbac:groups=weft.aquaduct.dev,resources=weftservers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=weft.aquaduct.dev,resources=weftservers/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=weft.aquaduct.dev,resources=weftservers/finalizers,verbs=update
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=weft.aquaduct.dev,resources=aquaducttaases,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *WeftServerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	// Initialize ClientFactory if not set
	if r.ClientFactory == nil {
		r.ClientFactory = defaultClientFactory
	}

	var weftServer weftv1alpha1.WeftServer
	if err := r.Get(ctx, req.NamespacedName, &weftServer); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !weftServer.DeletionTimestamp.IsZero() {
		return r.handleInClusterDeletion(ctx, &weftServer)
	}

	// Snapshot status before any mutations (in-cluster registration or tunnel
	// polling) so commitStatus detects every real change.
	before := weftServer.Status.DeepCopy()

	depName := weftServer.Name + "-server"
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      depName,
			Namespace: weftServer.Namespace,
		},
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      depName,
			Namespace: weftServer.Namespace,
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-certs", weftServer.Name),
			Namespace: weftServer.Namespace,
		},
	}

	// Internal: Create or Update Deployment and Service
	labels := map[string]string{
		"app":      "weft-server",
		"instance": weftServer.Name,
	}

	// Parse port from ConnectionString. weft listens on 9092 unless told
	// otherwise, and the status check dials 9092 for a port-less string.
	port := int32(defaultServerPort)
	var connectionSecret string
	// Always bind to 0.0.0.0 to listen on all interfaces
	bindIP := "0.0.0.0"

	u, err := url.Parse(weftServer.Spec.ConnectionString)
	if err == nil {
		p := u.Port()
		if p != "" {
			if pInt, err := strconv.Atoi(p); err == nil {
				port = int32(pInt)
			}
		}
		// The secret is stored as the username in the URL (weft://<secret>@<host>)
		connectionSecret = u.User.Username()
	} else {
		log.Error(err, "Failed to parse ConnectionString, using the default port", "port", defaultServerPort)
	}

	// Construct command arguments
	cmdArgs := []string{"server"}
	if connectionSecret != "" {
		cmdArgs = append(cmdArgs, fmt.Sprintf("--connection-secret=%s", connectionSecret))
	}
	if bindIP != "" {
		cmdArgs = append(cmdArgs, fmt.Sprintf("--bind-ip=%s", bindIP))
	}
	// Only when it differs from weft's default, so existing servers' args
	// (and pods) are unchanged.
	if port != defaultServerPort {
		cmdArgs = append(cmdArgs, fmt.Sprintf("--port=%d", port))
	}
	if weftServer.Spec.BindInterface != "" {
		cmdArgs = append(cmdArgs, fmt.Sprintf("--bind-interface=%s", weftServer.Spec.BindInterface))
	}
	if weftServer.Spec.UsageReportingURL != "" {
		cmdArgs = append(cmdArgs, fmt.Sprintf("--usage-reporting-url=%s", weftServer.Spec.UsageReportingURL))
	}

	// Add PVC mount path
	certsPath := "/var/lib/weft/certs"
	cmdArgs = append(cmdArgs, fmt.Sprintf("--certs-cache-path=%s", certsPath))

	var envVars []corev1.EnvVar
	if weftServer.Spec.CloudflareTokenSecretRef != nil {
		cmdArgs = append(cmdArgs, "--cloudflare-token=$(CLOUDFLARE_TOKEN)")
		envVars = append(envVars, corev1.EnvVar{
			Name: "CLOUDFLARE_TOKEN",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: weftServer.Spec.CloudflareTokenSecretRef,
			},
		})
	}

	// Reconcile PVC
	_, err = resource.Resource(resource.Options{
		Name: fmt.Sprintf("pvc/%s", pvc.Name),
		Log:  func(v ...any) { log.Info(fmt.Sprint(v...)) },
		Exists: func() bool {
			return r.Get(ctx, client.ObjectKeyFromObject(pvc), pvc) == nil
		},
		ShouldExist: func() bool {
			return weftServer.Spec.Location != weftv1alpha1.WeftServerLocationExternal
		},
		IsUpToDate: func() bool {
			// PVCs are immutable usually, but we can check size? For now, assume existing is fine.
			return true
		},
		Create: func() error {
			_, err := controllerutil.CreateOrUpdate(ctx, r.Client, pvc, func() error {
				pvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
				pvc.Spec.Resources = corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: k8sresource.MustParse("1Gi"),
					},
				}
				return controllerutil.SetOwnerReference(&weftServer, pvc, r.Scheme)
			})
			return err
		},
		Update: func() error {
			// Generally no-op for PVC
			return nil
		},
		Delete: func() error {
			return r.Delete(ctx, pvc)
		},
	})
	if err != nil {
		log.Error(err, "Failed to reconcile PVC")
		return r.updateWeftServerStatus(ctx, &weftServer, before, err)
	}

	// Reconcile Deployment
	_, err = resource.Resource(resource.Options{
		Name: fmt.Sprintf("deployment/%s", depName),
		Log:  func(v ...any) { log.Info(fmt.Sprint(v...)) },
		Exists: func() bool {
			return r.Get(ctx, client.ObjectKeyFromObject(dep), dep) == nil
		},
		ShouldExist: func() bool {
			return weftServer.Spec.Location != weftv1alpha1.WeftServerLocationExternal
		},
		IsUpToDate: func() bool {
			return false // Always attempt to sync
		},
		Create: func() error {
			_, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
				dep.Spec.Selector = &metav1.LabelSelector{
					MatchLabels: labels,
				}
				dep.Spec.Replicas = int32Ptr(1)
				dep.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
				dep.Spec.Template.ObjectMeta.Labels = labels
				dep.Spec.Template.Spec.HostNetwork = true
				dep.Spec.Template.Spec.Affinity = serverAffinity(&weftServer)
				dep.Spec.Template.Spec.Volumes = []corev1.Volume{
					{
						Name: "certs",
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
								ClaimName: pvc.Name,
							},
						},
					},
				}

				dep.Spec.Template.Spec.Containers = []corev1.Container{
					{
						Name:            "server",
						Image:           resource.WeftImageOr(r.WeftImage),
						Args:            cmdArgs,
						Env:             envVars,
						ImagePullPolicy: resource.PullPolicy(resource.WeftImageOr(r.WeftImage)),
						VolumeMounts: []corev1.VolumeMount{
							{
								Name:      "certs",
								MountPath: certsPath,
							},
						},
					},
				}
				return controllerutil.SetOwnerReference(&weftServer, dep, r.Scheme)
			})
			return err
		},
		Update: func() error {
			_, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
				dep.Spec.Selector = &metav1.LabelSelector{
					MatchLabels: labels,
				}
				dep.Spec.Replicas = int32Ptr(1)
				dep.Spec.Template.ObjectMeta.Labels = labels
				dep.Spec.Template.Spec.HostNetwork = true
				dep.Spec.Template.Spec.Affinity = serverAffinity(&weftServer)
				dep.Spec.Template.Spec.Volumes = []corev1.Volume{
					{
						Name: "certs",
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
								ClaimName: pvc.Name,
							},
						},
					},
				}
				dep.Spec.Template.Spec.Containers = []corev1.Container{
					{
						Name:            "server",
						Image:           resource.WeftImageOr(r.WeftImage),
						Args:            cmdArgs,
						Env:             envVars,
						ImagePullPolicy: resource.PullPolicy(resource.WeftImageOr(r.WeftImage)),
						VolumeMounts: []corev1.VolumeMount{
							{
								MountPath: certsPath,
								Name:      "certs",
							},
						},
					},
				}
				return controllerutil.SetOwnerReference(&weftServer, dep, r.Scheme)
			})
			return err
		},
		Delete: func() error {
			return r.Delete(ctx, dep)
		},
	})
	if err != nil {
		log.Error(err, "Failed to reconcile Deployment")
		return r.updateWeftServerStatus(ctx, &weftServer, before, err)
	}

	// Reconcile Service
	_, err = resource.Resource(resource.Options{
		Name: fmt.Sprintf("service/%s", depName),
		Log:  func(v ...any) { log.Info(fmt.Sprint(v...)) },
		Exists: func() bool {
			return r.Get(ctx, client.ObjectKeyFromObject(svc), svc) == nil
		},
		ShouldExist: func() bool {
			return weftServer.Spec.Location != weftv1alpha1.WeftServerLocationExternal
		},
		IsUpToDate: func() bool {
			return false // Always attempt to sync
		},
		Create: func() error {
			_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
				svc.Spec.Selector = labels
				svc.Spec.Type = corev1.ServiceTypeClusterIP
				svc.Spec.Ports = []corev1.ServicePort{
					{
						Name:       "server",
						Port:       port,
						TargetPort: intstr.FromInt(int(port)),
						Protocol:   corev1.ProtocolTCP,
					},
				}
				return controllerutil.SetOwnerReference(&weftServer, svc, r.Scheme)
			})
			return err
		},
		Update: func() error {
			_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
				svc.Spec.Selector = labels
				svc.Spec.Type = corev1.ServiceTypeClusterIP
				svc.Spec.Ports = []corev1.ServicePort{
					{
						Name:       "server",
						Port:       port,
						TargetPort: intstr.FromInt(int(port)),
						Protocol:   corev1.ProtocolTCP,
					},
				}
				return controllerutil.SetOwnerReference(&weftServer, svc, r.Scheme)
			})
			return err
		},
		Delete: func() error {
			return r.Delete(ctx, svc)
		},
	})
	if err != nil {
		log.Error(err, "Failed to reconcile Service")
		return r.updateWeftServerStatus(ctx, &weftServer, before, err)
	}

	// If external, we returned early in the old code, but here we might continue to updateStatus.
	// If external, ShouldExist was false, so Dep/Svc were deleted.
	// We should still update status.

	if weftServer.Spec.Location == weftv1alpha1.WeftServerLocationExternal {
		return r.updateWeftServerStatus(ctx, &weftServer, before, nil)
	}

	// Refresh Service so LoadBalancer ingress status is up-to-date for
	// in-cluster public IP discovery.
	var liveSvc *corev1.Service
	if err := r.Get(ctx, client.ObjectKeyFromObject(svc), svc); err == nil {
		liveSvc = svc
	}
	if err := r.reconcileInClusterRegistration(ctx, &weftServer, liveSvc); err != nil {
		log.Error(err, "Failed to reconcile in-cluster bastion registration")
		return ctrl.Result{}, err
	}

	// Get deployment status and update WeftServer status
	if err := r.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		log.Error(err, "Failed to get deployment after creation/update")
		return r.updateWeftServerStatus(ctx, &weftServer, before, err)
	}

	return r.updateWeftServerStatus(ctx, &weftServer, before, nil)
}

func (r *WeftServerReconciler) updateWeftServerStatus(ctx context.Context, weftServer *weftv1alpha1.WeftServer, before *weftv1alpha1.WeftServerStatus, reconcileErr error) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	// Set initial status conditions
	if reconcileErr != nil {
		meta.SetStatusCondition(&weftServer.Status.Conditions, metav1.Condition{
			Type:    "Available",
			Status:  metav1.ConditionFalse,
			Reason:  "ReconcilingError",
			Message: reconcileErr.Error(),
		})
	} else {
		// Create weftclient and list tunnels
		connStr := weftServer.Spec.ConnectionString
		if weftServer.Spec.Location == weftv1alpha1.WeftServerLocationInternal {
			u, err := url.Parse(connStr)
			if err == nil {
				svcName := fmt.Sprintf("%s-server", weftServer.Name)
				var svc corev1.Service
				if err := r.Client.Get(ctx, client.ObjectKey{Name: svcName, Namespace: weftServer.Namespace}, &svc); err != nil {
					log.Error(err, "Failed to get Service for internal server", "service", svcName, "namespace", weftServer.Namespace)
					// Fallback to original connection string if service not found
				} else {
					port := u.Port()
					if port == "" {
						port = "9092"
					}
					u.Host = fmt.Sprintf("%s:%s", svc.Spec.ClusterIP, port)
					connStr = u.String()
				}
			} else {
				log.Error(err, "Failed to parse ConnectionString for internal URL reconstruction")
			}
		}

		weftClient, err := r.weftClientFor(connStr)
		if err != nil {
			log.Error(err, "Failed to create weft client")
			meta.SetStatusCondition(&weftServer.Status.Conditions, metav1.Condition{
				Type:    "Available",
				Status:  metav1.ConditionFalse,
				Reason:  "ClientError",
				Message: fmt.Sprintf("Failed to create weft client: %s", err.Error()),
			})
			if err := r.commitStatus(ctx, weftServer, before); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: statusRefreshInterval}, nil
		}

		tunnels, err := weftClient.ListTunnels()
		if err != nil {
			r.forgetWeftClient(connStr)
			// Check if it's a connection error (server might be starting up)
			if strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "no such host") {
				log.Info("Failed to connect to weft server (server might be starting)", "error", err)
				meta.SetStatusCondition(&weftServer.Status.Conditions, metav1.Condition{
					Type:    "Available",
					Status:  metav1.ConditionFalse,
					Reason:  "ConnectionError",
					Message: fmt.Sprintf("Failed to connect: %s", err.Error()),
				})
			} else {
				log.Error(err, "Failed to list tunnels from weft server")
				meta.SetStatusCondition(&weftServer.Status.Conditions, metav1.Condition{
					Type:    "Available",
					Status:  metav1.ConditionFalse,
					Reason:  "TunnelListError",
					Message: fmt.Sprintf("Failed to list tunnels: %s", err.Error()),
				})
			}
			if err := r.commitStatus(ctx, weftServer, before); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: statusRefreshInterval}, nil
		}

		// Convert weftclient.TunnelInfo to weftv1alpha1.TunnelStatus
		weftServer.Status.Tunnels = make([]weftv1alpha1.TunnelStatus, 0, len(tunnels))
		for _, tunnelInfo := range tunnels {
			weftServer.Status.Tunnels = append(weftServer.Status.Tunnels, weftv1alpha1.TunnelStatus{
				Tx:     tunnelInfo.Tx,
				Rx:     tunnelInfo.Rx,
				SrcURL: tunnelInfo.SrcURL,
				DstURL: tunnelInfo.DstURL,
			})
		}

		meta.SetStatusCondition(&weftServer.Status.Conditions, metav1.Condition{
			Type:    "Available",
			Status:  metav1.ConditionTrue,
			Reason:  "Reconciled",
			Message: "WeftServer reconciled successfully",
		})
	}

	return ctrl.Result{RequeueAfter: statusRefreshInterval}, r.commitStatus(ctx, weftServer, before)
}

// commitStatus writes the status subresource only when it differs from what
// we read at the top of the pass.
//
// Status.Tunnels carries live Tx/Rx byte counters scraped from the server, so
// an unconditional Status().Update produced a fresh resourceVersion on every
// reconcile. That write fed the controller's own For() watch, which enqueued
// another reconcile, which scraped new counters, which wrote again — a hot
// loop bounded only by how fast the API server would take writes. It also
// fanned out through WeftTunnel's Watches(&WeftServer{}) to every tunnel in
// the cluster. Refresh is now driven by statusRefreshInterval instead.
func (r *WeftServerReconciler) commitStatus(ctx context.Context, weftServer *weftv1alpha1.WeftServer, before *weftv1alpha1.WeftServerStatus) error {
	if equality.Semantic.DeepEqual(before, &weftServer.Status) {
		return nil
	}
	return r.Status().Update(ctx, weftServer)
}

// NodeLabel names the node a node prober's WeftServer was made for. Its
// connection string is that node's public IP.
const NodeLabel = "weft.aquaduct.dev/node"

// serverAffinity keeps weft servers off autoscaler nodes. A server made for
// one node (NodeLabel) must run on that node: its clients dial that node's
// IP, and on any other node its hostNetwork ports clash with whatever
// listens there (another node's server, a bastion).
func serverAffinity(ws *weftv1alpha1.WeftServer) *corev1.Affinity {
	exprs := []corev1.NodeSelectorRequirement{{
		Key:      "node.kubernetes.io/role",
		Operator: corev1.NodeSelectorOpNotIn,
		Values:   []string{"autoscaler-node"},
	}}
	if node := ws.Labels[NodeLabel]; node != "" {
		exprs = append(exprs, corev1.NodeSelectorRequirement{
			Key:      corev1.LabelHostname,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{node},
		})
	}
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: exprs}},
		},
	}}
}

func int32Ptr(i int32) *int32 {
	return &i
}

// SetupWithManager sets up the controller with the Manager.
func (r *WeftServerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if !r.DisableNodeProber {
		if err := mgr.Add(&NodeProber{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Clientset: r.Clientset, WeftImage: r.WeftImage}); err != nil {
			return err
		}
	}

	// GenerationChangedPredicate keeps our own status writes from
	// re-enqueueing us: generation only moves when .spec (or deletion)
	// changes, and status updates leave it alone.
	return ctrl.NewControllerManagedBy(mgr).
		For(&weftv1alpha1.WeftServer{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}
