package render

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// TestKubernetes: Argo CD starts from the root, which syncs an Application
// per operator before the environment's; the environment has the
// operators' resources under the names the engine's configuration reaches
// them by, the migration as a hook before the rollout and a Deployment per
// role; no secret's value is in the repository, the engine reads them from
// the Secret KubernetesSecrets makes.
func TestKubernetes(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging-k8s")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "staging"}); err != nil {
		t.Fatal(err)
	}
	read := func(f string) string {
		data, err := os.ReadFile(filepath.Join(out, f))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	has := func(what, text string, wants ...string) {
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("no %q in %s:\n%s", want, what, text)
			}
		}
	}
	has("the root", read("argocd/root.yaml"), "repoURL: https://git.example.com/acme/gitops", "path: staging/apps", "targetRevision: HEAD")
	has("CloudNativePG", read("apps/00-staging-k8s-cnpg.yaml"), "chart: cloudnative-pg", "sync-wave: \"-2\"")
	has("cert-manager", read("apps/01-staging-k8s-cert-manager.yaml"), "chart: cert-manager", "sync-wave: \"-3\"", "enabled: true")
	has("the Barman Cloud plugin", read("apps/02-staging-k8s-barman-cloud.yaml"), "chart: plugin-barman-cloud", "namespace: cnpg-system", "retry:")
	has("the Keycloak operator", read("apps/03-staging-k8s-keycloak-operator.yaml"), "keycloak-k8s-resources")
	has("Vault", read("apps/04-staging-k8s-vault.yaml"), "chart: vault", `storage "raft"`, "dataStorage")
	has("Vault's keeper", read("env/05-vault.yaml"), "kind: Deployment", "name: vault-keeper", "key: vault-token", "value: acme", "- secrets")
	has("Keycloak", read("env/30-keycloak.yaml"), "kind: Keycloak", "startOptimized: false")
	has("the environment's app", read("apps/05-staging-k8s-environment.yaml"), "path: staging/env", "namespace: reasonr-staging-k8s")
	has("PostgreSQL", read("env/10-postgres.yaml"), "kind: Cluster", "postgresql:19-standard-trixie", "name: postgres-reasonr", "cnpg.io/instanceRole: primary",
		"kind: ObjectStore", "destinationPath: s3://backups/postgres", "retentionPolicy: 30d", "initdb:",
		"name: barman-cloud.cloudnative-pg.io", "barmanObjectName: backups", "serverName: pg19")
	// The plugin archives; a cluster the operator archived for itself takes
	// its sidecar first, in a hook before the cluster.
	if pg := read("env/10-postgres.yaml"); !strings.Contains(pg, "isWALArchiver: true") || strings.Contains(pg, "barmanObjectStore") ||
		!strings.Contains(pg, "argocd.argoproj.io/hook: Sync") || !strings.Contains(pg, "value: postgres=19") || !strings.Contains(pg, "takes the Barman Cloud plugin's sidecar") {
		t.Errorf("the plugin's archive and the hook before it:\n%s", pg)
	}
	has("the backups", read("env/50-backups.yaml"), "name: backups-bucket", "--object-lock-enabled-for-bucket", "kind: ScheduledBackup", "method: plugin",
		"name: vault-snapshot", "name: logical-export", "- export", "- --tenant", "- default", "logical/$t/$d.ndjson")
	has("RustFS", read("env/20-s3.yaml"), "rustfs/rustfs:1.0.7", "key: s3-secret-key")
	// The S3's name resolves before the backups' bucket is made (wave -1).
	if s3 := read("env/20-s3.yaml"); strings.Count(s3, `sync-wave: "-2"`) != 2 {
		t.Errorf("the S3 and its Service not first:\n%s", s3)
	}
	engine := read("env/40-engine.yaml")
	has("the engine", engine,
		"argocd.argoproj.io/hook: Sync", "- migrate",
		"name: engine-api", "replicas: 2", "name: engine-timers-dispatch", "- timers,dispatch",
		"image: ghcr.io/acme/acme-app-app:1.0.0",
		"value: postgres://acme:$(SECRET_POSTGRES_PASSWORD)@postgres:5432/acme",
		"key: postgres-password", "path: /readyz", "maxUnavailable: 0",
		"kind: PodDisruptionBudget", "maxUnavailable: 1", "terminationGracePeriodSeconds: 30")
	// The api role on two replicas has its budget; the one replica of
	// timers,dispatch has none (a budget of one would block every drain).
	if n := strings.Count(engine, "kind: PodDisruptionBudget"); n != 1 {
		t.Errorf("%d PodDisruptionBudgets, want the api role's only", n)
	}
	filepath.WalkDir(out, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if data, _ := os.ReadFile(p); strings.Contains(string(data), "stringData") || strings.Contains(string(data), "lookup(") {
				t.Errorf("a secret's value in %s", p)
			}
		}
		return nil
	})

	t.Setenv("ACME_PG_PASSWORD", "pg-secret")
	t.Setenv("ACME_VAULT_TOKEN", "vault-secret")
	t.Setenv("ACME_S3_ACCESS", "s3-access")
	if _, err := KubernetesSecrets(e, ""); err == nil || !strings.Contains(err.Error(), "ACME_S3_SECRET") {
		t.Fatalf("a missing secret: %v", err)
	}
	t.Setenv("ACME_S3_SECRET", "s3-secret")
	data, err := KubernetesSecrets(e, "")
	if err != nil {
		t.Fatal(err)
	}
	has("the secrets", string(data), "kind: Namespace", "name: reasonr-secrets", "namespace: reasonr-staging-k8s",
		"postgres-password: pg-secret", "vault-token: vault-secret", "type: kubernetes.io/basic-auth", "password: pg-secret")
}

