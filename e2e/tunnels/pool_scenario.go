// pool_scenario.go — the "pool" scenario: the operator runs with
// TUNNEL_POOL_REPLICAS=2, so the tunnels to a weft server that advertises
// the "replica" feature are carried by one two-replica `weft tunnel
// --config` Deployment instead of a Deployment per tunnel. The scenario
// kills pool pods while traffic flows and checks the traffic keeps
// flowing.
//
// The VM has one node, so both replicas share it; the topology spread that
// puts them on two nodes in a real cluster is covered by the controller's
// envtest, not here.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"sync"
	"syscall"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	weftv1alpha1 "aquaduct.dev/weft-operator/api/v1alpha1"
	"aquaduct.dev/weft-operator/e2e/e2ekit"
)

const (
	poolDeployment = "weft-tunnels-main"
	poolTCPTunnel  = "pool-tcp"
	poolHTTPTunnel = "pool-http"
	poolContainer  = "tunnels"
)

type poolScenario struct {
	*tunnelsScenario
}

func poolSteps(k *e2ekit.Kit) []e2ekit.Step {
	s := &poolScenario{&tunnelsScenario{k: k}}
	k.Diagnostics = s.diagnostics
	return []e2ekit.Step{
		{ID: "op.install", Label: "operator installed from the chart with tunnelPool.replicas=2", Fn: s.install},
		{ID: "server.internal", Label: "WeftServer on :9092 is Available", Fn: s.mainServer},
		{ID: "backend.echo", Label: "echo backend (HTTP, TCP, UDP) running", Fn: s.echoBackend},
		{ID: "pool.tunnels", Label: "a TCP and an HTTP WeftTunnel to the server go Available", Fn: s.poolTunnels},
		{ID: "pool.workloads", Label: "the server's tunnels run in one two-replica pool Deployment with a config Secret and a PDB; no per-tunnel Deployments", Fn: s.poolWorkloads},
		{ID: "pool.data", Label: "TCP and HTTP traffic flows through the pooled tunnels", Fn: s.poolData},
		{ID: "pool.pod-delete", Label: "deleting a pool pod while traffic flows loses no requests", Fn: s.podDelete},
		{ID: "pool.sigkill", Label: "SIGKILL of a pool replica while traffic flows: the server fails over to the other replica", Fn: s.sigkill},
		{ID: "pool.config-reload", Label: "deleting a WeftTunnel removes it from the running pool without restarting the pods; the other tunnel keeps serving", Fn: s.configReload},
	}
}

func (s *poolScenario) poolTunnels(ctx context.Context) error {
	for _, t := range []*weftv1alpha1.WeftTunnel{
		weftTunnel(gwNS, poolTCPTunnel, "tcp://echo."+gwNS+".svc:9000", fmt.Sprintf("tcp://:%d", tcpPort)),
		weftTunnel(gwNS, poolHTTPTunnel, "http://echo."+gwNS+".svc:80", "http://"+appHost+"/"),
	} {
		if err := s.k.C.Create(ctx, t); err != nil {
			return err
		}
	}
	for _, name := range []string{poolTCPTunnel, poolHTTPTunnel} {
		if err := e2ekit.WaitFor(ctx, 3*time.Minute, name+" Available", tunnelAvailable(s.k, gwNS, name, "True")); err != nil {
			return err
		}
	}
	return nil
}

// poolReady is a WaitFor check for the pool Deployment having want ready,
// updated replicas and nothing else.
func (s *poolScenario) poolReady(want int32) func() (bool, string, error) {
	return func() (bool, string, error) {
		d := &appsv1.Deployment{}
		err := s.k.C.Get(context.Background(), types.NamespacedName{Namespace: e2ekit.OperatorNS, Name: poolDeployment}, d)
		if apierrors.IsNotFound(err) {
			return false, "absent", nil
		}
		if err != nil {
			return false, "", err
		}
		st := d.Status
		state := fmt.Sprintf("replicas=%d ready=%d updated=%d available=%d", st.Replicas, st.ReadyReplicas, st.UpdatedReplicas, st.AvailableReplicas)
		return st.Replicas == want && st.ReadyReplicas == want && st.AvailableReplicas == want, state, nil
	}
}

func (s *poolScenario) poolPods(ctx context.Context) ([]corev1.Pod, error) {
	l := &corev1.PodList{}
	if err := s.k.C.List(ctx, l, client.InNamespace(e2ekit.OperatorNS), client.MatchingLabels{"app": "weft-tunnel-pool"}); err != nil {
		return nil, err
	}
	var pods []corev1.Pod
	for _, p := range l.Items {
		if p.DeletionTimestamp == nil {
			pods = append(pods, p)
		}
	}
	return pods, nil
}

