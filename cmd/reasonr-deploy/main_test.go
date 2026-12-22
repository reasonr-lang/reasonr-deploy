package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// platform is a copy of the checks' test platform.
func platform(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../../internal/check/testdata/platform")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func deploy(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut strings.Builder
	code := run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// TestCommands: reasonr-deploy checks the platform's environments, renders
// one on hosts and one on Kubernetes (with its parts on hosts, a preview, a
// restore), lists what the engine needs, makes the secrets and prints the
// Kubernetes ones.
func TestCommands(t *testing.T) {
	t.Setenv("ACME_PG_PASSWORD", "pg")
	t.Setenv("ACME_VAULT_TOKEN", "vt")
	t.Setenv("ACME_S3_ACCESS", "s3a")
	t.Setenv("ACME_S3_SECRET", "s3s")
	t.Setenv("ACME_CH_PASSWORD", "ch")
	root := platform(t)
	code, out, errOut := deploy(t, "-C", root, "check", "staging")
	if code != 0 || !strings.Contains(out, "staging: ok (") {
		t.Fatalf("check staging: %d\n%s%s", code, out, errOut)
	}
	code, out, _ = deploy(t, "check", "-C", root)
	for _, name := range []string{"staging", "staging-k8s", "analytics"} {
		if !strings.Contains(out, name+": ") {
			t.Fatalf("check of every environment, no %s: %d\n%s", name, code, out)
		}
	}
	if code, _, errOut := deploy(t, "check", "-C", root, "nowhere"); code != 1 || errOut == "" {
		t.Fatalf("check of an environment not there: %d %s", code, errOut)
	}

	hosts := filepath.Join(t.TempDir(), "staging")
	if code, out, errOut := deploy(t, "render", "-C", root, "-o", hosts, "staging"); code != 0 || !strings.Contains(out, "inventory.yml") {
		t.Fatalf("render staging: %d\n%s%s", code, out, errOut)
	}
	kube := filepath.Join(t.TempDir(), "k8s")
	code, out, errOut = deploy(t, "render", "-C", root, "-o", kube, "--repo", "https://git.example/acme/gitops", "--path", "envs/staging",
		"--image", "ghcr.io/acme/acme-app:1.0.0-abc", "analytics-k8s")
	if code != 0 || out == "" {
		t.Fatalf("render analytics-k8s: %d\n%s%s", code, out, errOut)
	}
	if code, out, errOut := deploy(t, "render", "-C", root, "--preview", "pr-7", "analytics-k8s"); code != 0 || !strings.Contains(out, "analytics-k8s-pr-7") {
		t.Fatalf("render a preview: %d\n%s%s", code, out, errOut)
	}
	if code, out, errOut := deploy(t, "render", "-C", root, "analytics-cluster"); code != 0 || !strings.Contains(out, filepath.Join(".deploy", "analytics-cluster", "argocd", "root.yaml")) {
		t.Fatalf("render into the platform's .deploy: %d\n%s%s", code, out, errOut)
	}
	// a restore keeps plan 0042's rules: every store to one point
	if code, _, errOut := deploy(t, "render", "-C", root, "--restore-from", "analytics-k8s", "--preview", "restore", "analytics-k8s"); code != 1 || !strings.Contains(errOut, "(rule 1)") {
		t.Fatalf("render --restore-from: %d %s", code, errOut)
	}
	// an environment the checks refuse is not rendered
	if code, _, errOut := deploy(t, "render", "-C", root, "staging-k8s"); code != 1 || !strings.Contains(errOut, "the platform does not use it") {
		t.Fatalf("render of a refused environment: %d %s", code, errOut)
	}
	for _, args := range [][]string{{"render", "-C", root}, {"render", "-C", root, "nowhere"}, {"render", "-C", root, "--restore-from", "nowhere", "analytics-k8s"}} {
		if code, _, _ := deploy(t, args...); code == 0 {
			t.Errorf("reasonr-deploy %v passed", args)
		}
	}

	if code, out, errOut := deploy(t, "needs", "-C", root, "staging"); code != 0 || !strings.Contains(out, ": ") {
		t.Fatalf("needs: %d\n%s%s", code, out, errOut)
	}
	if code, out, errOut := deploy(t, "secrets", "-C", root, "staging"); code != 0 {
		t.Fatalf("secrets: %d\n%s%s", code, out, errOut)
	}
	if code, out, errOut := deploy(t, "secrets", "-C", root, "--kubernetes", "--preview", "pr-7", "analytics-k8s"); code != 0 || !strings.Contains(out, "kind: Secret") {
		t.Fatalf("secrets --kubernetes: %d\n%s%s", code, out, errOut)
	}
	for _, args := range [][]string{{"needs", "-C", root}, {"needs", "-C", root, "nowhere"}, {"secrets", "-C", root}, {"secrets", "-C", root, "nowhere"},
		{"image", "-C", root}, {"image", "-C", root, "nowhere"}, {"restore", "-C", root}, {"drill", "-C", root, "nowhere"}} {
		if code, _, _ := deploy(t, args...); code != 2 {
			t.Errorf("reasonr-deploy %v: %d", args, code)
		}
	}
	// a restore on Kubernetes needs the GitOps repository
	t.Setenv("GITOPS_URL", "")
	if code, out, errOut := deploy(t, "drill", "-C", root, "analytics-k8s"); code == 0 || !strings.Contains(out+errOut, "drill") {
		t.Fatalf("drill without GITOPS_URL: %d\n%s%s", code, out, errOut)
	}
}

// TestUsage: the commands, an unknown one refused.
func TestUsage(t *testing.T) {
	if code, _, errOut := deploy(t); code != 2 || !strings.Contains(errOut, "reasonr-deploy checks and renders") {
		t.Fatalf("no command: %d %s", code, errOut)
	}
	if code, out, _ := deploy(t, "help"); code != 0 || !strings.Contains(out, "render") {
		t.Fatalf("help: %d %s", code, out)
	}
	if code, _, errOut := deploy(t, "fly"); code != 2 || !strings.Contains(errOut, `unknown command "fly"`) {
		t.Fatalf("an unknown command: %d %s", code, errOut)
	}
}

// TestProbe: reasonr-deploy probe loads the environment's probe, runs it
// for its time against the API and prints its report; one without its
// url or requests is refused.
func TestProbe(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"ok":true}`) }))
	defer api.Close()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "probe.yaml")
	if err := os.WriteFile(cfg, []byte("url: http://unused\nrate: 50\nrequests:\n  - { method: GET, path: /api/health, expect: ok }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := deploy(t, "probe", "--config", cfg, "--url", api.URL, "--duration", "300ms")
	if code != 0 || !strings.Contains(out, "{") {
		t.Fatalf("probe: %d\n%s%s", code, out, errOut)
	}
	bad := filepath.Join(dir, "bad.yaml")
	_ = os.WriteFile(bad, []byte("rate: 1\n"), 0o644)
	if code, _, errOut := deploy(t, "probe", "--config", bad); code != 2 || !strings.Contains(errOut, "needs its url and requests") {
		t.Fatalf("a probe without url: %d %s", code, errOut)
	}
	if code, _, _ := deploy(t, "probe", "--nope"); code != 2 {
		t.Fatal("an unknown flag")
	}
}
