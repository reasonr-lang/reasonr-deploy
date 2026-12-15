package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tycheg/reasonr-deploy/internal/env"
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
	has("the Keycloak operator", read("apps/01-staging-k8s-keycloak-operator.yaml"), "keycloak-k8s-resources")
	has("Vault", read("apps/02-staging-k8s-vault.yaml"), "chart: vault", "VAULT_DEV_ROOT_TOKEN_ID", "secretKey: vault-token")
	has("Keycloak", read("env/30-keycloak.yaml"), "kind: Keycloak", "startOptimized: false")
	has("the environment's app", read("apps/03-staging-k8s-environment.yaml"), "path: staging/env", "namespace: reasonr-staging-k8s")
	has("PostgreSQL", read("env/10-postgres.yaml"), "kind: Cluster", "postgresql:19-standard-trixie", "name: postgres-reasonr", "cnpg.io/instanceRole: primary")
	has("RustFS", read("env/20-s3.yaml"), "rustfs/rustfs:1.0.7", "key: s3-secret-key")
	engine := read("env/40-engine.yaml")
	has("the engine", engine,
		"argocd.argoproj.io/hook: Sync", "- migrate",
		"name: engine-api", "replicas: 2", "name: engine-timers-dispatch", "- timers,dispatch",
		"image: ghcr.io/acme/acme-app-app:1.0.0",
		"value: postgres://acme:$(SECRET_POSTGRES_PASSWORD)@postgres:5432/acme",
		"key: postgres-password", "path: /readyz", "maxUnavailable: 0")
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
		if strings.Contains(a, "operator") || strings.Contains(a, "cnpg") {
			t.Errorf("a preview installs an operator: %s", a)
		}
	}
	if kc, err := os.ReadFile(filepath.Join(out, "env/30-keycloak.yaml")); err != nil || !strings.Contains(string(kc), "externalName: keycloak.reasonr-staging-k8s.svc.cluster.local") {
		t.Errorf("the preview's Keycloak: %v\n%s", err, kc)
	}
}