// TestKubernetesPreview: a pull request's preview is the environment in its
// own namespace, its Applications renamed, the cluster's CloudNativePG
// shared, the engine's image the one given.
func TestKubernetesPreview(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging-k8s")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "previews/pr-7",
		Image: "registry.example.com/acme-app@sha256:abc", Preview: "pr-7"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "apps/00-staging-k8s-pr-7-cnpg.yaml")); err == nil {
		t.Error("a preview installs CloudNativePG again")
	}
	data, err := os.ReadFile(filepath.Join(out, "env/40-engine.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"namespace: reasonr-staging-k8s-pr-7", "image: registry.example.com/acme-app@sha256:abc"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("no %q in the preview's engine:\n%s", want, data)
		}
	}
	root, _ := os.ReadFile(filepath.Join(out, "argocd/root.yaml"))
	if !strings.Contains(string(root), "name: staging-k8s-pr-7-root") || !strings.Contains(string(root), "path: previews/pr-7/apps") {
		t.Errorf("the preview's root:\n%s", root)
	}
	if e.Name != "staging-k8s" {
		t.Errorf("the environment was renamed: %s", e.Name)
	}
	// The cluster's operators are the environment's: the preview installs
	// none, and reaches the environment's Keycloak by its name.
	apps, _ := filepath.Glob(filepath.Join(out, "apps", "*"))
	for _, a := range apps {
		if strings.Contains(a, "operator") || strings.Contains(a, "cnpg") || strings.Contains(a, "cert-manager") || strings.Contains(a, "barman") {
			t.Errorf("a preview installs an operator: %s", a)
		}
	}
	if kc, err := os.ReadFile(filepath.Join(out, "env/30-keycloak.yaml")); err != nil || !strings.Contains(string(kc), "externalName: keycloak.reasonr-staging-k8s.svc.cluster.local") {
		t.Errorf("the preview's Keycloak: %v\n%s", err, kc)
	}
}

