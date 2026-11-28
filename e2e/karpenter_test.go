//go:build e2e

// Package e2e runs the provider against a real cluster on CBWS: it scales a
// NodePool up for a pending pod and back down when the pod is gone.
//
// It needs a kubeadm cluster whose nodes are CBWS machines or another
// provider's, kubectl on the PATH, and CBWS credentials (the SDK defaults).
// Only one run may use a cluster at a time: two Karpenters would act on each
// other's NodePools. Settings:
//
//	CBWS_KARPENTER_PROJECT          project of the cluster (required)
//	CBWS_KARPENTER_KUBECONFIG       kubeconfig with cluster-admin (required)
//	CBWS_KARPENTER_IMAGE            node image; {version} becomes the cluster
//	                                version (required)
//	CBWS_KARPENTER_CREATE_METADATA  key=value[,key=value] for CreateMachine
//	CBWS_KARPENTER_STARTUP_TAINTS   key=value:Effect[,...], such as Cilium's
//	                                node.cilium.io/agent-not-ready=true:NoExecute
//	CBWS_KARPENTER_PREFIX           machine name prefix, default random
//	CBWS_KARPENTER_SSH_KEY          optional key for the nodes, to debug
//	CBWS_KARPENTER_CCM_VERSION      CBWS CCM version to run next to the
//	                                provider, default v0.1.0; "none" when the
//	                                cluster runs one already
package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computesdk "go.cbws.cloud/sdk/cbws/compute/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/marlinc/karpenter-provider-cbws/pkg/apis/v1alpha1"
	"github.com/marlinc/karpenter-provider-cbws/pkg/bootstrap"
)

