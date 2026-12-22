// Package restore plans a restore of an environment from its backups
// (plan 0042 §8) and keeps its three rules:
//
//  1. every store to one point in time: the stores must all be the
//     environment's PostgreSQL, whose databases its backup restores to one
//     point; a store elsewhere has no backup to that point, and the plan
//     refuses it;
//  2. the forget journal is replayed from its latest point, the
//     environment's own, before any traffic: the plan names the journal's
//     store and the time to replay from;
//  3. old backups age out: a point older than the retention is refused.
package restore

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// Retention is how far back the backups reach (CloudNativePG's
// retentionPolicy, the bucket's lock).
const Retention = 30 * 24 * time.Hour

// Margin is how much earlier than a restore to the latest point the
// journal is replayed from: the WAL archived last may be that old.
const Margin = time.Hour

// Plan is a restore of an environment.
type Plan struct {
	To      time.Time // the point; zero — the latest
	Since   time.Time // the forget journal is replayed from it
	Stores  []string  // the engine's stores, all to To
	Journal string    // the forget journal's store (crypto.forget_log)
	// JournalEnv is the variable of the journal store's address
	// (dsn_env): the replay reads the journal through it at the
	// environment backed up, at its latest point.
	JournalEnv string
	Tenants    []string
}

type config struct {
	Stores map[string]struct {
		Type   string `yaml:"type"`
		DSNEnv string `yaml:"dsn_env"`
	} `yaml:"stores"`
	Crypto struct {
		ForgetLog string `yaml:"forget_log"`
	} `yaml:"crypto"`
	Tenants map[string]any `yaml:"tenants"`
}

// Make plans the restore of e to the point to ("" — the latest) at now.
func Make(e *env.Environment, to string, now time.Time) (*Plan, error) {
	p := &Plan{Since: now.Add(-Margin)}
	if to != "" {
		t, err := time.Parse(time.RFC3339, to)
		if err != nil {
			return nil, fmt.Errorf("the point %q: RFC 3339, e.g. 2026-12-14T10:00:00Z", to)
		}
		if t.After(now) {
			return nil, fmt.Errorf("the point %s is in the future", to)
		}
		if now.Sub(t) > Retention {
			return nil, fmt.Errorf("the point %s is older than the backups' %d days: they aged out (rule 3)", to, int(Retention.Hours()/24))
		}
		p.To, p.Since = t, t
	}
	data, err := os.ReadFile(e.ConfigFile())
	if err != nil {
		return nil, err
	}
	var c config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%s: %v", e.ConfigFile(), err)
	}
	pg := e.Dependencies["postgres"]
	for name, s := range c.Stores {
		if s.Type != "postgres" || pg == nil {
			return nil, fmt.Errorf("the store %s (%s) has no backup to the point the others go to (rule 1)", name, s.Type)
		}
		if v, ok := e.Engine.Env[s.DSNEnv]; !ok || !strings.Contains(v, "${connections.postgres}") {
			return nil, fmt.Errorf("the store %s is not the environment's PostgreSQL (%s): its backup goes to another point (rule 1)", name, s.DSNEnv)
		}
		p.Stores = append(p.Stores, name)
	}
	sort.Strings(p.Stores)
	p.Journal = c.Crypto.ForgetLog
	if p.Journal == "" {
		return nil, fmt.Errorf("the configuration keeps no forget journal (crypto.forget_log): a restore would bring the forgotten back (rule 2)")
	}
	p.JournalEnv = c.Stores[p.Journal].DSNEnv
	for t := range c.Tenants {
		p.Tenants = append(p.Tenants, t)
	}
	if len(p.Tenants) == 0 {
		p.Tenants = []string{"default"}
	}
	sort.Strings(p.Tenants)
	return p, nil
}

// String is the plan as the restore prints it.
func (p *Plan) String() string {
	to := "the latest point"
	if !p.To.IsZero() {
		to = p.To.Format(time.RFC3339)
	}
	return fmt.Sprintf("to %s: the stores %s; the forget journal (%s) replayed from %s; the tenants %s",
		to, strings.Join(p.Stores, ", "), p.Journal, p.Since.Format(time.RFC3339), strings.Join(p.Tenants, ", "))
}
