package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// TestImageExtension: the image holds the program of the one model the
// tenants use, the sources when they use several.
func TestImageExtension(t *testing.T) {
	for _, c := range []struct {
		config string
		ext    string
		one    bool
	}{
		{"engine: stateless\n", "", true},
		{"tenants:\n  default: {}\n  demo: {demo: true}\n", "", true},
		{"tenants:\n  acme: {extension: acme}\n", "acme", true},
		{"tenants:\n  default: {}\n  acme: {extension: acme}\n", "", false},
	} {
		ext, one := imageExtension([]byte(c.config))
		if ext != c.ext || one != c.one {
			t.Errorf("%q: %q %v, want %q %v", c.config, ext, one, c.ext, c.one)
		}
	}
	if got := imageModel([]byte("tenants:\n  default: {}\n  acme: {extension: acme}\n")); got != "/model" {
		t.Errorf("several models: %s", got)
	}
}

// TestAppContextProgram: the image's build holds the model's program and
// no sources; the engine starts from /model.rrm.
func TestAppContextProgram(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "model", "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "engine.yaml"), []byte("tenants:\n  acme: {extension: acme}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := &env.Environment{Name: "staging", Dir: root, Root: root,
		Artifact: env.Artifact{Image: "ghcr.io/acme/engine:1.0.0", Model: "model/src"}, Engine: env.Engine{Config: "engine.yaml"}}
	built := ""
	defer func(b func(string, string, string) error) { BuildProgram = b }(BuildProgram)
	BuildProgram = func(dir, ext, out string) error {
		built = dir + " " + ext
		return os.WriteFile(out, []byte("program"), 0o644)
	}
	dir := filepath.Join(root, ".deploy", "staging-image")
	if err := AppContext(e, dir); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "model/src") + " acme"; built != want {
		t.Errorf("built %q, want %q", built, want)
	}
	df, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(df); !strings.Contains(s, "FROM ghcr.io/acme/engine:1.0.0\nCOPY model.rrm /model.rrm\n") || strings.Contains(s, "REASONR_MODULES") {
		t.Errorf("Dockerfile:\n%s", s)
	}
	if _, err := os.Stat(filepath.Join(dir, "model")); !os.IsNotExist(err) {
		t.Errorf("the sources are in the image's build: %v", err)
	}
}

// TestAppContextCompiled: with artifact.compiled the image's build holds
// the program compiled to Go, the stripped model file and the manifest;
// the engine is built anew by the manifest's version and replaces the
// image's (compiler plan 0055).
func TestAppContextCompiled(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{
		"engine.yaml":            "tenants:\n  default: {}\n",
		"engine/components.yaml": "module: example.com/acme/engine\nengine: github.com/reasonr-lang/reasonr-engine v0.7.11\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e := &env.Environment{Name: "staging", Dir: root, Root: root, Engine: env.Engine{Config: "engine.yaml"},
		Artifact: env.Artifact{Image: "acme-engine:1.0.0", Model: "model/src", Entrypoint: "/acme-engine", Compiled: "engine/components.yaml"}}
	defer func(b func(string, string, string, string) error) { BuildCompiled = b }(BuildCompiled)
	BuildCompiled = func(dir, ext, goDir, out string) error {
		if err := os.MkdirAll(goDir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(goDir, "zz_c1_0000.go"), []byte("package vm\n"), 0o644); err != nil {
			return err
		}
		return os.WriteFile(out, []byte("stripped"), 0o644)
	}
	dir := filepath.Join(root, ".deploy", "staging-image")
	if err := AppContext(e, dir); err != nil {
		t.Fatal(err)
	}
	df, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"RUN go install github.com/reasonr-lang/reasonr-engine/cmd/reasonr-build@v0.7.11\n",
		"reasonr-build -f components.yaml --compiled compiled -o /engine\n",
		"FROM acme-engine:1.0.0\nCOPY --from=build /engine /acme-engine\nCOPY model.rrm /model.rrm\n",
	} {
		if !strings.Contains(string(df), want) {
			t.Errorf("Dockerfile has no %q:\n%s", want, df)
		}
	}
	for _, f := range []string{"model.rrm", "components.yaml", "compiled/zz_c1_0000.go"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Error(err)
		}
	}
}
