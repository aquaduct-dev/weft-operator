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

package wefttunnel

import (
	"aquaduct.dev/weft-operator/internal/resource"
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
)

// WeftTunnelReconciler reconciles a WeftTunnel object
type WeftTunnelReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// WeftImage runs the tunnel clients; empty means
	// resource.DefaultWeftImage.
	WeftImage string
	// Pool, when enabled, lets servers' tunnel pools carry tunnels instead
	// of per-tunnel Deployments (see pool_reconciler.go).
	Pool *Pool
}

//+kubebuilder:rbac:groups=weft.aquaduct.dev,resources=wefttunnels,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=weft.aquaduct.dev,resources=wefttunnels/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=weft.aquaduct.dev,resources=wefttunnels/finalizers,verbs=update
//+kubebuilder:rbac:groups=weft.aquaduct.dev,resources=weftservers,verbs=get;list;watch
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *WeftTunnelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	var weftTunnel weftv1alpha1.WeftTunnel
	if err := r.Get(ctx, req.NamespacedName, &weftTunnel); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Ensure GVK is set for SetOwnerReference
	if weftTunnel.GetObjectKind().GroupVersionKind().Empty() {
		weftTunnel.SetGroupVersionKind(weftv1alpha1.GroupVersion.WithKind("WeftTunnel"))
	}

	var reconcileErr error
	// pooled lists the target servers whose tunnel pools carry this tunnel.
	var pooled []weftv1alpha1.WeftServer
	defer func() {
		if err := r.updateStatus(ctx, &weftTunnel, pooled, reconcileErr); err != nil {
			log.Error(err, "Failed to update WeftTunnel status")
		}
	}()

	// Identify target WeftServers
	targetServers, err := resolveTargets(ctx, r.Client, &weftTunnel)
	if err != nil {
		log.Error(err, "Failed to resolve target WeftServers")
		reconcileErr = err
		return ctrl.Result{}, err
	}

	// Track expected deployments to prune others later
	expectedDeployments := make(map[string]bool)

	pooled = nil
	for _, srv := range targetServers {
		// A server whose tunnel pool is serving carries this tunnel there;
		// leaving its Deployment out of expectedDeployments prunes it.
		serving, err := r.poolServing(ctx, &srv)
		if err != nil {
			reconcileErr = err
			return ctrl.Result{}, err
		}
		if serving {
			pooled = append(pooled, srv)
			continue
		}

		targetURL, err := r.constructTargetURL(&srv)
		if err != nil {
			log.Error(err, "Failed to construct target URL", "server", srv.Name)
			continue
		}

		// Deployment Name: tunnel-<TunnelName>-to-<ServerName>
		depName := fmt.Sprintf("tunnel-%s-to-%s", weftTunnel.Name, srv.Name)
		expectedDeployments[depName] = true

		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      depName,
				Namespace: weftTunnel.Namespace,
			},
		}

		labels := map[string]string{
			"app":        "weft-tunnel",
			"tunnel":     weftTunnel.Name,
			"target":     srv.Name,
			"created-by": "weft-operator",
		}

		// Command: weft tunnel --tunnel-name=<name> <targetURL> <srcURL> <dstURL>
		cmdArgs := []string{
			"tunnel",
			fmt.Sprintf("--tunnel-name=%s", weftTunnel.Name),
			targetURL,
			weftTunnel.Spec.SrcURL,
			weftTunnel.Spec.DstURL,
		}

		op, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
			dep.ObjectMeta.Labels = labels
			dep.Spec.Selector = &metav1.LabelSelector{
				MatchLabels: labels,
			}
			dep.Spec.Replicas = int32Ptr(1)
			dep.Spec.MinReadySeconds = 15
			dep.Spec.Template.ObjectMeta.Labels = labels
			dep.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
			// Mutate the container in place rather than replacing the slice.
			// Assigning a fresh []Container dropped the fields the API server
			// defaults (terminationMessagePath, terminationMessagePolicy,
			// resources), so CreateOrUpdate saw a diff on every single pass
			// and issued an Update that the server then defaulted straight
			// back — an endless stream of no-op writes, one per tunnel per
			// reconcile, that buried the logs and hammered the API server.
			tunnelContainer := containerByName(&dep.Spec.Template.Spec.Containers, "tunnel")
			image := resource.WeftImageOr(r.WeftImage)
			tunnelContainer.Image = image
			tunnelContainer.Args = cmdArgs
			tunnelContainer.ImagePullPolicy = resource.PullPolicy(image)
			// A controller reference, not a plain owner reference: Owns()
			// only maps events from Deployments whose controller is the
			// tunnel, so with a plain ref the Deployment becoming ready never
			// re-queued the tunnel and it stayed Available=False/
			// WaitingForDeployments until something else touched it.
			// (Upserting replaces an existing plain ref to the same tunnel.)
			err := controllerutil.SetControllerReference(&weftTunnel, dep, r.Scheme)
			if err != nil {
				log.Error(err, "SetControllerReference failed")
				return err
			}
			return nil
		})
		if err != nil {
			log.Error(err, "Failed to reconcile Tunnel Deployment", "deployment", depName)
			reconcileErr = err
			return ctrl.Result{}, err
		}

		if op != controllerutil.OperationResultNone {
			log.Info("Tunnel Deployment reconciled", "deployment", depName, "operation", op)
		}
	}

	// Prune deployments that are no longer needed
	// List all deployments owned by this WeftTunnel
	var depList appsv1.DeploymentList
	if err := r.List(ctx, &depList, client.InNamespace(req.Namespace), client.MatchingLabels{"tunnel": weftTunnel.Name, "created-by": "weft-operator"}); err != nil {
		log.Error(err, "Failed to list existing deployments")
		reconcileErr = err
		return ctrl.Result{}, err
	}

	for _, d := range depList.Items {
		if !expectedDeployments[d.Name] {
			log.Info("Deleting obsolete tunnel deployment", "deployment", d.Name)
			if err := r.Delete(ctx, &d); err != nil {
				log.Error(err, "Failed to delete obsolete deployment", "deployment", d.Name)
				reconcileErr = err
				return ctrl.Result{}, err
			}
		}
	}

	return ctrl.Result{}, nil
}