// TestKubernetesRestore: an environment made from another's backups:
// PostgreSQL recovered from its archive to the time given, Vault from its
// latest snapshot, both read from the other environment's S3; no backups
// of its own.
func TestKubernetesRestore(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging-k8s")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "drills/staging-k8s", Preview: "drill",
		Restore: &Restore{From: "staging-k8s", To: "2026-12-14T10:00:00Z", Since: "2026-12-14T10:00:00Z", JournalEnv: "REASONR_DSN", Tenants: []string{"acme"}},
		Hold:    true}); err != nil {
		t.Fatal(err)
	}
	pg, _ := os.ReadFile(filepath.Join(out, "env/10-postgres.yaml"))
	for _, want := range []string{"recovery:", "source: origin", "targetTime: \"2026-12-14T10:00:00Z\"", "http://s3.reasonr-staging-k8s.svc.cluster.local:9000", "serverName: pg19",
		"kind: ObjectStore", "barmanObjectName: origin"} {
		if !strings.Contains(string(pg), want) {
			t.Errorf("no %q in the restored PostgreSQL:\n%s", want, pg)
		}
	}
	if strings.Contains(string(pg), "initdb") || strings.Contains(string(pg), "retentionPolicy") || strings.Contains(string(pg), "isWALArchiver") {
		t.Errorf("the restored PostgreSQL initialises or backs up:\n%s", pg)
	}
	keeper, _ := os.ReadFile(filepath.Join(out, "env/05-vault.yaml"))
	if !strings.Contains(string(keeper), "name: RESTORE") || !strings.Contains(string(keeper), "s3.reasonr-staging-k8s.svc") || !strings.Contains(string(keeper), "vault-restored") {
		t.Errorf("the keeper does not restore Vault:\n%s", keeper)
	}
	if _, err := os.Stat(filepath.Join(out, "env/50-backups.yaml")); err == nil {
		t.Error("a restore backs itself up")
	}
	// The journal replayed from the environment backed up, every tenant
	// verified, the engine held until then.
	hooks, _ := os.ReadFile(filepath.Join(out, "env/45-restore.yaml"))
	for _, want := range []string{"name: restore-replay", "- replay", "- --since", "@postgres.reasonr-staging-k8s.svc.cluster.local:5432/acme", "name: restore-verify-acme"} {
		if !strings.Contains(string(hooks), want) {
			t.Errorf("no %q in the restore's jobs:\n%s", want, hooks)
		}
	}
	engine, _ := os.ReadFile(filepath.Join(out, "env/40-engine.yaml"))
	if strings.Count(string(engine), "replicas: 0") != 2 {
		t.Errorf("the engine is not held:\n%s", engine)
	}
}

// TestKubernetesHosted: an environment with the engine in Kubernetes and
// PostgreSQL by Patroni on hosts (C2): the cluster reaches every member by
// its name, a host behind NAT at its reach; Keycloak takes them all; the
// hosts' parts get the collection's playbook, without the engine.
func TestKubernetesHosted(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging-hybrid")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "hybrid"}); err != nil {
		t.Fatal(err)
	}
	hosted, _ := os.ReadFile(filepath.Join(out, "env/01-hosted.yaml"))
	for _, want := range []string{"name: postgres-2", "targetPort: 15432"} {
		if !strings.Contains(string(hosted), want) {
			t.Errorf("no %q in the hosted parts:\n%s", want, hosted)
		}
	}
	// Argo CD leaves EndpointSlices out: they are beside, out of env/.
	if strings.Contains(string(hosted), "EndpointSlice") {
		t.Errorf("an EndpointSlice in the GitOps tree:\n%s", hosted)
	}
	endpoints, _ := os.ReadFile(filepath.Join(out, "endpoints.yaml"))
	for _, want := range []string{"kind: EndpointSlice", "- 192.168.65.254", "port: 15432", "- 10.0.0.3", "kubernetes.io/service-name: postgres-3"} {
		if !strings.Contains(string(endpoints), want) {
			t.Errorf("no %q in the hosts' endpoints:\n%s", want, endpoints)
		}
	}
	engine, _ := os.ReadFile(filepath.Join(out, "env/40-engine.yaml"))
	if !strings.Contains(string(engine), "@postgres-1:5432,postgres-2:5432,postgres-3:5432/acme?target_session_attrs=read-write") {
		t.Errorf("the engine's DSN:\n%s", engine)
	}
	kc, _ := os.ReadFile(filepath.Join(out, "env/30-keycloak.yaml"))
	if !strings.Contains(string(kc), "url: jdbc:postgresql://postgres-1:5432,postgres-2:5432,postgres-3:5432/keycloak?targetServerType=primary") {
		t.Errorf("Keycloak's database:\n%s", kc)
	}
	hostsOut := t.TempDir()
	if _, err := Ansible(e, hostsOut); err != nil {
		t.Fatal(err)
	}
	site, _ := os.ReadFile(filepath.Join(hostsOut, "site.yml"))
	if !strings.Contains(string(site), "vitabaks.autobase.deploy_pgcluster") || strings.Contains(string(site), "reasonr.platform.engine") {
		t.Errorf("the hosts' playbook:\n%s", site)
	}
	// PostgreSQL archives its WAL to the S3 beside it: the hosts make the
	// bucket and the backups (no Kubernetes backup has that S3).
	if !strings.Contains(string(site), "hosts: reasonr_postgres:reasonr_vault\n  name: the backups") {
		t.Errorf("no backups in the hosts' playbook:\n%s", site)
	}
}

