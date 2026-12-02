// Package chart checks that the Helm chart renders the same objects as the kustomize manifests.
package chart

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const (
	repoRoot = "../.."
	chartDir = repoRoot + "/charts/tcloud-public-csi"
	// The kustomize health monitor ClusterRole is shared by all backends; the chart names it
	// per backend so that several releases do not own the same object.
	healthMonitorRole = "tcloud-public-csi-external-health-monitor-role"
)

var clusterScoped = map[string]bool{
	"ClusterRole":         true,
	"ClusterRoleBinding":  true,
	"CSIDriver":           true,
	"StorageClass":        true,
	"VolumeSnapshotClass": true,
}

type variant struct {
	backend       string
	cce           bool
	healthMonitor bool
}

func (v variant) name() string {
	n := v.backend
	if v.cce {
		n += "-cce"
	}
	if v.healthMonitor {
		n += "-health-monitor"
	}
	return n
}

func (v variant) namespace() string {
	if v.backend == "evs" {
		return "tcloud-public-csi-system"
	}
	return "tcloud-public-csi-" + v.backend
}

func (v variant) suffix() string {
	if v.backend == "evs" {
		return ""
	}
	return "-" + v.backend
}

func TestChartMatchesKustomize(t *testing.T) {
	requireTool(t, "helm")
	requireTool(t, "kubectl")

	var variants []variant
	for _, b := range []string{"evs", "sfsturbo", "gpsfs", "obs"} {
		variants = append(variants, variant{backend: b}, variant{backend: b, cce: true})
		// EVS does not report volume health.
		if b != "evs" {
			variants = append(variants, variant{backend: b, healthMonitor: true})
		}
	}
	for _, v := range variants {
		t.Run(v.name(), func(t *testing.T) {
			want := normalize(t, kustomize(t, v), v.healthMonitor, v.suffix())
			got := normalize(t, helmTemplate(t, v), false, "")
			compare(t, want, got)
		})
	}
}

func requireTool(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is required in CI: %v", name, err)
		}
		t.Skipf("%s not found: %v", name, err)
	}
}

func kustomize(t *testing.T, v variant) []byte {
	t.Helper()
	dir := filepath.Join(repoRoot, "deploy/kubernetes", v.backend)
	if v.cce {
		dir = filepath.Join(repoRoot, "deploy/kubernetes/cce", v.backend)
	}
	if !v.healthMonitor {
		return run(t, "kubectl", "kustomize", dir)
	}
	// kustomize accepts only relative paths to other kustomizations, so the overlay is created
	// inside the repository.
	overlay, err := os.MkdirTemp(".", "kustomize-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(overlay) })
	k := fmt.Sprintf("resources:\n  - %s\ncomponents:\n  - %s\n", filepath.Join("..", dir), filepath.Join("..", repoRoot, "deploy/kubernetes/components/health-monitor"))
	if err := os.WriteFile(filepath.Join(overlay, "kustomization.yaml"), []byte(k), 0o600); err != nil {
		t.Fatal(err)
	}
	return run(t, "kubectl", "kustomize", overlay)
}

func helmTemplate(t *testing.T, v variant) []byte {
	t.Helper()
	args := []string{"template", "parity", chartDir, "--namespace", v.namespace(), "--set", "backend=" + v.backend}
	if v.cce {
		args = append(args, "--set", "cce=true")
	}
	if v.healthMonitor {
		args = append(args, "--set", "healthMonitor.enabled=true")
	}
	return run(t, "helm", args...)
}

func run(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, stderr.String())
	}
	return stdout.Bytes()
}

// normalize decodes the objects and removes what differs only in form: the Namespace object,
// namespaces of cluster-scoped objects, Helm labels, empty fields and the order of named lists.
func normalize(t *testing.T, manifest []byte, renameHealthMonitor bool, suffix string) map[string]map[string]any {
	t.Helper()
	objects := map[string]map[string]any{}
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	for {
		var obj map[string]any
		if err := dec.Decode(&obj); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode manifest: %v", err)
		}
		if obj == nil {
			continue
		}
		kind, _ := obj["kind"].(string)
		if kind == "Namespace" {
			continue
		}
		meta, _ := obj["metadata"].(map[string]any)
		if clusterScoped[kind] {
			delete(meta, "namespace")
		}
		if renameHealthMonitor {
			if kind == "ClusterRole" && meta["name"] == healthMonitorRole {
				meta["name"] = healthMonitorRole + suffix
			}
			if ref, ok := obj["roleRef"].(map[string]any); ok && ref["name"] == healthMonitorRole {
				ref["name"] = healthMonitorRole + suffix
			}
		}
		key := fmt.Sprintf("%s/%v", kind, meta["name"])
		if _, dup := objects[key]; dup {
			t.Fatalf("duplicate object %s", key)
		}
		objects[key], _ = clean(obj).(map[string]any)
	}
	return objects
}

func clean(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if labels, ok := x["labels"].(map[string]any); ok {
			for k := range labels {
				if k == "helm.sh/chart" || strings.HasPrefix(k, "app.kubernetes.io/") {
					delete(labels, k)
				}
			}
		}
		for k, val := range x {
			c := clean(val)
			if isEmpty(c) {
				delete(x, k)
				continue
			}
			x[k] = c
		}
		return x
	case []any:
		for i := range x {
			x[i] = clean(x[i])
		}
		sortByName(x)
		return x
	default:
		return v
	}
}

func isEmpty(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	}
	return v == nil
}

func sortByName(list []any) {
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return
		}
		if _, ok := m["name"].(string); !ok {
			return
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		return list[i].(map[string]any)["name"].(string) < list[j].(map[string]any)["name"].(string)
	})
}

func compare(t *testing.T, want, got map[string]map[string]any) {
	t.Helper()
	for _, key := range sortedKeys(want) {
		g, ok := got[key]
		if !ok {
			t.Errorf("chart does not render %s", key)
			continue
		}
		if !reflect.DeepEqual(want[key], g) {
			t.Errorf("%s differs\n--- kustomize\n%s\n--- chart\n%s", key, toYAML(t, want[key]), toYAML(t, g))
		}
	}
	for _, key := range sortedKeys(got) {
		if _, ok := want[key]; !ok {
			t.Errorf("chart renders %s, which kustomize does not", key)
		}
	}
}

func sortedKeys(m map[string]map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func toYAML(t *testing.T, v any) string {
	t.Helper()
	b, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