// poolServing reports whether srv's tunnel pool has taken over its tunnels.
func (r *WeftTunnelReconciler) poolServing(ctx context.Context, srv *weftv1alpha1.WeftServer) (bool, error) {
	if !r.Pool.Enabled() {
		return false, nil
	}
	var dep appsv1.Deployment
	err := r.Get(ctx, types.NamespacedName{Name: PoolName(srv.Name), Namespace: srv.Namespace}, &dep)
	if errors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return dep.Annotations[PoolServingAnnotation] == "true", nil
}

func (r *WeftTunnelReconciler) updateStatus(ctx context.Context, weftTunnel *weftv1alpha1.WeftTunnel, pooled []weftv1alpha1.WeftServer, reconcileErr error) error {
	// Re-calculate readiness based on deployments
	// Note: This is a bit redundant with the check in the loop, but safer because
	// the loop logic above depends on the CreateOrUpdate return which might not be fully up-to-date regarding Status
	// if the object was just created.
	// Actually, relying on the loop variable `allReady` passed via closure/argument is hard because updateStatus is deferred.
	// We need to re-check the deployments here or accept that `defer` captures arguments at call time? No, defer executes function at end.
	// But we can't easily pass `allReady` to the deferred function unless we wrap it.

	// Let's just list the deployments again to be sure.
	var depList appsv1.DeploymentList
	if err := r.List(ctx, &depList, client.InNamespace(weftTunnel.Namespace), client.MatchingLabels{"tunnel": weftTunnel.Name, "created-by": "weft-operator"}); err != nil {
		return err
	}

	allReady := true
	if len(depList.Items) == 0 && len(pooled) == 0 {
		// No deployments yet?
		allReady = false
	}
	for _, d := range depList.Items {
		if d.Status.ReadyReplicas == 0 {
			allReady = false
			break
		}
	}
	for _, srv := range pooled {
		var pool appsv1.Deployment
		if err := r.Get(ctx, types.NamespacedName{Name: PoolName(srv.Name), Namespace: srv.Namespace}, &pool); err != nil || pool.Status.ReadyReplicas == 0 {
			allReady = false
		}
	}

	if reconcileErr != nil {
		meta.SetStatusCondition(&weftTunnel.Status.Conditions, metav1.Condition{
			Type:    "Available",
			Status:  metav1.ConditionFalse,
			Reason:  "ReconcileError",
			Message: reconcileErr.Error(),
		})
	} else if !allReady {
		meta.SetStatusCondition(&weftTunnel.Status.Conditions, metav1.Condition{
			Type:    "Available",
			Status:  metav1.ConditionFalse,
			Reason:  "WaitingForDeployments",
			Message: "One or more tunnel deployments are not yet available",
		})
	} else {
		meta.SetStatusCondition(&weftTunnel.Status.Conditions, metav1.Condition{
			Type:    "Available",
			Status:  metav1.ConditionTrue,
			Reason:  "Reconciled",
			Message: "WeftTunnel reconciled successfully and all tunnels are up",
		})
	}
	return r.Status().Update(ctx, weftTunnel)
}