// Dependencies in several instances (compiler plan 0046): CloudNativePG
// switches its primary over, RustFS is one store of n pods, Vault a raft
// cluster updated a pod at a time with every pod unsealed by the keeper.
func TestKubernetesInstances(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging-k8s")
	if err != nil {
		t.Fatal(err)
	}
	for name, n := range map[string]int{"postgres": 2, "s3": 3, "vault": 3, "keycloak": 2} {
		if d := e.Dependencies[name]; d != nil {
			d.Instances = n
		}
	}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "k8s"}); err != nil {
		t.Fatal(err)
	}
	read := func(f string) string { b, _ := os.ReadFile(filepath.Join(out, f)); return string(b) }
	for f, wants := range map[string][]string{
		"env/10-postgres.yaml": {"instances: 2", "primaryUpdateMethod: switchover"},
		"env/20-s3.yaml":       {"replicas: 3", "podManagementPolicy: Parallel", "http://s3-{0...2}.s3-members.reasonr-staging-k8s.svc.cluster.local:9000/data", "clusterIP: None", "kind: PodDisruptionBudget"},
		"env/30-keycloak.yaml": {"instances: 2"},
		"env/05-vault.yaml":    {"name: MEMBERS", "http://vault-0.vault-internal:8200 http://vault-1.vault-internal:8200 http://vault-2.vault-internal:8200"},
	} {
		got := read(f)
		for _, w := range wants {
			if !strings.Contains(got, w) {
				t.Errorf("%s: no %q:\n%s", f, w, got)
			}
		}
	}
	apps, _ := filepath.Glob(filepath.Join(out, "apps/*vault*"))
	if len(apps) == 0 {
		t.Fatal("no Vault application")
	}
	v, _ := os.ReadFile(apps[0])
	for _, w := range []string{"replicas: 3", "updateStrategyType: RollingUpdate", `leader_api_addr = "http://vault-2.vault-internal:8200"`} {
		if !strings.Contains(string(v), w) {
			t.Errorf("the Vault application: no %q:\n%s", w, v)
		}
	}
}

// A migration's limit (compiler plan 0046): its plan runs first, and one
// whose locks would make writes wait on a bigger table fails the Job
// before the migration; the hosts' roles get the same limit.
func TestMigrationLimit(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging-k8s")
	if err != nil {
		t.Fatal(err)
	}
	e.Engine.Migration = &env.Migration{RefuseRows: 100000}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "k8s"}); err != nil {
		t.Fatal(err)
	}
	job, _ := os.ReadFile(filepath.Join(out, "env/40-engine.yaml"))
	for _, w := range []string{"initContainers:", "name: plan", "- --plan", "- --refuse-rows", `- "100000"`} {
		if !strings.Contains(string(job), w) {
			t.Errorf("the migration's Job: no %q", w)
		}
	}
	hosts, err := env.Load("../check/testdata/platform", "staging")
	if err != nil {
		t.Fatal(err)
	}
	hosts.Engine.Migration = &env.Migration{RefuseRows: 5000}
	hout := t.TempDir()
	if _, err := Ansible(hosts, hout); err != nil {
		t.Fatal(err)
	}
	vars, _ := os.ReadFile(filepath.Join(hout, "group_vars/all.yml"))
	if !strings.Contains(string(vars), "refuse_rows: 5000") {
		t.Errorf("the hosts' limit:\n%.400s", vars)
	}
}

