/*
pool_reconciler.go runs a tunnel pool per WeftServer: one Deployment of
`weft tunnel --config` replicas, spread over different nodes, that carries
every WeftTunnel targeting the server, instead of one single-replica
Deployment per tunnel. Each replica registers every tunnel with --replica, so
the server routes around a replica whose pod or node goes away.

The pool is used only when it is enabled (Pool.Replicas > 0) and the server
says it supports replicas. Once a pool has had a ready replica its Deployment
is annotated as serving, and the WeftTunnel reconciler removes the per-tunnel
Deployments for that server. If the server is later found not to support
replicas the pool is deleted and per-tunnel Deployments come back.

Adding, removing or changing a tunnel only rewrites the pool's config Secret;
the replicas pick the change up without restarting.
*/
package wefttunnel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
	weftresource "aquaduct.dev/weft-operator/internal/resource"
)

// Pool configures tunnel pools; shared by both tunnel reconcilers.
type Pool struct {
	// Replicas per pool; 0 disables pools.
	Replicas int32
	// Features asks servers whether they support replicas.
	Features FeatureChecker
}

// Enabled reports whether pools are turned on.
func (p *Pool) Enabled() bool { return p != nil && p.Replicas > 0 && p.Features != nil }

// probeInterval is how often a pool's server is asked again for its features.
const probeInterval = 5 * time.Minute

// TunnelPoolReconciler reconciles WeftServers into tunnel pools.
type TunnelPoolReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	WeftImage string
	Pool      *Pool
}

//+kubebuilder:rbac:groups=weft.aquaduct.dev,resources=weftservers,verbs=get;list;watch
//+kubebuilder:rbac:groups=weft.aquaduct.dev,resources=wefttunnels,verbs=get;list;watch
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;patch

// Reconcile keeps one WeftServer's pool in line with its tunnels.
func (r *TunnelPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var server weftv1alpha1.WeftServer
	if err := r.Get(ctx, req.NamespacedName, &server); err != nil {
		// Owner references remove the pool with its server.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if server.GetObjectKind().GroupVersionKind().Empty() {
		server.SetGroupVersionKind(weftv1alpha1.GroupVersion.WithKind("WeftServer"))
	}

	if !r.Pool.Enabled() {
		return ctrl.Result{}, r.deletePool(ctx, &server)
	}

	supported, known := r.Pool.Features.Supports(ctx, server.Spec.ConnectionString, ReplicaFeature)
	exists, err := r.poolExists(ctx, &server)
	if err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case known && !supported:
		if exists {
			logger.Info("WeftServer does not support replica tunnels; removing its tunnel pool", "server", server.Name)
		}
		return ctrl.Result{RequeueAfter: probeInterval}, r.deletePool(ctx, &server)
	case !known && !exists:
		logger.Info("Cannot ask WeftServer for its features yet; keeping per-tunnel Deployments", "server", server.Name)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	tunnels, err := r.tunnelsFor(ctx, &server)
	if err != nil {
		return ctrl.Result{}, err
	}
	config, skipped, err := poolConfig(&server, tunnels, true)
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, s := range skipped {
		logger.Info("WeftTunnel left out of the tunnel pool", "server", server.Name, "reason", s)
	}

	name := PoolName(server.Name)
	labels := poolLabels(server.Name)

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: server.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		secret.Labels = labels
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{poolConfigKey: config}
		return controllerutil.SetControllerReference(&server, secret, r.Scheme)
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("tunnel pool config: %w", err)
	}

	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: server.Namespace}}
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		mutatePoolDeployment(dep, server.Name, r.Pool.Replicas, weftresource.WeftImageOr(r.WeftImage))
		// The serving mark only ever goes on, never off.
		if dep.Status.ReadyReplicas > 0 {
			if dep.Annotations == nil {
				dep.Annotations = map[string]string{}
			}
			dep.Annotations[PoolServingAnnotation] = "true"
		}
		return controllerutil.SetControllerReference(&server, dep, r.Scheme)
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("tunnel pool deployment: %w", err)
	}
	if op != controllerutil.OperationResultNone {
		logger.Info("Tunnel pool reconciled", "server", server.Name, "tunnels", len(tunnels)-len(skipped), "operation", op)
	}

	if err := r.reconcilePDB(ctx, &server, name, labels); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.stampPods(ctx, &server, labels, config); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: probeInterval}, nil
}

