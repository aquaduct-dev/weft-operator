// incluster_registration.go — Discovers the public IPv4/IPv6 of an Internal
// WeftServer, registers and heartbeats it with aquaduct.dev via an associated
// AquaductTaaS, records the stable bastion ID on WeftServer.Status, and
// deregisters it cleanly via a finalizer when the WeftServer is deleted.
package weftserver

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
	"aquaduct.dev/weft-operator/internal/controller/aquaducttaas"
)

const (
	// inClusterBastionFinalizer keeps an Internal WeftServer around during
	// deletion until we deregister its in-cluster bastion from aquaduct.dev.
	inClusterBastionFinalizer = "weft.aquaduct.dev/deregister-incluster-bastion"

	// ExternalIPAnnotation lets external tools or annotations supply a public
	// IPv4 address for an Internal WeftServer without modifying spec.
	ExternalIPAnnotation = "weft.aquaduct.dev/external-ip"
	// ExternalIPv6Annotation supplies an optional public IPv6 address.
	ExternalIPv6Annotation = "weft.aquaduct.dev/external-ipv6"

	// conditionBastionRegistered tracks whether an Internal WeftServer has
	// successfully registered/heartbeated with aquaduct.dev.
	conditionBastionRegistered = "BastionRegistered"

	// heartbeatInterval paces periodic unchanged-IP heartbeats to aquaduct.dev.
	// IP changes bypass this timer and heartbeat immediately.
	heartbeatInterval = 5 * time.Minute
)

var (
	errMissingTaaS    = errors.New("referenced AquaductTaaS not found")
	errAmbiguousTaaS  = errors.New("multiple AquaductTaaS objects have registerInternalServers=true; set spec.aquaductTaaSRef explicitly")
	errSecretNotFound = errors.New("access token secret not found")
	errSecretInvalid  = errors.New("access token secret invalid")
)