// A major update of PostgreSQL in Kubernetes (compiler plan 0046): the new
// cluster beside the serving one, its schema imported, filled by
// subscriptions to the old one's publications; the Service postgres stays
// on the old one until the upgrade Job turns it, and Argo CD leaves that.
func TestKubernetesMajorUpdate(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging-k8s")
	if err != nil {
		t.Fatal(err)
	}
	d := e.Dependencies["postgres"]
	d.Version, d.Cluster, d.From, d.Instances = "19", "postgres-19", &env.From{Cluster: "postgres", Version: "18"}, 2
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "k8s"}); err != nil {
		t.Fatal(err)
	}
	pg, _ := os.ReadFile(filepath.Join(out, "env/10-postgres.yaml"))
	for _, w := range []string{"name: postgres-19", "postgresql:19-standard-trixie", "postgresql:18-standard-trixie", "schemaOnly: true", "serverName: pg18",
		"host: postgres-rw", "kind: Publication", "kind: Subscription", "name: reasonr_upgrade_keycloak", "publicationDBName: keycloak",
		"cnpg.io/cluster: postgres\n", "kind: Deployment"} {
		if !strings.Contains(string(pg), w) {
			t.Errorf("no %q in the PostgreSQL's update", w)
		}
	}
	if !regexp.MustCompile(`name: OLD\s+value: postgres\s`).Match(pg) {
		t.Error("the upgrade Job's old cluster")
	}
	// The engine reaches every instance of the serving cluster, the old one
	// until the cutover turns it too; it takes the writable one.
	if !regexp.MustCompile(`name: postgres-members\s+namespace: \S+\s+spec:\s+clusterIP: None\s+ports:[\s\S]*?selector:\s+cnpg.io/cluster: postgres\s+cnpg.io/podRole: instance`).Match(pg) ||
		!strings.Contains(string(pg), "kubectl patch svc postgres-members") {
		t.Errorf("the engine's Service of every instance:\n%s", pg)
	}
	if !strings.Contains(string(pg), "cnpg.io/instanceName: postgres-2") || !strings.Contains(string(pg), "reasonr.dev/postgres-instance") {
		t.Errorf("no Service of each instance:\n%s", pg)
	}
	if kc, _ := os.ReadFile(filepath.Join(out, "env/30-keycloak.yaml")); !strings.Contains(string(kc), "jdbc:postgresql://postgres-1:5432,postgres-2:5432,postgres:5432/keycloak?targetServerType=primary") {
		t.Errorf("Keycloak does not reach each instance:\n%s", kc)
	}
	if engine, _ := os.ReadFile(filepath.Join(out, "env/40-engine.yaml")); !strings.Contains(string(engine), "@postgres-members:5432/") {
		t.Errorf("the engine does not reach every instance:\n%s", engine)
	}
	apps, _ := filepath.Glob(filepath.Join(out, "apps/*environment*"))
	if len(apps) == 0 {
		t.Fatal("no environment application")
	}
	a, _ := os.ReadFile(apps[0])
	if !strings.Contains(string(a), "/spec/selector") || !strings.Contains(string(a), "name: postgres-members") || !strings.Contains(string(a), "name: postgres-2") || !strings.Contains(string(a), "RespectIgnoreDifferences=true") {
		t.Errorf("Argo CD turns the selector back:\n%s", a)
	}
}

