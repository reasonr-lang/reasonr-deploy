package render

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tycheg/reasonr-deploy/internal/env"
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