func (r *WeftServerReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// resolveTaaSForWeftServer resolves the AquaductTaaS and access token for an
// Internal WeftServer. Returns (nil, "", nil) when the server is External,
// BastionAPIClient is nil, or no AquaductTaaS is linked/opted-in.
func (r *WeftServerReconciler) resolveTaaSForWeftServer(ctx context.Context, ws *weftv1alpha1.WeftServer) (*weftv1alpha1.AquaductTaaS, string, error) {
	if r.BastionAPIClient == nil || ws.Spec.Location == weftv1alpha1.WeftServerLocationExternal {
		return nil, "", nil
	}

	var taas *weftv1alpha1.AquaductTaaS
	if ws.Spec.AquaductTaaSRef != nil && ws.Spec.AquaductTaaSRef.Name != "" {
		var obj weftv1alpha1.AquaductTaaS
		key := types.NamespacedName{Namespace: ws.Namespace, Name: ws.Spec.AquaductTaaSRef.Name}
		if err := r.Get(ctx, key, &obj); err != nil {
			if kerrors.IsNotFound(err) {
				return nil, "", fmt.Errorf("%w: %s", errMissingTaaS, key.String())
			}
			return nil, "", err
		}
		taas = &obj
	} else {
		var list weftv1alpha1.AquaductTaaSList
		if err := r.List(ctx, &list, client.InNamespace(ws.Namespace)); err != nil {
			return nil, "", err
		}
		var matches []weftv1alpha1.AquaductTaaS
		for i := range list.Items {
			item := &list.Items[i]
			if item.Spec.RegisterInternalServers && item.DeletionTimestamp.IsZero() {
				matches = append(matches, *item)
			}
		}
		if len(matches) == 0 {
			return nil, "", nil
		}
		if len(matches) > 1 {
			return nil, "", errAmbiguousTaaS
		}
		taas = &matches[0]
	}

	if taas.Spec.AccessTokenSecretRef == nil {
		return taas, "", fmt.Errorf("%w: AquaductTaaS %q has no spec.accessTokenSecretRef", errSecretInvalid, taas.Name)
	}
	var secret corev1.Secret
	skey := types.NamespacedName{Namespace: taas.Namespace, Name: taas.Spec.AccessTokenSecretRef.Name}
	if err := r.Get(ctx, skey, &secret); err != nil {
		if kerrors.IsNotFound(err) {
			return taas, "", fmt.Errorf("%w: %s", errSecretNotFound, skey.String())
		}
		return taas, "", err
	}
	data, ok := secret.Data[taas.Spec.AccessTokenSecretRef.Key]
	if !ok || len(data) == 0 {
		return taas, "", fmt.Errorf("%w: secret %q key %q missing or empty", errSecretInvalid, skey.Name, taas.Spec.AccessTokenSecretRef.Key)
	}
	return taas, string(data), nil
}

// discoverPublicIPs determines the public IPv4 (and optional IPv6) address for
// an Internal WeftServer using a clear priority order:
//  1. Explicit spec.externalIP / spec.externalIPv6
//  2. Annotations weft.aquaduct.dev/external-ip / external-ipv6
//  3. Server Service status.loadBalancer.ingress[].ip
//  4. Host in spec.connectionString (if public IPv4 — e.g. from NodeProber)
//  5. Pinned Node ExternalIP (when weft.aquaduct.dev/node label is set)
//  6. Optional PublicIPProbe callback
func (r *WeftServerReconciler) discoverPublicIPs(ctx context.Context, ws *weftv1alpha1.WeftServer, svc *corev1.Service) (string, string, error) {
	var ipv4, ipv6 string

	// 1. Explicit spec fields (strict validation so typos surface clearly).
	if s := strings.TrimSpace(ws.Spec.ExternalIP); s != "" {
		ip, err := parsePublicIPv4(s)
		if err != nil {
			return "", "", fmt.Errorf("spec.externalIP: %w", err)
		}
		ipv4 = ip
	}
	if s := strings.TrimSpace(ws.Spec.ExternalIPv6); s != "" {
		ip, err := parsePublicIPv6(s)
		if err != nil {
			return "", "", fmt.Errorf("spec.externalIPv6: %w", err)
		}
		ipv6 = ip
	}

	// 2. Annotations.
	if ipv4 == "" {
		if s := strings.TrimSpace(ws.Annotations[ExternalIPAnnotation]); s != "" {
			ip, err := parsePublicIPv4(s)
			if err != nil {
				return "", "", fmt.Errorf("annotation %s: %w", ExternalIPAnnotation, err)
			}
			ipv4 = ip
		}
	}
	if ipv6 == "" {
		if s := strings.TrimSpace(ws.Annotations[ExternalIPv6Annotation]); s != "" {
			ip, err := parsePublicIPv6(s)
			if err != nil {
				return "", "", fmt.Errorf("annotation %s: %w", ExternalIPv6Annotation, err)
			}
			ipv6 = ip
		}
	}

	// 3. LoadBalancer Service ingress IPs (the server's own Service if
	// LoadBalancer, plus any LoadBalancer Service in the same namespace
	// selecting this WeftServer's pods via instance=<ws.Name>).
	collectLB := func(s *corev1.Service) {
		if s == nil {
			return
		}
		for _, ing := range s.Status.LoadBalancer.Ingress {
			if ing.IP == "" {
				continue
			}
			if ipv4 == "" {
				if ip, err := parsePublicIPv4(ing.IP); err == nil {
					ipv4 = ip
				}
			}
			if ipv6 == "" {
				if ip, err := parsePublicIPv6(ing.IP); err == nil {
					ipv6 = ip
				}
			}
		}
	}
	collectLB(svc)
	if ipv4 == "" || ipv6 == "" {
		var svcList corev1.ServiceList
		if err := r.List(ctx, &svcList, client.InNamespace(ws.Namespace)); err == nil {
			for i := range svcList.Items {
				s := &svcList.Items[i]
				if s.Spec.Type != corev1.ServiceTypeLoadBalancer {
					continue
				}
				if s.Spec.Selector["app"] == "weft-server" && s.Spec.Selector["instance"] == ws.Name {
					collectLB(s)
				}
			}
		}
	}

	// 4. Host in spec.connectionString (e.g. NodeProber-populated public IP).
	if ipv4 == "" && ws.Spec.ConnectionString != "" {
		if u, err := url.Parse(ws.Spec.ConnectionString); err == nil {
			if ip, err := parsePublicIPv4(u.Hostname()); err == nil {
				ipv4 = ip
			}
		}
	}

	// 5. Pinned Node ExternalIP.
	if ipv4 == "" {
		if nodeName := ws.Labels[NodeLabel]; nodeName != "" {
			var node corev1.Node
			if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, &node); err == nil {
				for _, addr := range node.Status.Addresses {
					if addr.Type == corev1.NodeExternalIP {
						if ip, err := parsePublicIPv4(addr.Address); err == nil {
							ipv4 = ip
							break
						}
					}
				}
			}
		}
	}

	// 6. Optional PublicIPProbe callback.
	if ipv4 == "" && r.PublicIPProbe != nil {
		probed, err := r.PublicIPProbe(ctx)
		if err != nil {
			return "", "", fmt.Errorf("public IP probe: %w", err)
		}
		if probed = strings.TrimSpace(probed); probed != "" {
			ip, err := parsePublicIPv4(probed)
			if err != nil {
				return "", "", fmt.Errorf("public IP probe returned invalid address: %w", err)
			}
			ipv4 = ip
		}
	}

	return ipv4, ipv6, nil
}