// A role with state (compiler plan 0046): in Kubernetes a StatefulSet
// whose pods start together and update one at a time, a claim each, the
// headless Service naming them; every engine process told its role and
// the instances; the steps after the rollout hooks after the sync. On
// hosts its instances one at a time, the first start waiting for none.
func TestStateRole(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "staging-k8s")
	if err != nil {
		t.Fatal(err)
	}
	e.Engine.Roles = map[string]int{"api": 2, "node": 3}
	e.Engine.State = map[string]*env.StateRole{"node": {Ports: []int{7100, 7200}, Volume: "2Gi"}}
	e.Engine.After = [][]string{{"cluster", "upgrade"}}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "k8s"}); err != nil {
		t.Fatal(err)
	}
	engine, _ := os.ReadFile(filepath.Join(out, "env/40-engine.yaml"))
	for _, w := range []string{"kind: StatefulSet", "podManagementPolicy: Parallel", "serviceName: engine-node", "clusterIP: None",
		"publishNotReadyAddresses: true", "storage: 2Gi", "mountPath: /var/lib/reasonr", "name: REASONR_STATE", "containerPort: 7100",
		"value: 1=engine-node-0.engine-node.reasonr-staging-k8s.svc.cluster.local,2=engine-node-1.engine-node.reasonr-staging-k8s.svc.cluster.local,3=engine-node-2",
		"name: REASONR_ROLE", "value: node", "value: api", "name: engine-after-1", "argocd.argoproj.io/hook: PostSync", "- upgrade"} {
		if !strings.Contains(string(engine), w) {
			t.Errorf("no %q in the engine's resources", w)
		}
	}
	if strings.Count(string(engine), "kind: StatefulSet") != 1 || strings.Count(string(engine), "kind: Deployment") != 1 {
		t.Errorf("a StatefulSet for node and a Deployment for api:\n%s", engine)
	}

	for _, mode := range []string{env.Compose, env.Systemd} {
		h, err := env.Load("../check/testdata/platform", "staging")
		if err != nil {
			t.Fatal(err)
		}
		h.Deploy = mode
		h.Engine.Roles = map[string]int{"api": 1, "node": 3}
		h.Engine.State = map[string]*env.StateRole{"node": {Ports: []int{7100, 7200}}}
		h.Engine.After = [][]string{{"cluster", "upgrade"}}
		if mode == env.Systemd {
			for i, n := range []string{"n1", "n2", "n3"} {
				h.Inventory.Hosts[n] = env.Host{Address: "10.0.1." + string(rune('1'+i))}
			}
			h.Engine.State["node"].Hosts = []string{"n1", "n2", "n3"}
		}
		hout := t.TempDir()
		if _, err := Ansible(h, hout); err != nil {
			t.Fatal(err)
		}
		vars, _ := os.ReadFile(filepath.Join(hout, "group_vars/all.yml"))
		inv, _ := os.ReadFile(filepath.Join(hout, "inventory.yml"))
		site, _ := os.ReadFile(filepath.Join(hout, "site.yml"))
		wants := map[string][]string{
			env.Compose: {"REASONR_MEMBERS: 1=engine-node-1,2=engine-node-2,3=engine-node-3", "name: engine-node-3", "volume: engine-node-2", "REASONR_MEMBER: \"3\""},
			env.Systemd: {"REASONR_MEMBERS: 1=10.0.1.1,2=10.0.1.2,3=10.0.1.3", "REASONR_STATE: /var/lib/reasonr-engine-node", "- n3"},
		}[mode]
		for _, w := range wants {
			if !strings.Contains(string(vars)+string(inv), w) {
				t.Errorf("%s: no %q:\n%s", mode, w, vars)
			}
		}
		if !strings.Contains(string(site), "tasks_from: after.yml") {
			t.Errorf("%s: no steps after the rollout:\n%s", mode, site)
		}
		if mode == env.Systemd && !strings.Contains(string(inv), "n2: null") {
			t.Errorf("the state hosts are not the engine's:\n%s", inv)
		}
	}
}

// TestKubernetesClickHouse: the analytics store as a StatefulSet and its
// Service at the port the engine reaches (compiler plan 0047, A10).
func TestKubernetesClickHouse(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "analytics-k8s")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "analytics"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "env/20-clickhouse.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"kind: StatefulSet", "clickhouse/clickhouse-server:26.11", "key: clickhouse-password",
		"CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT", "kind: Service", "port: 9010", "targetPort: 9000", "mountPath: /var/lib/clickhouse"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("no %q in the ClickHouse:\n%s", want, data)
		}
	}
}