type config struct {
	project, kubeconfig, image, prefix, sshKey, ccmVersion string
	createMetadata                                         map[string]string
	startupTaints                                          []corev1.Taint
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func randomHex(t *testing.T, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func loadConfig(t *testing.T) config {
	c := config{
		project:    strings.TrimPrefix(os.Getenv("CBWS_KARPENTER_PROJECT"), "projects/"),
		kubeconfig: os.Getenv("CBWS_KARPENTER_KUBECONFIG"),
		image:      os.Getenv("CBWS_KARPENTER_IMAGE"),
		prefix:     env("CBWS_KARPENTER_PREFIX", "kpe2e-"+randomHex(t, 3)+"-"),
		sshKey:     os.Getenv("CBWS_KARPENTER_SSH_KEY"),
		ccmVersion: env("CBWS_KARPENTER_CCM_VERSION", "v0.1.0"),
	}
	for k, v := range map[string]string{"CBWS_KARPENTER_PROJECT": c.project, "CBWS_KARPENTER_KUBECONFIG": c.kubeconfig, "CBWS_KARPENTER_IMAGE": c.image} {
		if v == "" {
			t.Skipf("%s is not set", k)
		}
	}
	c.createMetadata = map[string]string{}
	for _, pair := range splitList(os.Getenv("CBWS_KARPENTER_CREATE_METADATA")) {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			t.Fatalf("CBWS_KARPENTER_CREATE_METADATA: %q is not key=value", pair)
		}
		c.createMetadata[strings.ToLower(k)] = v
	}
	for _, s := range splitList(os.Getenv("CBWS_KARPENTER_STARTUP_TAINTS")) {
		kv, effect, ok := strings.Cut(s, ":")
		k, v, _ := strings.Cut(kv, "=")
		if !ok || k == "" {
			t.Fatalf("CBWS_KARPENTER_STARTUP_TAINTS: %q is not key=value:Effect", s)
		}
		c.startupTaints = append(c.startupTaints, corev1.Taint{Key: k, Value: v, Effect: corev1.TaintEffect(effect)})
	}
	return c
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func TestKarpenter(t *testing.T) {
	cfg := loadConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()

	rc, err := clientcmd.BuildConfigFromFlags("", cfg.kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	kube, err := client.New(rc, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	compute, err := computesdk.NewClient(ctx, cfg.project)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimSuffix(cfg.prefix, "-")
	t.Logf("machine prefix %s, NodePool %s", cfg.prefix, name)

	installCRDs(t, cfg.kubeconfig)
	bins := t.TempDir()

	// Registered first, so it runs last: machines the provider leaked.
	t.Cleanup(func() { deleteLeftoverMachines(t, compute, cfg.project, cfg.prefix) })

	if cfg.ccmVersion != "none" {
		ccm := installCCM(t, bins, cfg.ccmVersion)
		ccmConfig := filepath.Join(bins, "ccm.yaml")
		writeFile(t, ccmConfig, fmt.Sprintf("project: %s\ndisableNodeNameFallback: true\n", cfg.project))
		start(t, "ccm", ccm, nil,
			"--kubeconfig="+cfg.kubeconfig, "--cloud-provider=cbws", "--cloud-config="+ccmConfig,
			"--controllers=cloud-node,cloud-node-lifecycle", "--leader-elect=false",
			"--secure-port=0", "--authentication-skip-lookup=true", "-v=2")
	}

	controller := filepath.Join(bins, "controller")
	run(t, "", "go", "build", "-o", controller, "../cmd/controller")
	pricing := filepath.Join(bins, "pricing.json")
	writeFile(t, pricing, `{"default": {"vcpuHour": 0.01, "memGiBHour": 0.005}}`)
	karpLog := start(t, "karpenter", controller, []string{
		"KUBECONFIG=" + cfg.kubeconfig,
		"CBWS_PROJECT=" + cfg.project,
		"CBWS_MACHINE_PREFIX=" + cfg.prefix,
		"CBWS_PRICING_FILE=" + pricing,
		"DISABLE_LEADER_ELECTION=true",
		"METRICS_PORT=" + freePort(t),
		"HEALTH_PROBE_PORT=" + freePort(t),
		"LOG_LEVEL=debug",
	})

	// Registered after the controllers, so it runs before they stop:
	// Karpenter removes its own nodes.
	t.Cleanup(func() { removeTestObjects(t, kube, name) })

	createTestObjects(ctx, t, kube, cfg, name)

	nodeName := waitPodRunning(ctx, t, kube, name)
	ncs := nodeClaims(ctx, t, kube, name)
	if len(ncs) != 1 {
		t.Errorf("NodePool %s has %d NodeClaims for one pod, want 1", name, len(ncs))
	}
	checkNode(ctx, t, kube, cfg, nodeName)
	waitTokensGone(ctx, t, kube, ncs)

	if err := kube.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}); err != nil {
		t.Fatal(err)
	}
	waitScaledDown(ctx, t, kube, compute, cfg, name)

	if n := strings.Count(readFile(t, karpLog), `"level":"ERROR"`); n > 0 {
		t.Errorf("the controller logged %d errors", n)
	}
}

func createTestObjects(ctx context.Context, t *testing.T, kube client.Client, cfg config, name string) {
	t.Helper()
	nc := &v1alpha1.CBWSNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.CBWSNodeClassSpec{
			Image:          cfg.image,
			CreateMetadata: cfg.createMetadata,
		},
	}
	if cfg.sshKey != "" {
		nc.Spec.SSHKeys = []string{cfg.sshKey}
	}
	taint := corev1.Taint{Key: "karpenter-cbws-e2e", Value: name, Effect: corev1.TaintEffectNoSchedule}
	np := &karpv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: karpv1.NodePoolSpec{
			Template: karpv1.NodeClaimTemplate{
				Spec: karpv1.NodeClaimTemplateSpec{
					NodeClassRef:  &karpv1.NodeClassReference{Group: v1alpha1.Group, Kind: "CBWSNodeClass", Name: name},
					Taints:        []corev1.Taint{taint},
					StartupTaints: cfg.startupTaints,
					Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{
						Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"g4.2", "g4.4"},
					}},
					ExpireAfter: karpv1.MustParseNillableDuration("2h"),
				},
			},
			Limits: karpv1.Limits{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi")},
			Disruption: karpv1.Disruption{
				ConsolidationPolicy: karpv1.ConsolidationPolicyWhenEmptyOrUnderutilized,
				ConsolidateAfter:    karpv1.MustParseNillableDuration("1m"),
			},
		},
	}
	replicas := int32(1)
	labels := map[string]string{"app": name}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{karpv1.NodePoolLabelKey: name},
					Tolerations:  []corev1.Toleration{{Key: taint.Key, Operator: corev1.TolerationOpEqual, Value: taint.Value, Effect: taint.Effect}},
					Containers: []corev1.Container{{
						Name:  "pause",
						Image: "registry.k8s.io/pause:3.10",
						Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi"),
						}},
					}},
				},
			},
		},
	}
	for _, obj := range []client.Object{nc, np, dep} {
		if err := kube.Create(ctx, obj); err != nil {
			t.Fatalf("creating %T %s: %v", obj, obj.GetName(), err)
		}
	}
	t.Logf("created CBWSNodeClass, NodePool and Deployment %s", name)
}