func isPublicIP(addr netip.Addr) bool {
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return false
	}
	if addr.Is4() {
		if netip.MustParsePrefix("100.64.0.0/10").Contains(addr) {
			return false
		}
	}
	return true
}

func parsePublicIPv4(s string) (string, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || !addr.Is4() {
		return "", fmt.Errorf("invalid IPv4 %q", s)
	}
	if !isPublicIP(addr) {
		return "", fmt.Errorf("IPv4 %q is not publicly routable", s)
	}
	return addr.String(), nil
}

func parsePublicIPv6(s string) (string, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || !addr.Is6() || addr.Is4In6() {
		return "", fmt.Errorf("invalid IPv6 %q", s)
	}
	if !isPublicIP(addr) {
		return "", fmt.Errorf("IPv6 %q is not publicly routable", s)
	}
	return addr.String(), nil
}

// reconcileInClusterRegistration ensures an Internal WeftServer linked to an
// AquaductTaaS is registered and heartbeated with aquaduct.dev, updating
// ws.Status fields in place. Callers persist status via commitStatus.
func (r *WeftServerReconciler) reconcileInClusterRegistration(ctx context.Context, ws *weftv1alpha1.WeftServer, svc *corev1.Service) error {
	logger := log.FromContext(ctx)

	taas, token, err := r.resolveTaaSForWeftServer(ctx, ws)
	if err != nil {
		reason := "RegistrationError"
		switch {
		case errors.Is(err, errMissingTaaS):
			reason = "MissingAquaductTaaS"
		case errors.Is(err, errAmbiguousTaaS):
			reason = "AmbiguousAquaductTaaS"
		case errors.Is(err, errSecretNotFound), errors.Is(err, errSecretInvalid):
			reason = "SecretError"
		}
		logger.Error(err, "Failed to resolve AquaductTaaS for in-cluster bastion registration", "weftserver", ws.Name)
		meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{
			Type:               conditionBastionRegistered,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            err.Error(),
			ObservedGeneration: ws.Generation,
		})
		return nil
	}
	if taas == nil {
		return nil
	}

	// Stamp finalizer before registering so deletion cleans up the remote
	// in-cluster bastion record on aquaduct.dev.
	if !controllerutil.ContainsFinalizer(ws, inClusterBastionFinalizer) {
		controllerutil.AddFinalizer(ws, inClusterBastionFinalizer)
		if err := r.Update(ctx, ws); err != nil {
			return err
		}
	}

	ipv4, ipv6, err := r.discoverPublicIPs(ctx, ws, svc)
	if err != nil {
		logger.Error(err, "Failed to discover public IP for Internal WeftServer", "weftserver", ws.Name)
		meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{
			Type:               conditionBastionRegistered,
			Status:             metav1.ConditionFalse,
			Reason:             "InvalidExternalIP",
			Message:            err.Error(),
			ObservedGeneration: ws.Generation,
		})
		return nil
	}
	if ipv4 == "" && ipv6 == "" {
		meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{
			Type:               conditionBastionRegistered,
			Status:             metav1.ConditionFalse,
			Reason:             "NoPublicIP",
			Message:            "no public IPv4 or IPv6 discovered yet; set spec.externalIP, LoadBalancer Service, or node ExternalIP",
			ObservedGeneration: ws.Generation,
		})
		return nil
	}

	now := r.now()
	needsHeartbeat := ws.Status.BastionID == "" ||
		ws.Status.RegisteredIP != ipv4 ||
		ws.Status.RegisteredIPv6 != ipv6 ||
		ws.Status.LastHeartbeatTime == nil ||
		now.Sub(ws.Status.LastHeartbeatTime.Time) >= heartbeatInterval

	if !needsHeartbeat {
		return nil
	}

	clusterLabel := strings.TrimSpace(ws.Spec.ClusterLabel)
	if clusterLabel == "" {
		clusterLabel = strings.TrimSpace(taas.Spec.ClusterLabel)
	}
	clientID := fmt.Sprintf("%s/%s", ws.Namespace, ws.Name)
	if clusterLabel != "" {
		clientID = fmt.Sprintf("%s/%s/%s", clusterLabel, ws.Namespace, ws.Name)
	}

	apiCtx := aquaducttaas.WithEndpoint(ctx, taas.Spec.APIEndpoint)
	resp, err := r.BastionAPIClient.UpsertInClusterBastion(apiCtx, token, aquaducttaas.InClusterBastionRequest{
		ClientID:     clientID,
		Name:         ws.Name,
		ClusterLabel: clusterLabel,
		IP:           ipv4,
		IPv6:         ipv6,
	})
	if err != nil {
		logger.Error(err, "Failed to heartbeat in-cluster bastion to aquaduct.dev", "weftserver", ws.Name, "ip", ipv4)
		meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{
			Type:               conditionBastionRegistered,
			Status:             metav1.ConditionFalse,
			Reason:             "APIError",
			Message:            fmt.Sprintf("PUT /bastion/incluster: %s", err),
			ObservedGeneration: ws.Generation,
		})
		return nil
	}

	ts := metav1.NewTime(now)
	ws.Status.BastionID = resp.ID
	ws.Status.RegisteredIP = ipv4
	ws.Status.RegisteredIPv6 = ipv6
	ws.Status.LastHeartbeatTime = &ts
	meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{
		Type:               conditionBastionRegistered,
		Status:             metav1.ConditionTrue,
		Reason:             "Registered",
		Message:            fmt.Sprintf("Registered in-cluster bastion id=%s ip=%s", resp.ID, ipv4),
		ObservedGeneration: ws.Generation,
	})
	logger.Info("Registered/heartbeated in-cluster bastion with aquaduct.dev",
		"weftserver", ws.Name, "bastionID", resp.ID, "ip", ipv4, "ipChanged", resp.IPChanged,
		"reconciledDomains", resp.ReconciledDomains)
	return nil
}