// replicasServing is a WaitFor check for every running pool pod reporting,
// on its /status, exactly the tunnels want, each registered with the server.
// A pool can be 2/2 ready before a replica has a new tunnel (it is ready once
// each tunnel it knows has been tried), so disruption steps wait for this.
func (s *poolScenario) replicasServing(want ...string) func() (bool, string, error) {
	slices.Sort(want)
	return func() (bool, string, error) {
		ctx := context.Background()
		pods, err := s.poolPods(ctx)
		if err != nil {
			return false, "", err
		}
		if len(pods) != 2 {
			return false, fmt.Sprintf("%d pool pods", len(pods)), nil
		}
		var states []string
		ok := true
		for _, p := range pods {
			if p.Status.PodIP == "" {
				return false, p.Name + " has no IP", nil
			}
			var st struct {
				Tunnels []struct {
					Name       string `json:"name"`
					Registered bool   `json:"registered"`
				} `json:"tunnels"`
			}
			resp, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + net.JoinHostPort(p.Status.PodIP, "8080") + "/status")
			if err != nil {
				return false, err.Error(), nil
			}
			err = json.NewDecoder(resp.Body).Decode(&st)
			resp.Body.Close()
			if err != nil {
				return false, p.Name + " /status: " + err.Error(), nil
			}
			var registered []string
			for _, t := range st.Tunnels {
				if t.Registered {
					registered = append(registered, t.Name)
				}
			}
			slices.Sort(registered)
			if !slices.Equal(registered, want) || len(st.Tunnels) != len(want) {
				ok = false
			}
			states = append(states, fmt.Sprintf("%s: %d tunnels, registered %v", p.Name, len(st.Tunnels), registered))
		}
		return ok, fmt.Sprintf("%v", states), nil
	}
}

// poolConfigNames returns the tunnel names in the pool's config Secret.
func (s *poolScenario) poolConfigNames(ctx context.Context) ([]string, error) {
	sec := &corev1.Secret{}
	if err := s.k.C.Get(ctx, types.NamespacedName{Namespace: e2ekit.OperatorNS, Name: poolDeployment}, sec); err != nil {
		return nil, err
	}
	var cfg struct {
		Tunnels []struct {
			Name    string `json:"name"`
			Replica bool   `json:"replica"`
		} `json:"tunnels"`
	}
	if err := json.Unmarshal(sec.Data["tunnels.json"], &cfg); err != nil {
		return nil, fmt.Errorf("config secret: %w", err)
	}
	var names []string
	for _, t := range cfg.Tunnels {
		if !t.Replica {
			return nil, fmt.Errorf("config tunnel %s is not a replica", t.Name)
		}
		names = append(names, t.Name)
	}
	slices.Sort(names)
	return names, nil
}

func (s *poolScenario) poolWorkloads(ctx context.Context) error {
	if err := e2ekit.WaitFor(ctx, 3*time.Minute, "pool 2/2 ready", s.poolReady(2)); err != nil {
		return err
	}
	d := &appsv1.Deployment{}
	if err := s.k.C.Get(ctx, types.NamespacedName{Namespace: e2ekit.OperatorNS, Name: poolDeployment}, d); err != nil {
		return err
	}
	c := d.Spec.Template.Spec.Containers[0]
	if c.Image != weftImage || !slices.Contains(c.Args, "--config=/etc/weft/tunnels.json") {
		return fmt.Errorf("pool container image=%s args=%v", c.Image, c.Args)
	}
	if len(d.Spec.Template.Spec.TopologySpreadConstraints) == 0 {
		return fmt.Errorf("pool has no topology spread constraint")
	}
	if d.Annotations["weft.aquaduct.dev/pool-serving"] == "" {
		return fmt.Errorf("pool not marked serving: annotations %v", d.Annotations)
	}
	names, err := s.poolConfigNames(ctx)
	if err != nil {
		return err
	}
	if want := []string{poolHTTPTunnel, poolTCPTunnel}; !slices.Equal(names, want) {
		return fmt.Errorf("pool config tunnels %v, want %v", names, want)
	}
	if err := e2ekit.WaitFor(ctx, 3*time.Minute, "both replicas serve both tunnels", s.replicasServing(poolHTTPTunnel, poolTCPTunnel)); err != nil {
		return err
	}
	pdb := &policyv1.PodDisruptionBudget{}
	if err := s.k.C.Get(ctx, types.NamespacedName{Namespace: e2ekit.OperatorNS, Name: poolDeployment}, pdb); err != nil {
		return fmt.Errorf("pool PDB: %w", err)
	}
	if pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.IntValue() != 1 {
		return fmt.Errorf("pool PDB minAvailable %v, want 1", pdb.Spec.MinAvailable)
	}
	// The pool carries the tunnels: no per-tunnel Deployments, now or
	// after the operator has had time to make any.
	return e2ekit.Holds(ctx, 15*time.Second, "no per-tunnel Deployments", func() (bool, string, error) {
		for _, t := range []string{poolTCPTunnel, poolHTTPTunnel} {
			deps, err := tunnelDeployments(ctx, s.k, gwNS, t)
			if err != nil {
				return false, "", err
			}
			if len(deps) > 0 {
				return false, fmt.Sprintf("%s has Deployments %v", t, deps), nil
			}
		}
		return true, "none", nil
	})
}