// TestKubernetesClickHouseCluster: three servers that keep the data each,
// Keeper on each, by their names in the headless Service; the engine given
// every one.
func TestKubernetesClickHouseCluster(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "analytics-cluster")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "analytics"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "env/20-clickhouse.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"replicas: 3", "podManagementPolicy: Parallel", "serviceName: clickhouse-members", "clusterIP: None",
		"kind: PodDisruptionBudget", "<replica from_env=\"CH_NAME\"/>", "<server_id from_env=\"CH_KEEPER_ID\"/>",
		"<host>clickhouse-2.clickhouse-members</host><port>9000</port>", "<server><id>3</id><hostname>clickhouse-2.clickhouse-members</hostname>",
		"value: $(POD_NAME).clickhouse-members", "CH_KEEPER_ID=$(( ${POD_NAME##*-} + 1 ))", "reasonr.dev/config:"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("no %q in the ClickHouse:\n%s", want, data)
		}
	}
	if got := Connection(e, "clickhouse"); got != "clickhouse-0.clickhouse-members:9000,clickhouse-1.clickhouse-members:9000,clickhouse-2.clickhouse-members:9000" {
		t.Errorf("the engine's addresses: %s", got)
	}
}

// TestKubernetesRestoreAnalytics: a restored environment's ClickHouse, its
// namespace's own and empty, has its rows rebuilt from the restored event
// store before the engine takes traffic (compiler plan 0047).
func TestKubernetesRestoreAnalytics(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "analytics-k8s")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "drills/analytics-k8s", Preview: "drill",
		Restore: &Restore{From: "analytics-k8s", Since: "2026-12-14T10:00:00Z", JournalEnv: "REASONR_DSN", Tenants: []string{"acme"}},
		Hold:    true}); err != nil {
		t.Fatal(err)
	}
	hooks, _ := os.ReadFile(filepath.Join(out, "env/45-restore.yaml"))
	for _, want := range []string{"name: restore-analytics", "- analytics", "- rebuild", `argocd.argoproj.io/sync-wave: "7"`} {
		if !strings.Contains(string(hooks), want) {
			t.Errorf("no %q in the restore's jobs:\n%s", want, hooks)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "env/20-clickhouse.yaml")); err != nil {
		t.Errorf("the restored namespace has no ClickHouse of its own: %v", err)
	}
}

// TestKubernetesPresidio: the egress guard's recognizer as a Deployment and
// its Service at the port the engine reaches (compiler plan 0054).
func TestKubernetesPresidio(t *testing.T) {
	e, err := env.Load("../check/testdata/platform", "egress-k8s")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "egress"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "env/20-presidio.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"kind: Deployment", "mcr.microsoft.com/presidio-analyzer:2.2", "replicas: 2", "path: /health", "kind: Service", "port: 5002"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("no %q in the presidio:\n%s", want, data)
		}
	}
}

// TestKubernetesConfigRolls: the engine's pods carry engine.yaml's hash,
// so a change of the configuration alone rolls them (they read it at
// start): without it, Argo CD updates the ConfigMap and the pods keep the
// old one.
func TestKubernetesConfigRolls(t *testing.T) {
	render := func(extra string) string {
		e, err := env.Load("../check/testdata/platform", "staging-k8s")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := os.ReadFile(e.ConfigFile())
		if err != nil {
			t.Fatal(err)
		}
		e.Engine.Config = filepath.Join(t.TempDir(), "engine.yaml")
		if err := os.WriteFile(e.Engine.Config, append(cfg, extra...), 0o644); err != nil {
			t.Fatal(err)
		}
		out := t.TempDir()
		if _, err := Kubernetes(e, out, GitOps{Repo: "https://git.example.com/acme/gitops", Path: "staging"}); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(out, "env/40-engine.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		i := strings.Index(string(b), "reasonr.dev/config: ")
		if i < 0 {
			t.Fatalf("no configuration hash on the engine's pods:\n%s", b)
		}
		return string(b[i : i+40])
	}
	if render("") == render("\n# changed\n") {
		t.Error("a changed engine.yaml left the pods' hash as it was")
	}
}
