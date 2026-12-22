package restore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

var now = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

// load makes a platform with one environment of the engine configuration
// config and loads it.
func load(t *testing.T, config string) *env.Environment {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "deploy", "environments", "staging")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	description := `deploy: kubernetes
artifact: {image: "acme:1.0.0"}
engine:
  config: engine.yaml
  env:
    REASONR_DSN: "postgres://acme:${secrets.pg}@${connections.postgres}/acme"
    REASONR_AUDIT_DSN: "postgres://acme:${secrets.pg}@${connections.postgres}/audit"
    REASONR_OTHER_DSN: "postgres://acme:${secrets.pg}@db.example.com/other"
dependencies:
  postgres: {placement: kubernetes, version: "19"}
`
	for name, text := range map[string]string{"environment.yaml": description, "engine.yaml": config} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e, err := env.Load(root, "staging")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

const twoStores = `stores:
  main: {type: postgres, dsn_env: REASONR_DSN}
  audit: {type: postgres, dsn_env: REASONR_AUDIT_DSN}
crypto: {forget_log: audit}
tenants: {acme: {}, beta: {}}
`

// TestPlan: every store to the point given, the journal replayed from it
// at the environment's own journal; to the latest the journal goes back by
// the margin.
func TestPlan(t *testing.T) {
	e := load(t, twoStores)
	p, err := Make(e, "2026-12-14T10:00:00Z", now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.Stores, ",") != "audit,main" || p.Journal != "audit" || p.JournalEnv != "REASONR_AUDIT_DSN" ||
		!p.Since.Equal(p.To) || strings.Join(p.Tenants, ",") != "acme,beta" {
		t.Fatalf("the plan: %+v", p)
	}
	latest, err := Make(e, "", now)
	if err != nil || !latest.To.IsZero() || !latest.Since.Equal(now.Add(-Margin)) {
		t.Fatalf("to the latest: %+v %v", latest, err)
	}
}

// TestPlanRefuses: the three rules.
func TestPlanRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ config, to, want string }{
		"mongodb":          {"stores:\n  main: {type: mongodb, dsn_env: REASONR_DSN}\ncrypto: {forget_log: main}\n", "", "rule 1"},
		"another postgres": {"stores:\n  main: {type: postgres, dsn_env: REASONR_DSN}\n  other: {type: postgres, dsn_env: REASONR_OTHER_DSN}\ncrypto: {forget_log: main}\n", "", "rule 1"},
		"no journal":       {"stores:\n  main: {type: postgres, dsn_env: REASONR_DSN}\n", "", "rule 2"},
		"aged out":         {twoStores, "2026-10-01T00:00:00Z", "rule 3"},
		"the future":       {twoStores, "2026-12-15T00:00:00Z", "future"},
		"not a time":       {twoStores, "yesterday", "RFC 3339"},
	} {
		_, err := Make(load(t, tc.config), tc.to, now)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
