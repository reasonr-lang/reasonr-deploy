package render

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// The monitoring stack in Kubernetes (compiler plan 0048, §7): the
// Prometheus operator's kube-prometheus-stack (Prometheus, Alertmanager,
// Grafana, the node exporter), OpenSearch with its dashboards and the
// OpenTelemetry collector as a DaemonSet, each an Application in the
// namespace reasonr-monitoring; the environment's own part is a PodMonitor
// of the engine's processes, its PrometheusRule, its dashboards as
// ConfigMaps Grafana's sidecar takes, and the Service monitoring by which
// the engine sends its traces, as in the other ways. A cluster with a stack
// of its own (placement managed) gets only the environment's part.
const (
	promStackChart  = "96.9.0" // kube-prometheus-stack: Prometheus 3, Alertmanager, Grafana
	openSearchChart = "3.11.0" // OpenSearch 3.10
	osDashChart     = "3.10.0"
	otelChart       = "0.185.0" // the collector 0.167
	MonitoringNS    = "reasonr-monitoring"
)

// monitoringApps are the stack's Applications (none for a managed one or a preview).
func monitoringApps(e *env.Environment, d *env.Dependency, app func(name, namespace string, wave int, source map[string]any, opts ...string) map[string]any) []any {
	if d.Placement != env.Kubernetes {
		return nil
	}
	helm := func(chart, repo, version, release string, values map[string]any) map[string]any {
		return map[string]any{"repoURL": repo, "chart": chart, "targetRevision": version,
			"helm": map[string]any{"releaseName": release, "valuesObject": values}}
	}
	stack := map[string]any{
		"prometheus": map[string]any{"prometheusSpec": map[string]any{
			"retention": d.Retention.MetricsRetention(),
			// Every namespace's PodMonitors and rules, not only the chart's own.
			"podMonitorSelectorNilUsesHelmValues": false, "serviceMonitorSelectorNilUsesHelmValues": false,
			"ruleSelectorNilUsesHelmValues": false}},
		"grafana": map[string]any{
			"plugins": []any{"grafana-opensearch-datasource"},
			"sidecar": map[string]any{"dashboards": map[string]any{"enabled": true, "label": "grafana_dashboard", "searchNamespace": "ALL",
				"folderAnnotation": "grafana_folder", "provider": map[string]any{"foldersFromFilesStructure": true}}},
			"additionalDataSources": []any{
				map[string]any{"name": "Logs", "uid": "logs", "type": "grafana-opensearch-datasource", "url": "http://opensearch-cluster-master:9200",
					"jsonData": map[string]any{"database": "reasonr-logs-*", "timeField": "@timestamp", "flavor": "opensearch", "version": "3.0.0", "logMessageField": "body"}},
				map[string]any{"name": "Traces", "uid": "traces", "type": "grafana-opensearch-datasource", "url": "http://opensearch-cluster-master:9200",
					"jsonData": map[string]any{"database": "reasonr-traces-*", "timeField": "startTime", "flavor": "opensearch", "version": "3.0.0"}},
			}},
	}
	if d.Alerts != "" {
		if data, err := os.ReadFile(e.Path(d.Alerts)); err == nil {
			var cfg map[string]any
			if yaml.Unmarshal(data, &cfg) == nil {
				stack["alertmanager"] = map[string]any{"config": cfg}
			}
		}
	}
	search := map[string]any{"singleNode": true, "replicas": 1,
		"opensearchJavaOpts": "-Xms512m -Xmx512m",
		"extraEnvs":          []any{map[string]any{"name": "DISABLE_SECURITY_PLUGIN", "value": "true"}, map[string]any{"name": "DISABLE_INSTALL_DEMO_CONFIG", "value": "true"}},
		"config":             map[string]any{"opensearch.yml": "plugins.security.disabled: true\n"}}
	dash := map[string]any{"opensearchHosts": "http://opensearch-cluster-master:9200",
		"extraEnvs": []any{map[string]any{"name": "DISABLE_SECURITY_DASHBOARDS_PLUGIN", "value": "true"}}}
	collector := map[string]any{
		"mode": "daemonset", "fullnameOverride": "reasonr-collector",
		"image":   map[string]any{"repository": "otel/opentelemetry-collector-contrib"},
		"presets": map[string]any{"logsCollection": map[string]any{"enabled": true}, "kubernetesAttributes": map[string]any{"enabled": true}},
		"service": map[string]any{"enabled": true},
		"config":  collectorConfig("http://opensearch-cluster-master:9200"),
	}
	return []any{
		app("monitoring-stack", MonitoringNS, -1, helm("kube-prometheus-stack", "https://prometheus-community.github.io/helm-charts", promStackChart, "prometheus", stack), "ServerSideApply=true"),
		app("opensearch", MonitoringNS, -1, helm("opensearch", "https://opensearch-project.github.io/helm-charts", openSearchChart, "opensearch", search)),
		app("opensearch-dashboards", MonitoringNS, -1, helm("opensearch-dashboards", "https://opensearch-project.github.io/helm-charts", osDashChart, "opensearch-dashboards", dash)),
		app("collector", MonitoringNS, -1, helm("opentelemetry-collector", "https://open-telemetry.github.io/opentelemetry-helm-charts", otelChart, "otel", collector)),
	}
}