// probeTCP and probeHTTP each make one fresh connection through a pooled
// tunnel.
func (s *poolScenario) probeTCP(ctx context.Context) error {
	return tcpEcho(ctx, s.at(tcpPort), 4096)
}

func (s *poolScenario) probeHTTP(ctx context.Context) error {
	code, r, err := httpVia(ctx, s.at(80), appHost, "/pool", nil)
	if err != nil {
		return err
	}
	if code != 200 || r == nil {
		return fmt.Errorf("status %d echo=%v", code, r != nil)
	}
	return nil
}

func (s *poolScenario) poolData(ctx context.Context) error {
	if err := e2ekit.WaitFor(ctx, 2*time.Minute, "TCP echo via pool", func() (bool, string, error) {
		if err := s.probeTCP(ctx); err != nil {
			return false, err.Error(), nil
		}
		return true, "echoed", nil
	}); err != nil {
		return err
	}
	return e2ekit.WaitFor(ctx, 2*time.Minute, "HTTP via pool", func() (bool, string, error) {
		if err := s.probeHTTP(ctx); err != nil {
			return false, err.Error(), nil
		}
		return true, "200", nil
	})
}

// probeRecord is one probe made during a disruption.
type probeRecord struct {
	kind string
	at   time.Time
	took time.Duration
	err  error
}

// underTraffic runs TCP and HTTP probes back to back while disrupt runs,
// then for settle more, and returns every probe made.
func (s *poolScenario) underTraffic(ctx context.Context, settle time.Duration, disrupt func() error) ([]probeRecord, error) {
	stop := make(chan struct{})
	var mu sync.Mutex
	var records []probeRecord
	var wg sync.WaitGroup
	for kind, probe := range map[string]func(context.Context) error{"tcp": s.probeTCP, "http": s.probeHTTP} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				start := time.Now()
				err := probe(ctx)
				mu.Lock()
				records = append(records, probeRecord{kind: kind, at: start, took: time.Since(start), err: err})
				mu.Unlock()
				time.Sleep(100 * time.Millisecond)
			}
		}()
	}
	// Some clean traffic first, so a broken baseline is not blamed on the
	// disruption.
	time.Sleep(3 * time.Second)
	err := disrupt()
	if err == nil {
		time.Sleep(settle)
	}
	close(stop)
	wg.Wait()
	return records, err
}

// judge fails when more than maxFailed probes failed, or any probe started
// after cleanAfter failed. It logs every failure and the slowest probe.
func judge(records []probeRecord, maxFailed int, cleanAfter time.Time) error {
	var failed, late int
	var slowest probeRecord
	for _, r := range records {
		if r.took > slowest.took {
			slowest = r
		}
		if r.err == nil {
			continue
		}
		failed++
		log.Printf("probe %s at %s failed after %s: %v", r.kind, r.at.Format("15:04:05.000"), r.took, r.err)
		if r.at.After(cleanAfter) {
			late++
		}
	}
	log.Printf("%d probes, %d failed, slowest %s %s at %s", len(records), failed, slowest.kind, slowest.took, slowest.at.Format("15:04:05.000"))
	if len(records) < 20 {
		return fmt.Errorf("only %d probes ran", len(records))
	}
	if failed > maxFailed {
		return fmt.Errorf("%d of %d probes failed, at most %d allowed", failed, len(records), maxFailed)
	}
	if late > 0 {
		return fmt.Errorf("%d probes failed after %s", late, cleanAfter.Format("15:04:05.000"))
	}
	return nil
}

