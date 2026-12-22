package check

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// platform copies testdata/platform and applies edits to its staging
// environment's files.
func platform(t *testing.T, edits map[string]string) string {
	t.Helper()
	root := t.TempDir()
	err := filepath.Walk("testdata/platform", func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel("testdata/platform", p)
		if info.IsDir() {
			return os.MkdirAll(filepath.Join(root, rel), 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(root, rel), data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	for f, c := range edits {
		file := filepath.Join(root, "deploy", "environments", "staging", f)
		if c == "" {
			os.Remove(file)
			continue
		}
		data, _ := os.ReadFile(file)
		old, new, _ := strings.Cut(c, " => ")
		if !strings.Contains(string(data), old) {
			t.Fatalf("%s has no %q", f, old)
		}
		os.WriteFile(file, []byte(strings.Replace(string(data), old, new, 1)), 0o644)
	}
	return root
}

func problems(t *testing.T, root string) string {
	t.Helper()
	e, err := env.Load(root, "staging")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range Environment(e, filepath.Join(root, "src", "engine", "components.yaml")) {
		out = append(out, p.String())
	}
	return strings.Join(out, "\n")
}

// TestValid: the testdata's staging passes, the defaults merged.
func TestValid(t *testing.T) {
	root := platform(t, nil)
	if got := problems(t, root); got != "" {
		t.Errorf("problems:\n%s", got)
	}
	e, _ := env.Load(root, "staging")
	if e.Engine.Roles["api"] != 1 || e.Backup.RTO != "1h" || len(e.Engine.Hosts) != 1 {
		t.Errorf("the defaults: %+v", e)
	}
}

// TestProblems: each rule of the check.
func TestProblems(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edits map[string]string
		want  string
	}{
		{"a dependency the engine uses, not deployed",
			map[string]string{"environment.yaml": `  vault: {placement: compose, version: "2.2", hosts: [app1]}` + "\n => "},
			"error: dependencies: vault is not deployed, but deploy/environments/staging/engine.yaml uses it for the KMS"},
		{"Presidio on images by a minor",
			map[string]string{
				"environment.yaml": "dependencies:\n => dependencies:\n  presidio: {placement: compose, version: \"2.2\", hosts: [app1]}\n",
				"engine.yaml":      "state: main\n => state: main\negress: {mode: mask, recognizer: {type: presidio, url: \"http://presidio:5002\", languages: [en]}}\n",
			},
			"error: dependencies.presidio: version 2.2: its images are tagged by the patch only, as 2.2.362"},
		{"a dependency the engine does not use",
			map[string]string{"environment.yaml": "dependencies:\n => dependencies:\n  kafka: {placement: compose, version: \"4.4\", hosts: [app1]}\n"},
			"error: dependencies.kafka: the platform does not use it"},
		{"an adapter the manifest does not link",
			map[string]string{"engine.yaml": "type: postgres, dsn_env => type: mongodb, dsn_env"},
			"links no adapter for it"},
		{"a placement the engine's way does not take",
			map[string]string{"environment.yaml": "postgres: {placement: compose => postgres: {placement: kubernetes"},
			"error: dependencies.postgres: placement kubernetes with the engine on compose is not supported"},
		{"a managed dependency without its connection",
			map[string]string{"environment.yaml": `vault: {placement: compose, version: "2.2", hosts: [app1]} => vault: {placement: managed, connection: kms}`},
			`error: dependencies.vault: no connection "kms" in connections`},
		{"a quorum store in too few instances",
			map[string]string{"environment.yaml": `vault: {placement: compose, version: "2.2", hosts: [app1]} => vault: {placement: compose, version: "2.2", hosts: [app1], instances: 2}`},
			"error: dependencies.vault: 2 instances: at least 3"},
		{"a host not in the inventory",
			map[string]string{"environment.yaml": "postgres: {placement: compose, version: \"19\", hosts: [app1]} => postgres: {placement: compose, version: \"19\", hosts: [db1]}"},
			"error: dependencies.postgres: the host db1 is not in inventory.yaml"},
		{"a version out of the support matrix",
			map[string]string{"environment.yaml": `version: "19"` + " => " + `version: "15"`},
			"warning: dependencies.postgres: version 15 is not in the release's support matrix"},
		{"a variable the engine reads, not set",
			map[string]string{"environment.yaml": `    VAULT_TOKEN: "${secrets.vault-token}"` + "\n => "},
			"error: engine.env: deploy/environments/staging/engine.yaml reads VAULT_TOKEN, which the environment does not set"},
		{"a secret not in secrets.yaml",
			map[string]string{"secrets.yaml": "vault-token: => vault-tokens:"},
			"error: engine.env.VAULT_TOKEN: ${secrets.vault-token}: not in secrets.yaml"},
		{"systemd without the archive",
			map[string]string{"environment.yaml": "deploy: compose => deploy: systemd"},
			"error: artifact: systemd takes the archive, a downloaded one with its hash"},
		{"a Patroni cluster over distributions",
			map[string]string{
				"environment.yaml": `postgres: {placement: compose, version: "19", hosts: [app1]} => postgres: {placement: systemd, version: "19", hosts: [app1, db2]}`,
				"inventory.yaml":   "os: debian-13} => os: debian-13}\n  db2: {address: 192.168.5.16, os: rocky-10}"},
			"error: dependencies.postgres: one cluster on hosts of one distribution, not app1 debian-13, db2 rocky-10"},
		{"every member of a cluster without the writable one taken",
			map[string]string{
				"environment.yaml": `postgres: {placement: compose, version: "19", hosts: [app1]} => postgres: {placement: systemd, version: "19", hosts: [app1, db2]}`,
				"inventory.yaml":   "os: debian-13} => os: debian-13}\n  db2: {address: 192.168.5.16, os: debian-13}"},
			"error: engine.env.REASONR_DSN: ${connections.postgres} names every member of PostgreSQL's cluster: add target_session_attrs=read-write to the DSN"},
		{"a balancer over two hosts without its address",
			map[string]string{
				"environment.yaml": "services: => balancer: {placement: compose, version: \"3.2\", hosts: [app1, db2]}\nservices:",
				"inventory.yaml":   "os: debian-13} => os: debian-13}\n  db2: {address: 192.168.5.16, os: debian-13}"},
			"error: balancer: over 2 hosts it needs the floating address keepalived keeps (address)"},
		{"a role with state without its ports",
			map[string]string{"environment.yaml": "engine:\n => engine:\n  state: {node: {}}\n"},
			"error: engine.state.node: not in engine.roles"},
		{"a role with state in an even number",
			map[string]string{"environment.yaml": "engine:\n => engine:\n  roles: {api: 1, node: 2}\n  state: {node: {ports: [7100]}}\n"},
			"error: engine.state.node: 2 instances — an odd number keeps a majority when one stops"},
		{"a balancer of another placement",
			map[string]string{"environment.yaml": "services: => balancer: {placement: kubernetes, version: \"3.2\", hosts: [app1]}\nservices:"},
			`error: balancer: placement "kubernetes": compose or systemd`},
		{"a cluster beside on the serving one's hosts",
			map[string]string{
				"environment.yaml": `postgres: {placement: compose, version: "19", hosts: [app1]} => postgres: {placement: systemd, version: "19", hosts: [app1, db2], cluster: pg19, from: {version: "18", hosts: [db2, db3]}, etcd: [app1, db2, db3]}`,
				"inventory.yaml":   "os: debian-13} => os: debian-13}\n  db2: {address: 192.168.5.16, os: debian-13}\n  db3: {address: 192.168.5.17, os: debian-13}"},
			"error: dependencies.postgres: the new cluster's hosts are none of from's: a host runs one Patroni"},
		{"a cluster beside without its etcd named",
			map[string]string{
				"environment.yaml": `postgres: {placement: compose, version: "19", hosts: [app1]} => postgres: {placement: systemd, version: "19", hosts: [app1, db2], cluster: pg19, from: {version: "18", hosts: [db3, db4]}}`,
				"inventory.yaml":   "os: debian-13} => os: debian-13}\n  db2: {address: 192.168.5.16, os: debian-13}\n  db3: {address: 192.168.5.17, os: debian-13}\n  db4: {address: 192.168.5.18, os: debian-13}"},
			"error: dependencies.postgres: name Patroni's etcd hosts (etcd: [db3 db4 app1])"},
		{"a role that is not one",
			map[string]string{"environment.yaml": "  hosts: [app1]\n  env: =>   hosts: [app1]\n  roles: {web: 1}\n  env:"},
			`error: engine.roles: "web" is not a role`},
	} {
		got := problems(t, platform(t, tc.edits))
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: no %q in:\n%s", tc.name, tc.want, got)
		}
	}
}

// TestClickHouseCluster: ClickHouse of several servers — three at least,
// for Keeper's quorum, and the engine's store naming the cluster.
func TestClickHouseCluster(t *testing.T) {
	for _, tc := range []struct {
		env       string
		instances int
		want      string
	}{
		{"analytics-cluster", 3, ""},
		{"analytics-k8s", 3, "error: deploy/environments/analytics/engine.yaml: stores.analytics: ClickHouse is a cluster of 3 servers: cluster: reasonr"},
		{"analytics-cluster", 2, "error: dependencies.clickhouse: 2 instances: at least 3"},
		{"analytics-cluster", 1, "error: deploy/environments/analytics-cluster/engine.yaml: stores.analytics: cluster reasonr, but ClickHouse is one server"},
	} {
		e, err := env.Load("testdata/platform", tc.env)
		if err != nil {
			t.Fatal(err)
		}
		e.Dependencies["clickhouse"].Instances = tc.instances
		var got []string
		for _, p := range Environment(e, "testdata/platform/src/engine/components.yaml") {
			got = append(got, p.String())
		}
		if all := strings.Join(got, "\n"); tc.want == "" && all != "" || !strings.Contains(all, tc.want) {
			t.Errorf("%s of %d: %q, want %q", tc.env, tc.instances, all, tc.want)
		}
	}
}

// TestMonitoring: the monitoring's files are the platform's — the rule
// file, the dashboards' directory, Alertmanager's configuration — and one
// stack for now.
func TestMonitoring(t *testing.T) {
	dir := t.TempDir()
	rules := filepath.Join(dir, "rules.yaml")
	alerts := filepath.Join(dir, "alerts.yaml")
	_ = os.WriteFile(rules, []byte("groups: []\n"), 0o644)
	_ = os.WriteFile(alerts, []byte("route: {}\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "dashboards"), 0o755)
	// the analytics' engine, serving its metrics: the monitoring is needed
	base, err := os.ReadFile("testdata/platform/deploy/environments/analytics/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "engine.yaml")
	_ = os.WriteFile(config, append(base, []byte("telemetry:\n  metrics: {type: prometheus}\n")...), 0o644)
	for _, tc := range []struct {
		d    env.Dependency
		want string
	}{
		{env.Dependency{Rules: rules, Dashboards: filepath.Join(dir, "dashboards"), Alerts: alerts}, ""},
		{env.Dependency{}, "dependencies.monitoring: rules, the file reasonrd telemetry rules --model makes"},
		{env.Dependency{Rules: filepath.Join(dir, "none.yaml")}, "dependencies.monitoring.rules:"},
		{env.Dependency{Rules: rules, Dashboards: rules}, "dependencies.monitoring.dashboards: " + rules + " is not a directory"},
		{env.Dependency{Rules: rules, Alerts: filepath.Join(dir, "none.yaml")}, "dependencies.monitoring.alerts:"},
		{env.Dependency{Rules: rules, Instances: 2}, "dependencies.monitoring: one instance of the stack for now"},
	} {
		e, err := env.Load("testdata/platform", "analytics-k8s")
		if err != nil {
			t.Fatal(err)
		}
		d := tc.d
		d.Placement, d.Version = env.Kubernetes, "1"
		e.Dependencies["monitoring"] = &d
		e.Engine.Config = config
		var got []string
		for _, p := range Environment(e, "testdata/platform/src/engine/components.yaml") {
			if strings.Contains(p.String(), "monitoring") {
				got = append(got, p.String())
			}
		}
		all := strings.Join(got, "\n")
		if tc.want == "" && all != "" || !strings.Contains(all, tc.want) {
			t.Errorf("%+v: %q, want %q", tc.d, all, tc.want)
		}
	}
}