// stampPods sets the config hash on every running pool pod. The kubelet
// refreshes a pod's Secret volumes when the pod changes, so this delivers a
// config change within seconds instead of the kubelet's sync period (a
// minute or more), and without restarting the pods: `weft tunnel --config`
// applies the new file itself. Only pods are annotated, never the pod
// template, which would roll the pool.
func (r *TunnelPoolReconciler) stampPods(ctx context.Context, server *weftv1alpha1.WeftServer, labels map[string]string, config []byte) error {
	sum := sha256.Sum256(config)
	hash := hex.EncodeToString(sum[:])[:16]
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(server.Namespace), client.MatchingLabels(labels)); err != nil {
		return fmt.Errorf("tunnel pool pods: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || pod.Annotations[PoolConfigHashAnnotation] == hash {
			continue
		}
		patch := client.MergeFrom(pod.DeepCopy())
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[PoolConfigHashAnnotation] = hash
		if err := r.Patch(ctx, pod, patch); err != nil && !errors.IsNotFound(err) {
			return fmt.Errorf("tunnel pool pod %s: %w", pod.Name, err)
		}
	}
	return nil
}

func (r *TunnelPoolReconciler) reconcilePDB(ctx context.Context, server *weftv1alpha1.WeftServer, name string, labels map[string]string) error {
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: server.Namespace}}
	if r.Pool.Replicas < 2 {
		return client.IgnoreNotFound(r.Delete(ctx, pdb))
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, pdb, func() error {
		pdb.Labels = labels
		minAvailable := intstr.FromInt32(1)
		pdb.Spec.MinAvailable = &minAvailable
		pdb.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
		return controllerutil.SetControllerReference(server, pdb, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("tunnel pool disruption budget: %w", err)
	}
	return nil
}

func (r *TunnelPoolReconciler) poolExists(ctx context.Context, server *weftv1alpha1.WeftServer) (bool, error) {
	var dep appsv1.Deployment
	err := r.Get(ctx, types.NamespacedName{Name: PoolName(server.Name), Namespace: server.Namespace}, &dep)
	if errors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// deletePool removes a server's pool, if any.
func (r *TunnelPoolReconciler) deletePool(ctx context.Context, server *weftv1alpha1.WeftServer) error {
	meta := metav1.ObjectMeta{Name: PoolName(server.Name), Namespace: server.Namespace}
	for _, obj := range []client.Object{
		&appsv1.Deployment{ObjectMeta: meta},
		&policyv1.PodDisruptionBudget{ObjectMeta: meta},
		&corev1.Secret{ObjectMeta: meta},
	} {
		if err := r.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// tunnelsFor lists every WeftTunnel that targets server.
func (r *TunnelPoolReconciler) tunnelsFor(ctx context.Context, server *weftv1alpha1.WeftServer) ([]weftv1alpha1.WeftTunnel, error) {
	var opts []client.ListOption
	if server.Namespace != SystemNamespace {
		opts = append(opts, client.InNamespace(server.Namespace))
	}
	var list weftv1alpha1.WeftTunnelList
	if err := r.List(ctx, &list, opts...); err != nil {
		return nil, err
	}
	var out []weftv1alpha1.WeftTunnel
	for i := range list.Items {
		if tunnelTargetsServer(&list.Items[i], server) {
			out = append(out, list.Items[i])
		}
	}
	return out, nil
}

// serversForTunnel maps a WeftTunnel event to the pools that carry it.
func (r *TunnelPoolReconciler) serversForTunnel(ctx context.Context, obj client.Object) []reconcile.Request {
	tunnel, ok := obj.(*weftv1alpha1.WeftTunnel)
	if !ok {
		return nil
	}
	// A deleted tunnel has no spec to resolve with; reconcile every server
	// that could have carried it.
	var servers weftv1alpha1.WeftServerList
	if err := r.List(ctx, &servers); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range servers.Items {
		if tunnelTargetsServer(tunnel, &servers.Items[i]) {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&servers.Items[i])})
		}
	}
	return reqs
}

// SetupWithManager registers the pool reconciler.
func (r *TunnelPoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("tunnelpool").
		For(&weftv1alpha1.WeftServer{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Secret{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Watches(&weftv1alpha1.WeftTunnel{}, handler.EnqueueRequestsFromMapFunc(r.serversForTunnel),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}