func nodeClaims(ctx context.Context, t *testing.T, kube client.Client, nodePool string) []karpv1.NodeClaim {
	t.Helper()
	list := &karpv1.NodeClaimList{}
	if err := kube.List(ctx, list, client.MatchingLabels{karpv1.NodePoolLabelKey: nodePool}); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

// waitPodRunning waits until the test pod runs, and returns its node.
func waitPodRunning(ctx context.Context, t *testing.T, kube client.Client, name string) string {
	t.Helper()
	p := newProgress(t, "waiting for the test pod")
	return waitFor(ctx, t, 20*time.Minute, func() (string, string) {
		pods := &corev1.PodList{}
		if err := kube.List(ctx, pods, client.InNamespace("default"), client.MatchingLabels{"app": name}); err != nil {
			return "", err.Error()
		}
		var states []string
		for _, pod := range pods.Items {
			if pod.Status.Phase == corev1.PodRunning && pod.Spec.NodeName != "" {
				t.Logf("pod %s runs on %s after %s", pod.Name, pod.Spec.NodeName, p.elapsed())
				return pod.Spec.NodeName, ""
			}
			states = append(states, fmt.Sprintf("%s %s", pod.Name, pod.Status.Phase))
		}
		var ncStates []string
		for _, nc := range nodeClaims(ctx, t, kube, name) {
			var conds []string
			for _, c := range nc.Status.Conditions {
				if c.Status == metav1.ConditionTrue {
					conds = append(conds, c.Type)
				}
			}
			ncStates = append(ncStates, nc.Name+"["+strings.Join(conds, ",")+"]")
		}
		msg := fmt.Sprintf("pods %v, nodeclaims %v", states, ncStates)
		p.state(msg)
		return "", msg
	})
}

func checkNode(ctx context.Context, t *testing.T, kube client.Client, cfg config, nodeName string) {
	t.Helper()
	n := &corev1.Node{}
	if err := kube.Get(ctx, client.ObjectKey{Name: nodeName}, n); err != nil {
		t.Fatal(err)
	}
	want := "cbws://" + cfg.project + "/" + cfg.prefix
	if !strings.HasPrefix(n.Spec.ProviderID, want) {
		t.Errorf("node %s provider ID %q, want prefix %q", nodeName, n.Spec.ProviderID, want)
	}
	for _, k := range []string{corev1.LabelInstanceTypeStable, corev1.LabelTopologyZone, corev1.LabelTopologyRegion} {
		if n.Labels[k] == "" {
			t.Errorf("node %s has no label %s", nodeName, k)
		}
	}
	for _, taint := range n.Spec.Taints {
		if taint.Key == karpv1.UnregisteredTaintKey || taint.Key == "node.cloudprovider.kubernetes.io/uninitialized" {
			t.Errorf("node %s still has taint %s", nodeName, taint.Key)
		}
	}
}

func waitTokensGone(ctx context.Context, t *testing.T, kube client.Client, ncs []karpv1.NodeClaim) {
	t.Helper()
	for _, nc := range ncs {
		waitFor(ctx, t, 3*time.Minute, func() (struct{}, string) {
			list := &corev1.SecretList{}
			if err := kube.List(ctx, list, client.InNamespace("kube-system"), client.MatchingLabels{bootstrap.LabelNodeClaim: nc.Name}); err != nil {
				return struct{}{}, err.Error()
			}
			if len(list.Items) > 0 {
				return struct{}{}, fmt.Sprintf("%d bootstrap tokens left for %s", len(list.Items), nc.Name)
			}
			return struct{}{}, ""
		})
	}
	t.Log("no bootstrap tokens left after registration")
}

func waitScaledDown(ctx context.Context, t *testing.T, kube client.Client, compute *computesdk.Client, cfg config, name string) {
	t.Helper()
	p := newProgress(t, "waiting for scale down")
	waitFor(ctx, t, 15*time.Minute, func() (struct{}, string) {
		ncs := nodeClaims(ctx, t, kube, name)
		machines, err := prefixedMachines(ctx, compute, cfg.project, cfg.prefix)
		if err != nil {
			return struct{}{}, err.Error()
		}
		if len(ncs) == 0 && len(machines) == 0 {
			t.Logf("scaled down after %s: no NodeClaims, no machines", p.elapsed())
			return struct{}{}, ""
		}
		msg := fmt.Sprintf("%d NodeClaims, machines %v", len(ncs), machines)
		p.state(msg)
		return struct{}{}, msg
	})
}

// waitFor calls check every 10s until it reports no problem.
func waitFor[T any](ctx context.Context, t *testing.T, timeout time.Duration, check func() (T, string)) T {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		v, problem := check()
		if problem == "" {
			return v
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out after %s: %s", timeout, problem)
		case <-time.After(10 * time.Second):
		}
	}
}

