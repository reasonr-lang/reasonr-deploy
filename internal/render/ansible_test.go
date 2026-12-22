package render

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// TestAnsible: the inventory has a group per placed part, the variables
// the connections and the secrets as lookups (no value), the engine's
// variables with their references resolved, the playbook the engine last
// and one host at a time.
func TestAnsible(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Ansible(e, out); err != nil {
		t.Fatal(err)
	}
	read := func(f string) string {
		data, err := os.ReadFile(filepath.Join(out, f))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	inv := read("inventory.yml")
	for _, want := range []string{"reasonr_postgres:", "reasonr_engine:", "ansible_host: 192.168.5.15", "ansible_user: ubuntu"} {
		if !strings.Contains(inv, want) {
			t.Errorf("no %q in the inventory:\n%s", want, inv)
		}
	}
	vars := read("group_vars/all.yml")
	for _, want := range []string{
		"postgres: postgres:5432",
		"- postgres:192.168.5.15",
		"pg-password: '{{ lookup(''ansible.builtin.env'', ''ACME_PG_PASSWORD'') }}'",
		"community.hashi_vault.vault_kv2_get",
		"REASONR_DSN: postgres://acme:{{ reasonr_secrets['pg-password'] }}@{{ reasonr_connections['postgres'] }}/acme",
		"image: ghcr.io/acme/acme-integrations:1.0.0",
		"timers,dispatch: 1",
	} {
		if !strings.Contains(vars, want) {
			t.Errorf("no %q in the variables:\n%s", want, vars)
		}
	}
	site := read("site.yml")
	if strings.Index(site, "reasonr.platform.postgres") > strings.Index(site, "reasonr.platform.engine") || !strings.Contains(site, "serial: 1") {
		t.Errorf("the playbook:\n%s", site)
	}
}

func TestJumpArgs(t *testing.T) {
	for _, c := range []struct {
		host env.Host
		want string
	}{
		{env.Host{Jump: "127.0.0.1:49752", User: "ops", Key: "~/.lima/_config/user"},
			`-o ProxyCommand="ssh -W %h:%p -q -o StrictHostKeyChecking=accept-new -p 49752 -i ~/.lima/_config/user ops@127.0.0.1"`},
		{env.Host{Jump: "admin@bastion"},
			`-o ProxyCommand="ssh -W %h:%p -q -o StrictHostKeyChecking=accept-new admin@bastion"`},
	} {
		if got := jumpArgs(c.host); got != c.want {
			t.Errorf("jumpArgs(%+v) = %s, want %s", c.host, got, c.want)
		}
	}
}

func TestEtcdHosts(t *testing.T) {
	e := &env.Environment{Dependencies: map[string]*env.Dependency{
		"postgres": {Placement: env.Systemd, Hosts: []string{"vm1", "vm3"}},
		"vault":    {Placement: env.Systemd, Hosts: []string{"vm1", "vm2", "vm3"}},
	}}
	if got := etcdHosts(e, []string{"vm1", "vm3"}); !slices.Equal(got, []string{"vm1", "vm3", "vm2"}) {
		t.Errorf("etcdHosts = %v, want vm1 vm3 vm2", got)
	}
}

// TestBalancer: with a balancer before the engine (compiler plan 0046) the
// api role runs as instances on ports of their own, the balancer lists
// them, the engine's name resolves to the balancer, and the balancer's
// play comes before the engine's, which restarts one process at a time.
func TestBalancer(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging")
	if err != nil {
		t.Fatal(err)
	}
	e.Engine.Roles = map[string]int{"api": 2, "timers,dispatch": 1}
	e.Balancer = &env.Balancer{Placement: env.Compose, Hosts: e.Engine.Hosts, Version: "3.2"}
	procs := Processes(e)
	var names []string
	for _, p := range procs {
		names = append(names, p.Name+p.Listen)
	}
	if want := []string{"engine-api-1:18081", "engine-api-2:18082", "engine-timers-dispatch:8082"}; !slices.Equal(names, want) {
		t.Fatalf("the processes %v, want %v", names, want)
	}
	out := t.TempDir()
	if _, err := Ansible(e, out); err != nil {
		t.Fatal(err)
	}
	vars, _ := os.ReadFile(filepath.Join(out, "group_vars/all.yml"))
	for _, want := range []string{"reasonr_balancer:", "192.168.5.15:18081", "192.168.5.15:18082", "engine:192.168.5.15"} {
		if !strings.Contains(string(vars), want) {
			t.Errorf("no %q in the variables:\n%s", want, vars)
		}
	}
	site, _ := os.ReadFile(filepath.Join(out, "site.yml"))
	if b, en := strings.Index(string(site), "reasonr.platform.balancer"), strings.Index(string(site), "reasonr.platform.engine"); b < en {
		t.Errorf("the balancer's play not after the engine's:\n%s", site)
	}
	if c, en := strings.Index(string(site), "every balancer reaches the engine"), strings.Index(string(site), "reasonr.platform.engine"); c < en {
		t.Errorf("no check of every balancer after the engine:\n%s", site)
	}
	inv, _ := os.ReadFile(filepath.Join(out, "inventory.yml"))
	if !strings.Contains(string(inv), "reasonr_balancer:") {
		t.Errorf("no balancer group:\n%s", inv)
	}
}

// TestBeside: PostgreSQL's major update on Linux services (compiler plan
// 0046) — the new Patroni cluster of its own scope on its hosts, on the
// old one's etcd; the engine's DSN naming the old members first; the
// cutover's play after the engine's.
func TestBeside(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging")
	if err != nil {
		t.Fatal(err)
	}
	e.Deploy = env.Systemd
	for i, h := range []string{"db1", "db2", "db3", "db4"} {
		e.Inventory.Hosts[h] = env.Host{Address: "10.0.0." + string(rune('1'+i))}
	}
	e.Dependencies = map[string]*env.Dependency{"postgres": {Placement: env.Systemd, Version: "19", Hosts: []string{"db3", "db4"},
		Cluster: "postgres-19", From: &env.From{Version: "18", Hosts: []string{"db1", "db2"}}, Etcd: []string{"db1", "db2", "db3"}}}
	out := t.TempDir()
	if _, err := Ansible(e, out); err != nil {
		t.Fatal(err)
	}
	read := func(f string) string {
		data, err := os.ReadFile(filepath.Join(out, f))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for f, wants := range map[string][]string{
		"inventory.yml": {"reasonr_postgres_from:\n            hosts:\n                db1: null\n                db2: null", "etcd_cluster:\n            hosts:\n                db1: null\n                db2: null\n                db3: null"},
		"group_vars/all.yml": {"postgres: postgres-from-1:5432,postgres-from-2:5432,postgres-1:5432,postgres-2:5432", "patroni_cluster_name: reasonr-staging-postgres-19",
			"dcs_exists: true", "host: 10.0.0.1", "scope: reasonr-staging", "postgres-from-2:10.0.0.2"},
	} {
		got := read(f)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("no %q in %s:\n%s", want, f, got)
			}
		}
	}
	site := read("site.yml")
	if i, j := strings.Index(site, "reasonr.platform.engine"), strings.Index(site, "beside_step: cutover"); j < 0 || j < i {
		t.Errorf("the cutover not after the engine:\n%s", site)
	}
}

