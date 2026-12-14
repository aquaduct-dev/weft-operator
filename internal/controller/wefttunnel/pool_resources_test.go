/*
pool_resources_test.go checks the pure parts of tunnel pools: the config file
rendered for a server, short pool names, Service host qualification and which
tunnels target which servers.
*/
package wefttunnel

import (
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
)

func tunnel(ns, name, src, dst string, targets ...string) weftv1alpha1.WeftTunnel {
	return weftv1alpha1.WeftTunnel{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       weftv1alpha1.WeftTunnelSpec{SrcURL: src, DstURL: dst, TargetServers: targets},
	}
}

func TestQualifySrcURL(t *testing.T) {
	cases := map[string]string{
		"http://web:80":                 "http://web.apps.svc:80",
		"http://web":                    "http://web.apps.svc",
		"http://web.other.svc:80":       "http://web.other.svc:80",
		"tcp://10.0.0.1:22":             "tcp://10.0.0.1:22",
		"http://localhost:8080":         "http://localhost:8080",
		"http://web:80/#X-Forwarded=on": "http://web.apps.svc:80/#X-Forwarded=on",
	}
	for in, want := range cases {
		if got := qualifySrcURL(in, "apps"); got != want {
			t.Errorf("qualifySrcURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPoolNameStaysShort(t *testing.T) {
	if got := PoolName("lab0"); got != "weft-tunnels-lab0" {
		t.Fatalf("PoolName = %q", got)
	}
	long := PoolName(strings.Repeat("x", 80))
	if len(long) > 52 || long == PoolName(strings.Repeat("x", 81)) {
		t.Fatalf("long names must shorten to unique names of at most 52 chars: %q", long)
	}
}

func TestPoolConfig(t *testing.T) {
	srv := &weftv1alpha1.WeftServer{
		ObjectMeta: metav1.ObjectMeta{Namespace: "weft-system", Name: "lab0"},
		Spec:       weftv1alpha1.WeftServerSpec{ConnectionString: "weft://s@1.2.3.4:9092"},
	}
	b, skipped, err := poolConfig(srv, []weftv1alpha1.WeftTunnel{
		tunnel("b", "web", "http://web:80", "https://web.example"),
		tunnel("a", "web", "http://web:80", "https://other.example"),
		tunnel("a", "api", "http://api.a.svc:8080", "https://api.example"),
		tunnel("a", "broken", "", "https://x.example"),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Tunnels []poolTunnel `json:"tunnels"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Tunnels) != 2 || len(skipped) != 2 {
		t.Fatalf("tunnels %+v skipped %v", cfg.Tunnels, skipped)
	}
	// Sorted by name, then namespace: a/web wins the name over b/web.
	if cfg.Tunnels[0].Name != "api" || cfg.Tunnels[1].Local != "http://web.a.svc:80" {
		t.Fatalf("tunnels = %+v", cfg.Tunnels)
	}
	for _, tn := range cfg.Tunnels {
		if !tn.Replica || tn.Server != "weft://s@1.2.3.4:9092" {
			t.Fatalf("tunnel %+v must be a replica of the server", tn)
		}
	}
}

func TestTunnelTargetsServer(t *testing.T) {
	sys := &weftv1alpha1.WeftServer{ObjectMeta: metav1.ObjectMeta{Namespace: "weft-system", Name: "lab0"}}
	local := &weftv1alpha1.WeftServer{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "edge"}}
	all := tunnel("apps", "t", "http://a", "https://b")
	pinned := tunnel("apps", "t", "http://a", "https://b", "edge")
	other := tunnel("else", "t", "http://a", "https://b")
	if !tunnelTargetsServer(&all, sys) || !tunnelTargetsServer(&all, local) {
		t.Fatal("an untargeted tunnel uses weft-system and same-namespace servers")
	}
	if tunnelTargetsServer(&pinned, sys) || !tunnelTargetsServer(&pinned, local) {
		t.Fatal("a targeted tunnel uses only the named server")
	}
	if tunnelTargetsServer(&other, local) {
		t.Fatal("a tunnel does not use another namespace's server")
	}
}