func (r *WeftTunnelReconciler) constructTargetURL(srv *weftv1alpha1.WeftServer) (string, error) {
	// Always use the connection string from the WeftServer spec.
	// This ensures the tunnel connects to the IP/hostname specified in the WeftServer,
	// which corresponds to the IP the server is bound to (or intended to be accessed via).
	return srv.Spec.ConnectionString, nil
}

func int32Ptr(i int32) *int32 {
	return &i
}

// containerByName returns a pointer to the named container in the pod spec,
// appending an empty one if it isn't there yet. Callers set only the fields
// they own so anything the API server defaulted survives the round trip.
func containerByName(containers *[]corev1.Container, name string) *corev1.Container {
	for i := range *containers {
		if (*containers)[i].Name == name {
			return &(*containers)[i]
		}
	}
	*containers = append(*containers, corev1.Container{Name: name})
	return &(*containers)[len(*containers)-1]
}

// SetupWithManager sets up the controller with the Manager.
func (r *WeftTunnelReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&weftv1alpha1.WeftTunnel{}).
		Owns(&appsv1.Deployment{}).
		// A pool starting or stopping to serve moves its server's tunnels.
		Watches(
			&appsv1.Deployment{},
			handler.EnqueueRequestsFromMapFunc(r.findTunnelsForPool),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
				return o.GetLabels()["app"] == PoolAppLabel
			})),
		).
		Watches(
			&weftv1alpha1.WeftServer{},
			handler.EnqueueRequestsFromMapFunc(r.findTunnelsForServer),
			// Only .spec.connectionString feeds the tunnel command line, so
			// re-enqueueing every tunnel for a server's status write (which
			// happens whenever its Tx/Rx counters move) is pure churn.
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Complete(r)
}

// findTunnelsForPool maps a pool Deployment to the tunnels of its server.
func (r *WeftTunnelReconciler) findTunnelsForPool(ctx context.Context, obj client.Object) []reconcile.Request {
	var srv weftv1alpha1.WeftServer
	key := types.NamespacedName{Name: obj.GetLabels()[PoolServerLabel], Namespace: obj.GetNamespace()}
	if err := r.Get(ctx, key, &srv); err != nil {
		return nil
	}
	return r.findTunnelsForServer(ctx, &srv)
}

// findTunnelsForServer returns a list of requests for WeftTunnels that
// target the given WeftServer. The matching logic mirrors Reconcile: a
// weft-system WeftServer is a target for every empty-TargetServers tunnel
// in any namespace (because Reconcile pulls weft-system servers in on top
// of same-namespace ones), while a WeftServer in any other namespace only
// matches tunnels co-located with it. Explicit TargetServers always
// resolve within the tunnel's own namespace, so cross-namespace servers
// never match that path.
func (r *WeftTunnelReconciler) findTunnelsForServer(ctx context.Context, obj client.Object) []reconcile.Request {
	server, ok := obj.(*weftv1alpha1.WeftServer)
	if !ok {
		return nil
	}

	var listOpts []client.ListOption
	if server.Namespace != "weft-system" {
		listOpts = append(listOpts, client.InNamespace(server.Namespace))
	}

	var tunnelList weftv1alpha1.WeftTunnelList
	if err := r.List(ctx, &tunnelList, listOpts...); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for _, tunnel := range tunnelList.Items {
		if !tunnelTargetsServer(&tunnel, server) {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      tunnel.Name,
				Namespace: tunnel.Namespace,
			},
		})
	}
	return requests
}