// TestAnsibleClickHouse: the analytics store in Compose, its address and
// password in the engine's environment (compiler plan 0047, A10).
func TestAnsibleClickHouse(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "analytics")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Ansible(e, out); err != nil {
		t.Fatal(err)
	}
	read := func(f string) string {
		data, err := os.ReadFile(filepath.Join(out, f))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	vars := read("group_vars/all.yml")
	for _, want := range []string{
		"clickhouse: clickhouse:9010",
		"REASONR_CLICKHOUSE_ADDR: '{{ reasonr_connections[''clickhouse''] }}'",
		"REASONR_CLICKHOUSE_PASSWORD: '{{ reasonr_secrets[''clickhouse-password''] }}'",
		"version: \"26.11\"",
	} {
		if !strings.Contains(vars, want) {
			t.Errorf("no %q in the variables:\n%s", want, vars)
		}
	}
	site := read("site.yml")
	if i := strings.Index(site, "reasonr.platform.clickhouse"); i < 0 || i > strings.Index(site, "reasonr.platform.engine") {
		t.Errorf("the clickhouse before the engine:\n%s", site)
	}
	// Three servers on the host, or on three hosts: the engine is given
	// each.
	e.Dependencies["clickhouse"].Instances = 3
	if got := Connection(e, "clickhouse"); got != "clickhouse:9010,clickhouse:9011,clickhouse:9012" {
		t.Errorf("Compose's servers: %s", got)
	}
	e.Dependencies["clickhouse"].Instances = 0
	e.Dependencies["clickhouse"].Placement = env.Systemd
	e.Dependencies["clickhouse"].Hosts = []string{"a", "b", "c"}
	if got := Connection(e, "clickhouse"); got != "clickhouse-1:9010,clickhouse-2:9010,clickhouse-3:9010" {
		t.Errorf("the hosts' servers: %s", got)
	}
}

