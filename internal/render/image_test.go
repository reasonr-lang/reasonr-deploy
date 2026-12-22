package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// TestAppContext: with tenants of several models the engine's image holds
// the model's sources, its reasonr.yaml and each module it requires (a
// replace's directory here), their paths in REASONR_MODULES; its name is
// the artifact's with -app.
func TestAppContext(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("model/reasonr.yaml", "module: acme\nrequires:\n  example.org/auth: v1.0.0\nreplace:\n  example.org/auth: ../auth\n")
	write("model/src/m.rr", "role clerk\n")
	write("model/src/.git/HEAD", "ref\n")
	write("auth/user.rr", "role user\n")
	write("engine.yaml", "tenants:\n  default: {}\n  acme: { extension: acme }\n")
	e := &env.Environment{Name: "staging-k8s", Root: root, Dir: root, Engine: env.Engine{Config: "engine.yaml"},
		Artifact: env.Artifact{Image: "ghcr.io/acme/acme:1.0.0", Model: "model/src"}}
	dir := filepath.Join(root, ".deploy", "image")
	if err := AppContext(e, dir); err != nil {
		t.Fatal(err)
	}
	df, _ := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	for _, want := range []string{"FROM ghcr.io/acme/acme:1.0.0", "COPY model /model", "COPY modules/0 /modules/0", "ENV REASONR_MODULES=example.org/auth=/modules/0"} {
		if !strings.Contains(string(df), want) {
			t.Errorf("the Dockerfile has no %q:\n%s", want, df)
		}
	}
	for _, f := range []string{"model/m.rr", "model/reasonr.yaml", "modules/0/user.rr"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("the context has no %s", f)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "model", ".git")); err == nil {
		t.Error("the context copied .git")
	}
	if got := AppImage(e); got != "ghcr.io/acme/acme-app:1.0.0" {
		t.Errorf("the image: %s", got)
	}
	// a module not downloaded is named
	write("model/reasonr.yaml", "module: acme\nrequires:\n  example.org/gone: v2.0.0\n")
	t.Setenv("REASONR_MODCACHE", filepath.Join(root, "cache"))
	if err := AppContext(e, dir); err == nil || !strings.Contains(err.Error(), "example.org/gone@v2.0.0 is not in the module cache") {
		t.Fatalf("a module not in the cache: %v", err)
	}
	// a replaced module is its directory, relative to the project or absolute
	abs := filepath.Join(root, "elsewhere")
	write("model/reasonr.yaml", "module: acme\nrequires:\n  example.org/a: v1.0.0\n  example.org/b: v1.0.0\nreplace:\n  example.org/a: ../auth\n  example.org/b: "+abs+"\n")
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	if mods, err := Modules(filepath.Join(root, "model", "src")); err != nil || len(mods) != 2 || mods[0].Dir != filepath.Join(root, "auth") || mods[1].Dir != abs {
		t.Fatalf("the replaced modules: %+v %v", mods, err)
	}
	// a compiled engine holds one model's program
	write("model/reasonr.yaml", "module: acme\n")
	e.Artifact.Compiled = "components.yaml"
	if err := AppContext(e, dir); err == nil || !strings.Contains(err.Error(), "a compiled engine holds one model's program") {
		t.Fatalf("compiled with several models: %v", err)
	}
}

// TestAnsibleRestore: the restore's playbook names the project beside, the
// point, the journal's replay and the tenants it verifies.
func TestAnsibleRestore(t *testing.T) {
	out := t.TempDir()
	file, err := AnsibleRestore(out, "drill", "2026-12-22T10:00:00Z", "2026-12-21T10:00:00Z", "REASONR_DSN", []string{"default", "acme"}, true, "make check")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(file)
	for _, want := range []string{"reasonr.platform.restore", "into: drill", "to: \"2026-12-22T10:00:00Z\"", "journal_env: REASONR_DSN", "- acme", "drill: true", "check: make check"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the playbook has no %q:\n%s", want, b)
		}
	}
}