// handleInClusterDeletion deregisters the in-cluster bastion on aquaduct.dev
// before removing inClusterBastionFinalizer.
func (r *WeftServerReconciler) handleInClusterDeletion(ctx context.Context, ws *weftv1alpha1.WeftServer) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(ws, inClusterBastionFinalizer) {
		return ctrl.Result{}, nil
	}

	if ws.Status.BastionID != "" && r.BastionAPIClient != nil {
		taas, token, err := r.resolveTaaSForWeftServer(ctx, ws)
		switch {
		case err != nil && (errors.Is(err, errMissingTaaS) || errors.Is(err, errSecretNotFound) || errors.Is(err, errSecretInvalid)):
			logger.Info("AquaductTaaS or credentials already gone during WeftServer deletion; dropping finalizer",
				"weftserver", ws.Name, "bastionID", ws.Status.BastionID, "reason", err.Error())
		case err != nil:
			logger.Error(err, "Transient error resolving AquaductTaaS during WeftServer deletion", "weftserver", ws.Name)
			return ctrl.Result{RequeueAfter: statusRefreshInterval}, nil
		case taas != nil:
			apiCtx := aquaducttaas.WithEndpoint(ctx, taas.Spec.APIEndpoint)
			if err := r.BastionAPIClient.DeleteInClusterBastion(apiCtx, token, ws.Status.BastionID); err != nil {
				logger.Error(err, "Failed to deregister in-cluster bastion on aquaduct.dev",
					"weftserver", ws.Name, "bastionID", ws.Status.BastionID)
				before := ws.Status.DeepCopy()
				meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{
					Type:               conditionBastionRegistered,
					Status:             metav1.ConditionFalse,
					Reason:             "CleanupFailed",
					Message:            fmt.Sprintf("DELETE /bastion/incluster/%s: %s", ws.Status.BastionID, err),
					ObservedGeneration: ws.Generation,
				})
				_ = r.commitStatus(ctx, ws, before)
				return ctrl.Result{RequeueAfter: statusRefreshInterval}, nil
			}
			logger.Info("Deregistered in-cluster bastion on aquaduct.dev",
				"weftserver", ws.Name, "bastionID", ws.Status.BastionID)
		}
	}

	controllerutil.RemoveFinalizer(ws, inClusterBastionFinalizer)
	if err := r.Update(ctx, ws); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}
