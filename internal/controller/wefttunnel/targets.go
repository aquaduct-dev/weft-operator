/*
targets.go decides which WeftServers a WeftTunnel connects to. Both the
per-tunnel reconciler and the tunnel pool reconciler use it, so a tunnel is
carried to the same servers whichever of them runs it.

A tunnel with no targetServers connects to every WeftServer in its own
namespace and in weft-system; one with targetServers connects to those names in
its own namespace.
*/
package wefttunnel

import (
	"context"
	"slices"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
)

// SystemNamespace holds WeftServers that every untargeted tunnel uses.
const SystemNamespace = "weft-system"

// tunnelTargetsServer reports whether tunnel connects to server.
func tunnelTargetsServer(tunnel *weftv1alpha1.WeftTunnel, server *weftv1alpha1.WeftServer) bool {
	if len(tunnel.Spec.TargetServers) == 0 {
		return tunnel.Namespace == server.Namespace || server.Namespace == SystemNamespace
	}
	return tunnel.Namespace == server.Namespace && slices.Contains(tunnel.Spec.TargetServers, server.Name)
}

// resolveTargets returns the WeftServers tunnel connects to.
func resolveTargets(ctx context.Context, c client.Client, tunnel *weftv1alpha1.WeftTunnel) ([]weftv1alpha1.WeftServer, error) {
	logger := log.FromContext(ctx)
	var out []weftv1alpha1.WeftServer
	if len(tunnel.Spec.TargetServers) == 0 {
		var list weftv1alpha1.WeftServerList
		if err := c.List(ctx, &list, client.InNamespace(tunnel.Namespace)); err != nil {
			return nil, err
		}
		out = append(out, list.Items...)
		if tunnel.Namespace != SystemNamespace {
			var sys weftv1alpha1.WeftServerList
			if err := c.List(ctx, &sys, client.InNamespace(SystemNamespace)); err != nil {
				return nil, err
			}
			out = append(out, sys.Items...)
		}
		return out, nil
	}
	for _, name := range tunnel.Spec.TargetServers {
		var srv weftv1alpha1.WeftServer
		if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: tunnel.Namespace}, &srv); err != nil {
			if errors.IsNotFound(err) {
				logger.Info("Target WeftServer not found, skipping", "name", name)
				continue
			}
			return nil, err
		}
		out = append(out, srv)
	}
	return out, nil
}