// collectorConfig is the collector's pipelines in Kubernetes: the traces by
// OTLP, the pods' logs (the chart's logsCollection preset), into OpenSearch.
func collectorConfig(opensearch string) map[string]any {
	return map[string]any{
		"receivers":  map[string]any{"otlp": map[string]any{"protocols": map[string]any{"http": map[string]any{"endpoint": "0.0.0.0:4318"}}}},
		"processors": map[string]any{"batch": map[string]any{"timeout": "2s"}},
		"exporters": map[string]any{
			"opensearch/logs":   map[string]any{"http": map[string]any{"endpoint": opensearch}, "logs_index": "reasonr-logs", "logs_index_time_format": "yyyy.MM.dd"},
			"opensearch/traces": map[string]any{"http": map[string]any{"endpoint": opensearch}, "traces_index": "reasonr-traces", "traces_index_time_format": "yyyy.MM.dd"},
		},
		"service": map[string]any{"pipelines": map[string]any{
			"traces": map[string]any{"receivers": []any{"otlp"}, "processors": []any{"batch"}, "exporters": []any{"opensearch/traces"}},
			"logs":   map[string]any{"receivers": []any{"filelog", "otlp"}, "processors": []any{"k8sattributes", "batch"}, "exporters": []any{"opensearch/logs"}},
		}},
	}
}

// monitoringEnv is the environment's part: the PodMonitor of the engine's
// processes, the rules, the dashboards, the Service monitoring and the
// logs' and traces' retention.
func monitoringEnv(e *env.Environment, d *env.Dependency, ns string, meta func(string, int) map[string]any, metricsPort int) ([]any, error) {
	port := "http"
	if metricsPort > 0 {
		port = "metrics"
	}
	docs := []any{map[string]any{"apiVersion": "monitoring.coreos.com/v1", "kind": "PodMonitor", "metadata": meta("engine", 4),
		"spec": map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"app": "engine"}},
			"podMetricsEndpoints": []any{map[string]any{"port": port, "path": "/metrics", "interval": "15s"}}}}}
	data, err := os.ReadFile(e.Path(d.Rules))
	if err != nil {
		return nil, err
	}
	var rules map[string]any
	if err := yaml.Unmarshal(data, &rules); err != nil {
		return nil, fmt.Errorf("%s: %v", d.Rules, err)
	}
	docs = append(docs, map[string]any{"apiVersion": "monitoring.coreos.com/v1", "kind": "PrometheusRule", "metadata": meta("reasonr", 4),
		"spec": map[string]any{"groups": rules["groups"]}})
	if d.Dashboards != "" {
		files, err := filepath.Glob(filepath.Join(e.Path(d.Dashboards), "*.json"))
		if err != nil {
			return nil, err
		}
		sort.Strings(files)
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			name := strings.TrimSuffix(filepath.Base(f), ".json")
			m := meta("dashboard-"+name, 4)
			m["labels"] = map[string]any{"grafana_dashboard": "1"}
			m["annotations"].(map[string]any)["grafana_folder"] = "ReasonR " + e.Name
			docs = append(docs, map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": m, "data": map[string]any{filepath.Base(f): string(b)}})
		}
	}
	collector := "reasonr-collector." + MonitoringNS + ".svc.cluster.local"
	if d.Placement == env.Managed {
		if c := e.Connections[d.Connection]; c != nil {
			collector, _, _ = strings.Cut(strings.TrimPrefix(strings.TrimPrefix(c.Address, "http://"), "https://"), ":")
		}
	}
	docs = append(docs, map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta("monitoring", 0),
		"spec": map[string]any{"type": "ExternalName", "externalName": collector, "ports": []any{map[string]any{"name": "otlp", "port": Ports["monitoring"]}}}})
	if d.Placement == env.Kubernetes {
		// The logs' and traces' days past their retention deleted by
		// OpenSearch's index management.
		var script strings.Builder
		fmt.Fprintf(&script, `curl -fsS -X PUT -H 'Content-Type: application/json' http://opensearch-cluster-master.%s:9200/_index_template/reasonr -d '{"index_patterns":["reasonr-logs-*","reasonr-traces-*"],"priority":100,"template":{"settings":{"number_of_replicas":0}}}'
`, MonitoringNS)
		for _, p := range []struct{ name, age string }{{"reasonr-logs", d.Retention.LogsRetention()}, {"reasonr-traces", d.Retention.TracesRetention()}} {
			fmt.Fprintf(&script, `curl -fsS -X PUT -H 'Content-Type: application/json' http://opensearch-cluster-master.%s:9200/_plugins/_ism/policies/%s -d '{"policy":{"default_state":"hot","states":[{"name":"hot","actions":[],"transitions":[{"state_name":"delete","conditions":{"min_index_age":"%s"}}]},{"name":"delete","actions":[{"delete":{}}],"transitions":[]}],"ism_template":[{"index_patterns":["%s-*"],"priority":100}]}}' || true
`, MonitoringNS, p.name, p.age, p.name)
		}
		docs = append(docs, map[string]any{"apiVersion": "batch/v1", "kind": "Job", "metadata": map[string]any{"name": "monitoring-retention", "namespace": ns,
			"annotations": map[string]any{"argocd.argoproj.io/hook": "PostSync", "argocd.argoproj.io/hook-delete-policy": "BeforeHookCreation"}},
			"spec": map[string]any{"backoffLimit": 20, "template": map[string]any{"spec": map[string]any{"restartPolicy": "OnFailure",
				"containers": []any{map[string]any{"name": "retention", "image": "curlimages/curl:8.24.0", "command": []any{"sh", "-c", script.String()}}}}}}})
	}
	return docs, nil
}