// TestGateway: a gateway (compiler plan 0049) is a process of its own,
// serving the API at its port and forwarding its writes to the engine's;
// in Kubernetes its Deployment's pods get the address and a Service.
func TestGateway(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging")
	if err != nil {
		t.Fatal(err)
	}
	e.Engine.Roles = map[string]int{"api": 1, "gateway": 2, "timers,dispatch": 1}
	var gw *Process
	for _, p := range Processes(e) {
		if p.Roles == "gateway" {
			gw = &p
		}
	}
	if gw == nil || gw.API || gw.Replicas != 2 || gw.Env["REASONR_GATEWAY_API"] != "http://engine:8080" {
		t.Fatalf("the gateway's process: %+v", gw)
	}
	k, err := env.Load("../check/testdata/platform", "staging-k8s")
	if err != nil {
		t.Fatal(err)
	}
	k.Engine.Roles = map[string]int{"api": 1, "gateway": 2}
	out := t.TempDir()
	if _, err := Kubernetes(k, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "k8s"}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(out, "env/40-engine.yaml"))
	for _, w := range []string{"name: engine-gateway", "REASONR_GATEWAY_API", "value: http://engine:8080", "role: gateway"} {
		if !strings.Contains(string(got), w) {
			t.Errorf("the engine's manifests: no %q", w)
		}
	}
}

// TestAnsiblePresidio: the egress guard's recognizer in Compose, two
// instances behind its proxy (compiler plan 0054).
func TestAnsiblePresidio(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "egress")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Ansible(e, out); err != nil {
		t.Fatal(err)
	}
	vars, err := os.ReadFile(filepath.Join(out, "group_vars/all.yml"))
	if err != nil {
		t.Fatal(err)
	}
	site, err := os.ReadFile(filepath.Join(out, "site.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"presidio: presidio:5002", "instances: 2"} {
		if !strings.Contains(string(vars), want) {
			t.Errorf("no %q in the variables:\n%s", want, vars)
		}
	}
	if !strings.Contains(string(site), "reasonr.platform.presidio") {
		t.Errorf("no presidio play:\n%s", site)
	}
}

// TestAnsibleStopped: engine.migration.stopped stops every engine process
// before the migration, which runs with --stopped (E1109 in one release).
func TestAnsibleStopped(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging")
	if err != nil {
		t.Fatal(err)
	}
	e.Engine.Migration = &env.Migration{Stopped: true}
	out := t.TempDir()
	if _, err := Ansible(e, out); err != nil {
		t.Fatal(err)
	}
	vars, err := os.ReadFile(filepath.Join(out, "group_vars", "all.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(vars), "stopped: true") {
		t.Errorf("no stopped in the engine's variables:\n%s", vars)
	}
}

// TestSystemdMetricsPorts: on Linux services the processes of a host share
// its ports, so each takes telemetry.metrics.listen's port plus its number
// (--metrics-listen) and the monitoring scrapes each of them (C4: the
// second process on a host stopped at "address already in use").
func TestSystemdMetricsPorts(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging")
	if err != nil {
		t.Fatal(err)
	}
	e.Deploy = env.Systemd
	cfg, err := os.ReadFile(e.ConfigFile())
	if err != nil {
		t.Fatal(err)
	}
	e.Engine.Config = filepath.Join(t.TempDir(), "engine.yaml")
	if err := os.WriteFile(e.Engine.Config, append(cfg, "\ntelemetry:\n  metrics: { type: prometheus, listen: \":9100\" }\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	procs := Processes(e)
	if len(procs) < 2 {
		t.Fatalf("%d processes", len(procs))
	}
	seen := map[string]bool{}
	for _, p := range procs {
		if p.Metrics == "" || seen[p.Metrics] {
			t.Fatalf("the processes' metrics ports: %+v", procs)
		}
		seen[p.Metrics] = true
	}
	v := map[string]any{}
	monitoringVars(e, &env.Dependency{Rules: "rules.yaml"}, v)
	if got := v["targets"].([]string); len(got) < len(procs) {
		t.Errorf("targets %v for %d processes", got, len(procs))
	}
}

// TestSystemdMonitoringAgents: on Linux services each engine host's
// journald is its own, so its agent sends the engine's logs to the
// monitoring's collector (C4: the collector read only its own host).
func TestSystemdMonitoringAgents(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging")
	if err != nil {
		t.Fatal(err)
	}
	e.Deploy = env.Systemd
	e.Dependencies["monitoring"] = &env.Dependency{Placement: env.Systemd, Hosts: []string{"vm1"}, Rules: "rules.yaml"}
	out := t.TempDir()
	if _, err := Ansible(e, out); err != nil {
		t.Fatal(err)
	}
	site, err := os.ReadFile(filepath.Join(out, "site.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(site), "the monitoring's agents") || !strings.Contains(string(site), "tasks_from: agent") {
		t.Errorf("no agents' play:\n%s", site)
	}
}