func installCRDs(t *testing.T, kubeconfig string) {
	t.Helper()
	dir := strings.TrimSpace(run(t, "", "go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/karpenter"))
	for _, f := range []string{
		filepath.Join(dir, "pkg/apis/crds/karpenter.sh_nodepools.yaml"),
		filepath.Join(dir, "pkg/apis/crds/karpenter.sh_nodeclaims.yaml"),
		filepath.Join(dir, "pkg/apis/crds/karpenter.sh_nodeoverlays.yaml"),
		"../charts/karpenter-provider-cbws/crds/karpenter.cbws.cloud_cbwsnodeclasses.yaml",
	} {
		run(t, "", "kubectl", "--kubeconfig", kubeconfig, "apply", "--server-side", "--force-conflicts", "-f", f)
	}
}

func installCCM(t *testing.T, dir, version string) string {
	t.Helper()
	cmd := exec.Command("go", "install", "github.com/marlinc/cbws-cloud-controller-manager/cmd/cbws-cloud-controller-manager@"+version)
	// Straight from GitHub, so the run does not depend on the Go module proxy
	// and checksum database having the version yet.
	cmd.Env = append(os.Environ(), "GOBIN="+dir, "GOFLAGS=-mod=mod", "GOPRIVATE=github.com/marlinc/cbws-cloud-controller-manager")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("installing the CBWS CCM %s: %v\n%s", version, err, out)
	}
	return filepath.Join(dir, "cbws-cloud-controller-manager")
}

// start runs a command until the test ends and returns its log path. The
// log is printed when the test fails.
func start(t *testing.T, name, bin string, env []string, args ...string) string {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), name+".log")
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", name, err)
	}
	t.Logf("%s running, pid %d", name, cmd.Process.Pid)
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		f.Close()
		if t.Failed() {
			lines := strings.Split(readFile(t, logPath), "\n")
			if len(lines) > 150 {
				lines = lines[len(lines)-150:]
			}
			t.Logf("%s log (last %d lines):\n%s", name, len(lines), strings.Join(lines, "\n"))
		}
	})
	return logPath
}

func removeTestObjects(t *testing.T, kube client.Client, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	_ = kube.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}})
	_ = kube.Delete(ctx, &karpv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: name}})
	for {
		if len(nodeClaims(ctx, t, kube, name)) == 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Errorf("NodeClaims of %s still exist after cleanup", name)
			return
		case <-time.After(10 * time.Second):
		}
	}
	_ = kube.Delete(ctx, &v1alpha1.CBWSNodeClass{ObjectMeta: metav1.ObjectMeta{Name: name}})
}

func prefixedMachines(ctx context.Context, compute *computesdk.Client, project, prefix string) ([]string, error) {
	var names []string
	token := ""
	for {
		resp, err := compute.UnderlyingClient().ListMachines(ctx, listMachines(project, token))
		if err != nil {
			return nil, err
		}
		for _, m := range resp.GetMachines() {
			id := m.GetName()[strings.LastIndex(m.GetName(), "/")+1:]
			if strings.HasPrefix(id, prefix) {
				names = append(names, m.GetName())
			}
		}
		if token = resp.GetNextPageToken(); token == "" {
			return names, nil
		}
	}
}

func deleteLeftoverMachines(t *testing.T, compute *computesdk.Client, project, prefix string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	names, err := prefixedMachines(ctx, compute, project, prefix)
	if err != nil {
		t.Errorf("listing leftover machines: %v", err)
		return
	}
	for _, n := range names {
		t.Errorf("machine %s was left behind, deleting it", n)
		if _, err := compute.UnderlyingClient().DeleteMachine(ctx, deleteMachine(n)); err != nil {
			t.Errorf("deleting %s, delete it by hand: %v", n, err)
		}
	}
}

func run(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
}

func writeFile(t *testing.T, path, content string) {
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// progress logs a waiting loop's state when it changes, and otherwise every
// 30s, so a slow step shows in the log instead of looking like a hang.
type progress struct {
	t           *testing.T
	what        string
	start, last time.Time
	lastMsg     string
}

func newProgress(t *testing.T, what string) *progress {
	return &progress{t: t, what: what, start: time.Now()}
}

func (p *progress) elapsed() time.Duration { return time.Since(p.start).Round(time.Second) }

func (p *progress) state(msg string) {
	if msg == p.lastMsg && time.Since(p.last) < 30*time.Second {
		return
	}
	p.last, p.lastMsg = time.Now(), msg
	p.t.Logf("%s (%s): %s", p.what, p.elapsed(), msg)
}