// podDelete deletes one pool pod the ordinary way: its `weft tunnel`
// deregisters from the server on SIGTERM, so new connections go to the
// other replica at once. A probe in flight on the leaving replica may
// break; nothing after that may.
func (s *poolScenario) podDelete(ctx context.Context) error {
	pods, err := s.poolPods(ctx)
	if err != nil {
		return err
	}
	if len(pods) != 2 {
		return fmt.Errorf("%d pool pods, want 2", len(pods))
	}
	var deletedAt time.Time
	records, err := s.underTraffic(ctx, 20*time.Second, func() error {
		log.Printf("deleting pool pod %s", pods[0].Name)
		deletedAt = time.Now()
		return s.k.C.Delete(ctx, &pods[0])
	})
	if err != nil {
		return err
	}
	if err := judge(records, 2, deletedAt.Add(5*time.Second)); err != nil {
		return err
	}
	if err := e2ekit.WaitFor(ctx, 3*time.Minute, "pool back to 2/2", s.poolReady(2)); err != nil {
		return err
	}
	return e2ekit.WaitFor(ctx, 2*time.Minute, "both replicas serve both tunnels", s.replicasServing(poolHTTPTunnel, poolTCPTunnel))
}

// sigkill kills one replica's weft process outright: no deregistration.
// The server notices the replica's WireGuard peer go silent (4s) and sends
// new connections to the other replica; until then a dial to the dead one
// times out and is retried on the live one, so probes slow down but do
// not fail.
func (s *poolScenario) sigkill(ctx context.Context) error {
	pid, err := e2ekit.ContainerPID(ctx, poolContainer)
	if err != nil {
		return err
	}
	var killedAt time.Time
	records, err := s.underTraffic(ctx, 25*time.Second, func() error {
		log.Printf("SIGKILL pool container pid %d", pid)
		killedAt = time.Now()
		return syscall.Kill(pid, syscall.SIGKILL)
	})
	if err != nil {
		return err
	}
	if err := judge(records, 2, killedAt.Add(10*time.Second)); err != nil {
		return err
	}
	if err := e2ekit.WaitFor(ctx, 3*time.Minute, "pool back to 2/2", s.poolReady(2)); err != nil {
		return err
	}
	return e2ekit.WaitFor(ctx, 2*time.Minute, "both replicas serve both tunnels", s.replicasServing(poolHTTPTunnel, poolTCPTunnel))
}

// configReload deletes the HTTP tunnel: the operator rewrites the config
// Secret, both replicas pick it up within seconds and without a restart,
// the HTTP route goes away and the TCP tunnel keeps serving.
func (s *poolScenario) configReload(ctx context.Context) error {
	before, err := s.poolPods(ctx)
	if err != nil {
		return err
	}
	uids := map[types.UID]int32{}
	for _, p := range before {
		uids[p.UID] = restarts(&p)
	}
	t := &weftv1alpha1.WeftTunnel{}
	if err := s.k.C.Get(ctx, types.NamespacedName{Namespace: gwNS, Name: poolHTTPTunnel}, t); err != nil {
		return err
	}
	if err := s.k.C.Delete(ctx, t); err != nil {
		return err
	}
	if err := e2ekit.WaitFor(ctx, time.Minute, "config without "+poolHTTPTunnel, func() (bool, string, error) {
		names, err := s.poolConfigNames(ctx)
		if err != nil {
			return false, err.Error(), nil
		}
		return slices.Equal(names, []string{poolTCPTunnel}), fmt.Sprintf("%v", names), nil
	}); err != nil {
		return err
	}
	// The operator stamps the config hash on the pods, so the kubelet
	// refreshes the Secret volume at once rather than within its sync
	// period (a minute or more); the runner's 5s poll then applies it.
	if err := e2ekit.WaitFor(ctx, 45*time.Second, "both replicas drop "+poolHTTPTunnel, s.replicasServing(poolTCPTunnel)); err != nil {
		return err
	}
	if err := e2ekit.WaitFor(ctx, 30*time.Second, appHost+" no longer routed", func() (bool, string, error) {
		code, r, err := httpVia(ctx, s.at(80), appHost, "/pool", nil)
		if err != nil {
			return false, err.Error(), nil
		}
		return r == nil && code != 200, fmt.Sprintf("status %d echo=%v", code, r != nil), nil
	}); err != nil {
		return err
	}
	if err := s.probeTCP(ctx); err != nil {
		return fmt.Errorf("TCP after reload: %w", err)
	}
	after, err := s.poolPods(ctx)
	if err != nil {
		return err
	}
	for _, p := range after {
		r, ok := uids[p.UID]
		if !ok || restarts(&p) != r {
			return fmt.Errorf("pool pod %s replaced or restarted by a config change", p.Name)
		}
	}
	return nil
}

func restarts(p *corev1.Pod) int32 {
	var n int32
	for _, c := range p.Status.ContainerStatuses {
		n += c.RestartCount
	}
	return n
}
