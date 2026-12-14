package weftserver

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
)

func TestServerAffinity(t *testing.T) {
	exprs := func(ws *weftv1alpha1.WeftServer) []corev1.NodeSelectorRequirement {
		terms := serverAffinity(ws).NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		if len(terms) != 1 {
			t.Fatalf("%d node selector terms, want 1 (terms are ORed)", len(terms))
		}
		return terms[0].MatchExpressions
	}

	plain := exprs(&weftv1alpha1.WeftServer{})
	if len(plain) != 1 || plain[0].Key != "node.kubernetes.io/role" || plain[0].Operator != corev1.NodeSelectorOpNotIn {
		t.Fatalf("plain server: %+v, want only the autoscaler-node exclusion", plain)
	}

	node := exprs(&weftv1alpha1.WeftServer{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{NodeLabel: "pool-1"}}})
	if len(node) != 2 {
		t.Fatalf("node server: %+v, want the exclusion and a hostname pin", node)
	}
	pin := node[1]
	if pin.Key != corev1.LabelHostname || pin.Operator != corev1.NodeSelectorOpIn || len(pin.Values) != 1 || pin.Values[0] != "pool-1" {
		t.Fatalf("node server pin: %+v, want kubernetes.io/hostname In [pool-1]", pin)
	}
}
