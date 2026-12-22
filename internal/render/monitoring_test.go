package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// TestKubernetesMonitoring: the monitoring on Kubernetes is the stack's
// Applications in its namespace — kube-prometheus-stack with the operator's
// Alertmanager configuration, OpenSearch, its dashboards, the collector —
// and the environment's part: the engine's PodMonitor, the rule file as a
// PrometheusRule, each dashboard a ConfigMap for Grafana's sidecar, the
// Service the engine sends its traces to and the retention's job; a
// cluster's own stack (managed) gets only the environment's part.
func TestKubernetesMonitoring(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	rules := write("rules.yaml", "groups:\n  - name: reasonr\n    rules:\n      - alert: Slow\n        expr: up == 0\n")
	write("dashboards/overview.json", `{"title":"Overview"}`)
	alerts := write("alertmanager.yaml", "route: {receiver: ops}\nreceivers: [{name: ops}]\n")
	for _, placement := range []string{env.Kubernetes, env.Managed} {
		e, err := env.Load("../check/testdata/platform", "analytics-k8s")
		if err != nil {
			t.Fatal(err)
		}
		d := &env.Dependency{Placement: placement, Rules: rules, Dashboards: filepath.Join(dir, "dashboards"), Alerts: alerts,
			Retention: &env.Retention{Metrics: "30d", Logs: "10d", Traces: "5d"}}
		e.Dependencies["monitoring"] = d
		out := t.TempDir()
		files, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "analytics"})
		if err != nil {
			t.Fatal(err)
		}
		var all strings.Builder
		for _, f := range files {
			b, _ := os.ReadFile(f)
			all.Write(b)
		}
		text := all.String()
		for _, want := range []string{"kind: PodMonitor", "kind: PrometheusRule", "alert: Slow", "grafana_dashboard", `"title":"Overview"`, "type: ExternalName"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: no %q", placement, want)
			}
		}
		stack := strings.Contains(text, "kube-prometheus-stack")
		if placement == env.Kubernetes {
			for _, want := range []string{"kube-prometheus-stack", "retention: 30d", "receiver: ops", "opensearch-dashboards", "opentelemetry-collector", "monitoring-retention", "min_index_age\":\"10d"} {
				if !strings.Contains(text, want) {
					t.Errorf("the stack: no %q", want)
				}
			}
		} else if stack {
			t.Error("a cluster's own stack rendered again")
		}
	}
}
