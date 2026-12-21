// Package render turns an environment's description into what applies it.
// The Ansible ways (compose, systemd) get an inventory with a group per
// part, the variables of each part (its mode, version, the connections it
// gives and takes) and a playbook of the collection reasonr.platform's
// roles; Ansible run by the pipeline applies them.
package render

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// refRe is a reference in engine.env.
var refRe = regexp.MustCompile(`\$\{(connections|secrets)\.([A-Za-z0-9_-]+)\}`)

// Ports are where each part listens on its host.
var Ports = map[string]int{
	"postgres": 5432,
	"mongodb":  27017,
	// ClickHouse's native protocol: not its 9000, the S3's on a shared host.
	"clickhouse": 9010,
	"kafka":      9092,
	"vault":      8200,
	"keycloak":   8180,
	"s3":         9000,
	"engine":     8080,
	// The monitoring's OpenTelemetry collector: the engine's traces by OTLP over HTTP.
	"monitoring": 4318,
	// Presidio's analyzer (compiler plan 0054): POST /analyze.
	"presidio": 5002, // the analyzer listens on 3000 in its image; 3000 is Grafana's on a monitoring host
}

// Secret is a reference in secrets.yaml: the value comes from the
// controller's environment, a file, or Vault, never from the repository.
type Secret struct {
	Env   string `yaml:"env"`
	File  string `yaml:"file"`
	Vault string `yaml:"vault"` // path#key
	// Generate is how reasonr-deploy secrets makes the file when it is
	// missing (a local or a scratch environment): random (24 random bytes
	// in hex), key32 (32 random bytes in base64: the session's key) or p256
	// (an EC P-256 private key, PKCS #8 PEM: the engine's key for its
	// integrations).
	Generate string `yaml:"generate"`

	file string // File resolved against the platform
}

// lookup is the Ansible expression that reads a secret.
func (s Secret) lookup() (string, error) {
	if s.file == "" {
		s.file = s.File
	}
	switch {
	case s.Env != "":
		return fmt.Sprintf("{{ lookup('ansible.builtin.env', '%s') }}", s.Env), nil
	case s.File != "" && s.Generate != "":
		return fmt.Sprintf("{{ lookup('ansible.builtin.file', '%s') }}", s.file), nil
	case s.File != "":
		// A file a role writes (Vault's token) is missing until it runs.
		return fmt.Sprintf("{{ lookup('ansible.builtin.file', '%s', errors='ignore') | default('', true) }}", s.file), nil
	case s.Vault != "":
		path, key, _ := strings.Cut(s.Vault, "#")
		return fmt.Sprintf("{{ lookup('community.hashi_vault.vault_kv2_get', '%s').secret['%s'] }}", path, key), nil
	}
	return "", fmt.Errorf("a secret names env, file or vault")
}

// value reads a secret here and now: from the environment or the file.
func (s Secret) value() (string, error) {
	switch {
	case s.Env != "":
		v, ok := os.LookupEnv(s.Env)
		if !ok {
			return "", fmt.Errorf("$%s is not set", s.Env)
		}
		return v, nil
	case s.File != "":
		data, err := os.ReadFile(s.file)
		if err != nil {
			return "", fmt.Errorf("%v (reasonr-deploy secrets makes the generated ones)", err)
		}
		return strings.TrimRight(string(data), "\n"), nil
	case s.Vault != "":
		return "", fmt.Errorf("a secret in Vault reaches Kubernetes by an operator, not by reasonr-deploy")
	}
	return "", fmt.Errorf("a secret names env, file or vault")
}

// Secrets reads the environment's secrets.yaml.
func Secrets(e *env.Environment) (map[string]Secret, error) {
	data, err := os.ReadFile(filepath.Join(e.Dir, "secrets.yaml"))
	if os.IsNotExist(err) {
		return map[string]Secret{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s map[string]Secret
	if err := yaml.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("secrets.yaml: %v", err)
	}
	for k, v := range s {
		v.file = e.Path(v.File)
		s[k] = v
	}
	return s, nil
}

// Generate makes the files of the secrets marked generate that are
// missing, each a random value readable by the user alone; it returns the
// files made.
func Generate(e *env.Environment) ([]string, error) {
	secrets, err := Secrets(e)
	if err != nil {
		return nil, err
	}
	var made []string
	for _, name := range sortedKeys(secrets) {
		s := secrets[name]
		if s.Generate == "" || s.file == "" {
			continue
		}
		if _, err := os.Stat(s.file); err == nil {
			continue
		}
		var value []byte
		switch s.Generate {
		case "random":
			buf := make([]byte, 24)
			if _, err := rand.Read(buf); err != nil {
				return nil, err
			}
			value = []byte(hex.EncodeToString(buf))
		case "key32":
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				return nil, err
			}
			value = []byte(base64.StdEncoding.EncodeToString(buf))
		case "p256":
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				return nil, err
			}
			der, err := x509.MarshalPKCS8PrivateKey(key)
			if err != nil {
				return nil, err
			}
			value = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		default:
			return nil, fmt.Errorf("secrets.yaml %s: generate %q: random, key32 or p256", name, s.Generate)
		}
		if err := os.MkdirAll(filepath.Dir(s.file), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(s.file, value, 0o600); err != nil {
			return nil, err
		}
		made = append(made, s.file)
	}
	return made, nil
}

func sortedKeys(m map[string]Secret) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Connection is the address a part gives its users: a placed one by its
// name and port (the name resolves to its host through extra_hosts, so an
// environment's engine.yaml names it the same on any host); a managed one's
// address is declared.
func Connection(e *env.Environment, part string) string {
	if d := e.Dependencies[part]; d != nil && d.Placement == env.Managed {
		if c := e.Connections[d.Connection]; c != nil {
			return c.Address
		}
		return ""
	}
	if part != "engine" && e.Dependencies[part] == nil {
		return ""
	}
	// PostgreSQL by Patroni on several hosts: every member, the client
	// finds the primary (target_session_attrs=read-write in the DSN).
	if d := e.Dependencies[part]; d != nil && part == "postgres" && d.Placement == env.Systemd && len(d.Hosts) > 1 {
		var members []string
		// During a major update the serving cluster's first (compiler plan
		// 0046): the new one is read-only to the engine's user until its
		// cutover, then the old one is, and the client turns by itself.
		if d.From != nil {
			for i := range d.From.Hosts {
				members = append(members, fmt.Sprintf("%s-from-%d:%d", part, i+1, Ports[part]))
			}
		}
		for i := range d.Hosts {
			members = append(members, fmt.Sprintf("%s-%d:%d", part, i+1, Ports[part]))
		}
		return strings.Join(members, ",")
	}
	// CloudNativePG of several instances: the headless Service of the
	// serving cluster's instances, every one an address the client tries
	// for the primary (target_session_attrs=read-write) — at once once it
	// is promoted, not after the operator moves its label (compiler plan
	// 0046, D4).
	if d := e.Dependencies[part]; d != nil && part == "postgres" && d.Placement == env.Kubernetes && d.Instances > 1 {
		return fmt.Sprintf("postgres-members:%d", Ports[part])
	}
	// ClickHouse of several servers: every one, the store takes the first
	// that answers (compiler plan 0047, A10).
	if d := e.Dependencies[part]; d != nil && part == "clickhouse" {
		var members []string
		switch {
		case d.Placement == env.Kubernetes && d.Instances > 1:
			for i := range d.Instances {
				members = append(members, fmt.Sprintf("clickhouse-%d.clickhouse-members:9000", i))
			}
		case d.Placement == env.Compose && d.Instances > 1:
			for i := range d.Instances {
				members = append(members, fmt.Sprintf("clickhouse:%d", Ports[part]+i))
			}
		case d.Placement == env.Systemd && len(d.Hosts) > 1:
			for i := range d.Hosts {
				members = append(members, fmt.Sprintf("clickhouse-%d:%d", i+1, Ports[part]))
			}
		}
		if len(members) > 0 {
			return strings.Join(members, ",")
		}
	}
	return fmt.Sprintf("%s:%d", part, Ports[part])
}

// ExtraHosts maps the placed parts' names and the environment's domains to
// their hosts' addresses: what every container of the environment resolves.
func ExtraHosts(e *env.Environment) []string {
	if e.Inventory == nil {
		return nil
	}
	addr := func(hosts []string) string {
		if len(hosts) == 0 {
			return ""
		}
		return e.Inventory.Hosts[hosts[0]].Address
	}
	var out []string
	for _, name := range e.Names() {
		d := e.Dependencies[name]
		if d.Placement == env.Compose || d.Placement == env.Systemd {
			if a := addr(d.Hosts); a != "" {
				out = append(out, name+":"+a)
			}
			// A part on several hosts: each by <part>-<i> too.
			if len(d.Hosts) > 1 {
				for i, h := range d.Hosts {
					out = append(out, fmt.Sprintf("%s-%d:%s", name, i+1, e.Inventory.Hosts[h].Address))
				}
			}
			// A major update's serving cluster: each by <part>-from-<i>.
			if f := d.From; f != nil && d.Placement == env.Systemd {
				for i, h := range f.Hosts {
					out = append(out, fmt.Sprintf("%s-from-%d:%s", name, i+1, e.Inventory.Hosts[h].Address))
				}
			}
		}
	}
	engineAt := addr(e.Engine.Hosts)
	if b := e.Balancer; b != nil {
		// The engine is reached through its balancer (compiler plan 0046).
		engineAt = b.Address
		if engineAt == "" {
			engineAt = addr(b.Hosts)
		}
	}
	if a := engineAt; a != "" {
		out = append(out, "engine:"+a)
		if h := hostOf(e.Domains.App); h != "" {
			out = append(out, h+":"+a)
		}
	}
	if d := e.Dependencies["keycloak"]; d != nil {
		if h, a := hostOf(e.Domains.SSO), addr(d.Hosts); h != "" && a != "" {
			out = append(out, h+":"+a)
		}
	}
	return out
}

// Process is one of the engine's processes on a host: a role, or one
// instance of an api role behind the balancer, each on a port of its own.
type Process struct {
	Name   string `yaml:"name"`   // engine-api-1: the Compose service and the unit (reasonr-<name>)
	Roles  string `yaml:"roles"`  // --roles; "all" — every role
	Listen string `yaml:"listen"` // --listen; "" — the configuration's address
	// Metrics is its --metrics-listen on Linux services, where the
	// processes of a host share its ports: telemetry.metrics.listen's port
	// plus its number; "" — the configuration's.
	Metrics  string `yaml:"metrics"`
	Port     int    `yaml:"port"`     // where its /readyz answers on the host
	API      bool   `yaml:"api"`      // it serves the API
	Replicas int    `yaml:"replicas"` // Compose's replicas of a role that does not serve the API
	// Hosts are the hosts it runs on.
	Hosts []string `yaml:"hosts"`
	// State: an instance of the role with state (compiler plan 0046): its
	// directory outlives it (Compose: the volume Volume; Linux services:
	// its StateDirectory); Env its number and directory.
	State  bool              `yaml:"state"`
	Volume string            `yaml:"volume"`
	Env    map[string]string `yaml:"env"`
}

// Processes are the engine's processes on each host, in the order they
// restart one at a time (compiler plan 0046): without a balancer a role
// each, the API at the configuration's 8080; with one, an api role's
// instances on 18081 and on, the balancer before them.
func Processes(e *env.Environment) []Process {
	roles := e.RoleNames()
	var out []Process
	// The role with state first (compiler plan 0046): its instances one at
	// a time, each caught up before the next; then the others.
	if sr := e.StateRoleName(); sr != "" {
		st, base := e.Engine.State[sr], "engine-"+sr
		if e.Deploy == env.Systemd {
			for i, h := range st.Hosts {
				out = append(out, Process{Name: base, Roles: sr, Listen: fmt.Sprintf(":%d", 8101), Port: 8101, Hosts: []string{h}, State: true,
					Env: map[string]string{"REASONR_ROLE": sr, "REASONR_MEMBER": strconv.Itoa(i + 1), "REASONR_STATE": "/var/lib/reasonr-" + base}})
			}
		} else {
			for i := range e.Engine.Roles[sr] {
				name := fmt.Sprintf("%s-%d", base, i+1)
				out = append(out, Process{Name: name, Roles: sr, Listen: fmt.Sprintf(":%d", 8101+i), Port: 8101 + i, Hosts: e.Engine.Hosts, State: true, Volume: name,
					Env: map[string]string{"REASONR_ROLE": sr, "REASONR_MEMBER": strconv.Itoa(i + 1), "REASONR_STATE": "/var/lib/reasonr"}})
			}
		}
	}
	role := func(key string) map[string]string {
		if e.StateRoleName() == "" {
			return nil
		}
		return map[string]string{"REASONR_ROLE": key}
	}
	for i, r := range roles {
		if _, state := e.Engine.State[r]; state {
			continue
		}
		key := r
		if key == "" {
			key = "all"
		}
		base := "engine-" + strings.ReplaceAll(key, ",", "-")
		n := e.Engine.Roles[r]
		at := len(out)
		switch {
		case env.Serves(r) && e.Balancer != nil:
			for j, port := range env.APIPorts(max(n, 1)) {
				out = append(out, Process{Name: fmt.Sprintf("%s-%d", base, j+1), Roles: key, Listen: fmt.Sprintf(":%d", port), Port: port, API: true})
			}
		case env.Serves(r):
			out = append(out, Process{Name: base, Roles: key, Port: Ports["engine"], API: true})
		default:
			// A process without the api role serves its health at a port of
			// its own (several on one host).
			out = append(out, Process{Name: base, Roles: key, Listen: fmt.Sprintf(":%d", 8081+i), Port: 8081 + i, Replicas: max(n, 1)})
		}
		for j := at; j < len(out); j++ {
			out[j].Hosts, out[j].Env = e.Engine.Hosts, role(key)
			if env.Gateway(r) {
				// A gateway (compiler plan 0049) serves the API at its own
				// port and forwards its writes to the engine's.
				if out[j].Env == nil {
					out[j].Env = map[string]string{}
				}
				out[j].Env["REASONR_GATEWAY_API"] = fmt.Sprintf("http://engine:%d", Ports["engine"])
			}
		}
	}
	if e.Deploy == env.Systemd {
		config, _ := os.ReadFile(e.ConfigFile())
		if mp := MetricsPort(config); mp > 0 {
			for k := range out {
				out[k].Metrics = fmt.Sprintf(":%d", mp+k)
			}
		}
	}
	return out
}

// StateMembers are the instances of the role with state as every engine
// process reaches them: "1=engine-node-1,…" in Compose (its services),
// "1=10.0.0.1,…" on Linux services (its hosts' addresses); "" — no role
// with state.
func StateMembers(e *env.Environment) string {
	var parts []string
	for _, p := range Processes(e) {
		if !p.State {
			continue
		}
		host := p.Name
		if e.Deploy == env.Systemd {
			host = e.Inventory.Hosts[p.Hosts[0]].Address
		}
		parts = append(parts, p.Env["REASONR_MEMBER"]+"="+host)
	}
	return strings.Join(parts, ",")
}

func hostOf(u string) string {
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	if i := strings.IndexAny(u, ":/"); i >= 0 {
		u = u[:i]
	}
	return u
}

// Ansible writes the inventory, the variables and the playbook of an
// environment deployed by Ansible into out.
func Ansible(e *env.Environment, out string) ([]string, error) {
	// A Kubernetes environment's parts on hosts (C2) are Ansible's too: its
	// playbook places them and not the engine.
	hostedOnly := e.Deploy == env.Kubernetes
	if e.Deploy != env.Compose && e.Deploy != env.Systemd && !hostedOnly {
		return nil, fmt.Errorf("the environment deploys by %s, not by Ansible", e.Deploy)
	}
	secrets, err := Secrets(e)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(out, "group_vars"), 0o755); err != nil {
		return nil, err
	}
	// The inventory: every host, a group per part placed on hosts.
	groups := map[string][]string{}
	if !hostedOnly {
		groups["engine"] = e.Engine.Hosts
		// The hosts of the role with state run the engine too.
		if sr := e.StateRoleName(); sr != "" {
			for _, h := range e.Engine.State[sr].Hosts {
				if !slices.Contains(groups["engine"], h) {
					groups["engine"] = append(slices.Clone(groups["engine"]), h)
				}
			}
		}
		if e.Balancer != nil {
			groups["balancer"] = e.Balancer.Hosts
		}
	}
	for _, name := range e.Names() {
		d := e.Dependencies[name]
		if d.Placement == env.Compose || d.Placement == env.Systemd {
			groups[name] = d.Hosts
		}
	}
	all := map[string]any{}
	hostVars := map[string]any{}
	var hostNames []string
	for h := range e.Inventory.Hosts {
		hostNames = append(hostNames, h)
	}
	sort.Strings(hostNames)
	for _, h := range hostNames {
		host := e.Inventory.Hosts[h]
		v := map[string]any{"ansible_host": host.Address, "reasonr_address": host.Address}
		if e.Deploy == env.Systemd || hostedOnly {
			// The address the parts listen at (autobase's too): the
			// inventory's, not the first private one a host has.
			v["bind_address"] = host.Address
		}
		if host.User != "" {
			v["ansible_user"] = host.User
		}
		if host.Port != 0 {
			v["ansible_port"] = host.Port
		}
		if host.SSH != "" {
			h, p, _ := strings.Cut(host.SSH, ":")
			v["ansible_host"] = h
			if p != "" {
				v["ansible_port"], _ = strconv.Atoi(p)
			}
		}
		if host.Key != "" {
			v["ansible_ssh_private_key_file"] = host.Key
		}
		if host.Jump != "" {
			v["ansible_ssh_common_args"] = jumpArgs(host)
		}
		hostVars[h] = v
	}
	children := map[string]any{}
	for g, hs := range groups {
		members := map[string]any{}
		for _, h := range hs {
			members[h] = nil
		}
		children["reasonr_"+g] = map[string]any{"hosts": members}
	}
	// PostgreSQL as Linux services is a Patroni cluster by autobase
	// (vitabaks.autobase): its groups, the first host the master.
	pgPatroni := false
	if d := e.Dependencies["postgres"]; d != nil && d.Placement == env.Systemd && len(d.Hosts) > 0 {
		pgPatroni = true
		set := func(hs []string) map[string]any {
			m := map[string]any{}
			for _, h := range hs {
				m[h] = nil
			}
			return map[string]any{"hosts": m}
		}
		etcd := d.Etcd
		if len(etcd) == 0 {
			etcd = etcdHosts(e, d.Hosts)
		}
		children["etcd_cluster"] = set(etcd)
		if f := d.From; f != nil {
			// A major update's serving cluster (compiler plan 0046).
			children["reasonr_postgres_from"] = set(f.Hosts)
		}
		children["master"] = set(d.Hosts[:1])
		children["replica"] = set(d.Hosts[1:])
		children["postgres_cluster"] = map[string]any{"children": map[string]any{"master": nil, "replica": nil}}
	}
	all["all"] = map[string]any{"hosts": hostVars, "children": children}
	files := []string{}
	write := func(name string, v any, head string) error {
		data, err := yaml.Marshal(v)
		if err != nil {
			return err
		}
		file := filepath.Join(out, name)
		files = append(files, file)
		return os.WriteFile(file, append([]byte(head), data...), 0o644)
	}
	head := fmt.Sprintf("# Rendered by reasonr-deploy from deploy/environments/%s: do not edit.\n", e.Name)
	if err := write("inventory.yml", all, head); err != nil {
		return nil, err
	}

	// The variables: each part's mode and version, the connections.
	vars := map[string]any{
		"reasonr_environment": e.Name,
		"reasonr_artifact":    map[string]any{"image": e.Artifact.Image, "archive": archivePath(e), "sha256": archiveSum(e), "entrypoint": cmpOr(e.Artifact.Entrypoint, "/reasonrd")},
		"reasonr_domains":     map[string]any{"app": e.Domains.App, "sso": e.Domains.SSO},
		"reasonr_tenants":     e.Tenants,
	}
	conns := map[string]any{}
	for _, name := range append(e.Names(), "engine") {
		if a := Connection(e, name); a != "" {
			conns[name] = a
		}
	}
	vars["reasonr_connections"] = conns
	vars["reasonr_extra_hosts"] = ExtraHosts(e)
	roles := map[string]any{}
	for r, n := range e.Engine.Roles {
		key := r
		if key == "" {
			key = "all"
		}
		roles[key] = n
	}
	config, err := os.ReadFile(e.ConfigFile())
	if err != nil {
		return nil, err
	}
	envVars := map[string]any{}
	for k, v := range e.Engine.Env {
		envVars[k] = refRe.ReplaceAllString(v, "{{ reasonr_$1['$2'] }}")
	}
	if m := StateMembers(e); m != "" {
		envVars["REASONR_MEMBERS"] = m
	}
	procs := Processes(e)
	refuse, stopped := int64(0), false
	if m := e.Engine.Migration; m != nil {
		refuse, stopped = m.RefuseRows, m.Stopped
	}
	vars["reasonr_engine"] = map[string]any{
		"refuse_rows": refuse,
		"stopped":     stopped,
		"env":         envVars,
		"mode":        e.Deploy,
		"processes":   procs,
		"after":       e.Engine.After,
		"roles":       roles,
		"config":      string(config),
		"model":       e.Path(e.Artifact.Model),
	}
	if port := MetricsPort(config); port > 0 {
		vars["reasonr_engine"].(map[string]any)["metrics_port"] = port
	}
	mods, err := Modules(e.Path(e.Artifact.Model))
	if err != nil {
		return nil, err
	}
	vars["reasonr_modules"] = mods
	var images []string
	for _, f := range e.Artifact.Files {
		images = append(images, e.Path(f))
	}
	vars["reasonr_images"] = images
	services := map[string]any{}
	for name, svc := range e.Services {
		senv := map[string]any{}
		for k, v := range svc.Env {
			senv[k] = refRe.ReplaceAllString(v, "{{ reasonr_$1['$2'] }}")
		}
		services[name] = map[string]any{"image": svc.Image, "port": svc.Port, "args": svc.Args, "env": senv}
	}
	vars["reasonr_services"] = services
	for _, name := range e.Names() {
		d := e.Dependencies[name]
		v := map[string]any{"mode": d.Placement, "version": d.Version, "instances": max(d.Instances, 1)}
		if d.Server != "" {
			v["server"] = d.Server
		}
		if f := d.From; f != nil && d.Placement == env.Systemd {
			v["from"] = map[string]any{"version": f.Version, "scope": patroniScope(e, f.Cluster)}
		}
		var realms []string
		for _, r := range d.Realms {
			realms = append(realms, e.Path(r))
		}
		if len(realms) > 0 {
			v["realms"] = realms
		}
		if name == "monitoring" {
			monitoringVars(e, d, v)
		}
		vars["reasonr_"+name] = v
	}
	var secretNames []string
	for n := range secrets {
		secretNames = append(secretNames, n)
	}
	sort.Strings(secretNames)
	sv := map[string]any{}
	for _, n := range secretNames {
		l, err := secrets[n].lookup()
		if err != nil {
			return nil, fmt.Errorf("secrets.yaml %s: %v", n, err)
		}
		sv[n] = l
	}
	vars["reasonr_secrets"] = sv
	if b := e.Balancer; b != nil && !hostedOnly {
		var servers []string
		for _, h := range e.Engine.Hosts {
			for _, p := range procs {
				if p.API {
					servers = append(servers, fmt.Sprintf("%s:%d", e.Inventory.Hosts[h].Address, p.Port))
				}
			}
		}
		vars["reasonr_balancer"] = map[string]any{"mode": b.Placement, "version": b.Version, "address": b.Address, "servers": servers}
	}
	if pgPatroni {
		d := e.Dependencies["postgres"]
		v, _ := strconv.Atoi(d.Version)
		vars["postgresql_version"] = v
		vars["patroni_cluster_name"] = patroniScope(e, d.Cluster)
		if f := d.From; f != nil {
			// The cluster beside the serving one takes its etcd as it is.
			var etcd []any
			for _, h := range d.Etcd {
				etcd = append(etcd, map[string]any{"host": e.Inventory.Hosts[h].Address, "port": 2379})
			}
			vars["dcs_exists"] = true
			vars["patroni_etcd_hosts"] = etcd
		}
		vars["postgresql_users"] = []any{map[string]any{"name": "reasonr", "password": "{{ reasonr_secrets['postgres-password'] }}", "flags": "LOGIN"}}
		var dbs []any
		for _, db := range []string{"reasonr", "audit", "keycloak"} {
			dbs = append(dbs, map[string]any{"db": db, "owner": "reasonr", "encoding": "UTF8", "lc_collate": "C.UTF-8", "lc_ctype": "C.UTF-8"})
		}
		vars["postgresql_databases"] = dbs
		vars["with_haproxy_load_balancing"] = false
		vars["pgbouncer_install"] = false
		vars["tls_cert_generate"] = false
		if _, ok := groups["s3"]; ok {
			// The WAL archived by Barman Cloud, as in the other ways (the
			// role postgres installs it).
			vars["postgresql_archive_command"] = fmt.Sprintf("/opt/reasonr/barman/bin/barman-cloud-wal-archive --endpoint-url http://%s --gzip s3://backups/postgres pg%s %%p", Connection(e, "s3"), d.Version)
		}
	}
	if err := write(filepath.Join("group_vars", "all.yml"), vars, head); err != nil {
		return nil, err
	}

	// The playbook: Docker where a part runs in Compose, the dependencies,
	// then Keycloak's realm and the engine, one host at a time.
	// The S3 first: PostgreSQL archives its WAL there from its start.
	order := []string{"s3", "postgres", "mongodb", "clickhouse", "kafka", "vault", "keycloak", "presidio", "monitoring"}
	var plays []map[string]any
	if e.Deploy == env.Systemd || hostedOnly {
		plays = append(plays, map[string]any{
			"name":  "the parts' names",
			"hosts": "all",
			"roles": []string{"reasonr.platform.hosts"},
		})
	}
	if pgPatroni {
		// PostgreSQL's major update (plan 0042 §6): the environment's version
		// above the cluster's running major runs autobase's pg_upgrade first.
		v := e.Dependencies["postgres"].Version
		plays = append(plays, map[string]any{
			"name": "the PostgreSQL cluster's running major", "hosts": "master", "gather_facts": false,
			"tasks": []any{
				map[string]any{"name": "Patroni's state", "ansible.builtin.uri": map[string]any{
					"url": "http://{{ bind_address }}:8008/patroni", "validate_certs": false}, "register": "patroni_state", "failed_when": false, "check_mode": false},
				map[string]any{"name": "Its major, on every member and etcd's", "ansible.builtin.set_fact": map[string]any{
					"reasonr_pg_running": "{{ ((patroni_state.json.server_version | int) // 10000) | string if patroni_state.status | default(0) == 200 else '' }}"},
					"delegate_to": "{{ item }}", "delegate_facts": true, "loop": "{{ groups['postgres_cluster'] | union(groups['etcd_cluster']) }}"},
			},
		})
		plays = append(plays, map[string]any{
			"import_playbook": "vitabaks.autobase.pg_upgrade",
			"when":            fmt.Sprintf("reasonr_pg_running | default('') != '' and reasonr_pg_running | int < %s", v),
			"vars":            map[string]any{"pg_old_version": "{{ reasonr_pg_running }}", "pg_new_version": v},
		})
		// A cluster is made once; then autobase's configuration play takes
		// the description's changes (its making refuses a data directory).
		plays = append(plays,
			map[string]any{"import_playbook": "vitabaks.autobase.deploy_pgcluster", "when": "reasonr_pg_running | default('') == ''"},
			map[string]any{"import_playbook": "vitabaks.autobase.config_pgcluster", "when": "reasonr_pg_running | default('') != ''"})
	}
	if e.Deploy == env.Compose {
		plays = append(plays, map[string]any{
			"name":  "Docker",
			"hosts": "all",
			"roles": []string{"reasonr.platform.docker"},
		})
	}
	for _, name := range order {
		if _, ok := groups[name]; ok {
			plays = append(plays, map[string]any{
				"name":  "the " + name,
				"hosts": "reasonr_" + name,
				"roles": []string{"reasonr.platform." + name},
			})
		}
	}
	if !hostedOnly {
		plays = append(plays, map[string]any{
			"name":   "the engine, one host at a time",
			"hosts":  "reasonr_engine",
			"serial": 1,
			"roles":  []string{"reasonr.platform.engine"},
		})
	}
	if d := e.Dependencies["monitoring"]; d != nil && d.Placement == env.Systemd && e.Deploy == env.Systemd {
		// The monitoring's agents on the engine's hosts: their journald is
		// theirs (roles/monitoring/tasks/agent.yml); after the engine, whose
		// units they follow by the names there are when they start.
		plays = append(plays, map[string]any{
			"name":  "the monitoring's agents",
			"hosts": "reasonr_engine",
			"tasks": []any{map[string]any{"ansible.builtin.include_role": map[string]any{"name": "reasonr.platform.monitoring", "tasks_from": "agent"}}},
		})
	}
	// A kind's own steps after the rollout (engine.after), once every host
	// has the release.
	if len(e.Engine.After) > 0 && !hostedOnly {
		plays = append(plays, map[string]any{
			"name":  "the engine's steps after the rollout",
			"hosts": "reasonr_engine[0]",
			"tasks": []any{
				map[string]any{"name": "This host's processes", "ansible.builtin.set_fact": map[string]any{
					"engine_processes": "{{ reasonr_engine.processes | selectattr('hosts', 'contains', inventory_hostname) | list }}"}},
				map[string]any{"name": "The steps", "ansible.builtin.include_role": map[string]any{"name": "reasonr.platform.engine", "tasks_from": "after.yml"}},
			},
		})
	}
	// The balancer after the engine: a layout gaining it frees the port of
	// the api role's single instance only once the engine's play removed
	// that instance; once there, HAProxy runs through the engine's rolling
	// update and takes a new configuration without dropping a connection.
	if e.Balancer != nil && !hostedOnly {
		plays = append(plays, map[string]any{
			"name":  "the balancer",
			"hosts": "reasonr_balancer",
			"roles": []string{"reasonr.platform.balancer"},
		})
	}
	// Every balancer reaches the engine, the standby ones too: one that
	// cannot is found now, not when the floating address moves to it.
	if e.Balancer != nil && !hostedOnly {
		plays = append(plays, map[string]any{
			"name":         "every balancer reaches the engine",
			"hosts":        "reasonr_balancer",
			"gather_facts": false,
			"tasks": []any{map[string]any{
				"name":                "The engine's readiness through this host's balancer",
				"ansible.builtin.uri": map[string]any{"url": "http://127.0.0.1:{{ reasonr_balancer_port | default(8080) }}/readyz"},
				"register":            "through",
				"until":               "through.status == 200",
				"retries":             30,
				"delay":               2,
				"check_mode":          false,
			}},
		})
	}
	// A major update of PostgreSQL on Linux services turns to the cluster
	// beside once the engine names both (compiler plan 0046).
	if d := e.Dependencies["postgres"]; pgPatroni && d.From != nil {
		plays = append(plays, map[string]any{
			"name": "the PostgreSQL cluster beside turned to", "hosts": "reasonr_postgres", "gather_facts": false,
			"tasks": []any{map[string]any{"name": "The cutover",
				"ansible.builtin.include_role": map[string]any{"name": "reasonr.platform.postgres", "tasks_from": "beside.yml"},
				"vars":                         map[string]any{"beside_step": "cutover"}}},
		})
	}
	// The backups (plan 0042 §8), where the environment has its S3 on its
	// hosts. Beside Kubernetes too: PostgreSQL archives its WAL there from
	// its start, and no Kubernetes backup has that S3 (the tenants' exports
	// are not made then).
	if _, ok := groups["s3"]; ok {
		if _, ok := groups["postgres"]; ok {
			hosts := "reasonr_postgres:reasonr_vault:reasonr_engine"
			if hostedOnly {
				hosts = "reasonr_postgres:reasonr_vault"
			}
			plays = append(plays, map[string]any{
				"name":  "the backups",
				"hosts": hosts,
				"roles": []string{"reasonr.platform.backup"},
			})
		}
	}
	if err := write("site.yml", plays, head); err != nil {
		return nil, err
	}
	return files, nil
}

// AnsibleRestore writes restore.yml into out (beside site.yml): the role
// restore on the PostgreSQL's first host with the restore's plan (plan 0042
// §8) — the project into beside the environment, the point to, the
// journal's replay from since through journalEnv, the tenants verified;
// drill deletes it after its checks; check runs on the controller against
// the restored engine (ENGINE) first.
func AnsibleRestore(out, into, to, since, journalEnv string, tenants []string, drill bool, check string) (string, error) {
	plays := []map[string]any{{
		"name":  "the environment restored beside it",
		"hosts": "reasonr_postgres[0]",
		"roles": []string{"reasonr.platform.restore"},
		"vars": map[string]any{"reasonr_restore": map[string]any{
			"into": into, "to": to, "since": since, "journal_env": journalEnv, "tenants": tenants, "drill": drill, "port": 18080, "check": check,
		}},
	}}
	data, err := yaml.Marshal(plays)
	if err != nil {
		return "", err
	}
	file := filepath.Join(out, "restore.yml")
	return file, os.WriteFile(file, append([]byte("# Rendered by reasonr-deploy restore: do not edit.\n"), data...), 0o644)
}

// archivePath is the artifact's archive on the controller, "" — none.
func archivePath(e *env.Environment) string {
	if e.Artifact.Archive == "" {
		return ""
	}
	return e.Path(e.Artifact.Archive)
}

// archiveSum is the archive's SHA-256: the description's, or of the file
// the platform built.
func archiveSum(e *env.Environment) string {
	if e.Artifact.SHA256 != "" || e.Artifact.Archive == "" || strings.Contains(e.Artifact.Archive, "://") {
		return e.Artifact.SHA256
	}
	f, err := os.Open(e.Path(e.Artifact.Archive))
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// jumpArgs are the SSH arguments reaching host through its jump host.
func jumpArgs(host env.Host) string {
	user, addr, ok := strings.Cut(host.Jump, "@")
	if !ok {
		user, addr = host.User, host.Jump
	}
	args := "ssh -W %h:%p -q -o StrictHostKeyChecking=accept-new"
	if h, p, ok := strings.Cut(addr, ":"); ok {
		addr, args = h, args+" -p "+p
	}
	if host.Key != "" {
		args += " -i " + host.Key
	}
	if user != "" {
		addr = user + "@" + addr
	}
	return `-o ProxyCommand="` + args + " " + addr + `"`
}

// patroniScope is the Patroni cluster's name of the environment's
// PostgreSQL cluster (postgres by default).
func patroniScope(e *env.Environment, cluster string) string {
	if cluster == "" || cluster == "postgres" {
		return "reasonr-" + e.Name
	}
	return "reasonr-" + e.Name + "-" + cluster
}

// etcdHosts are Patroni's consensus (env.EtcdHosts).
func etcdHosts(e *env.Environment, pg []string) []string { return env.EtcdHosts(e, pg) }

// monitoringVars are the monitoring's files and retention, and the engine's
// processes on the other hosts it scrapes at their published ports (on its
// own host it finds them by Docker's labels, or they are its targets on
// Linux services).
func monitoringVars(e *env.Environment, d *env.Dependency, v map[string]any) {
	v["rules"] = e.Path(d.Rules)
	if d.Dashboards != "" {
		v["dashboards"] = e.Path(d.Dashboards)
	}
	if d.Alerts != "" {
		v["alerts"] = e.Path(d.Alerts)
	}
	v["retention"] = map[string]any{"metrics": d.Retention.MetricsRetention(), "logs": d.Retention.LogsRetention(),
		"traces": d.Retention.TracesRetention()}
	var targets []string
	config, _ := os.ReadFile(e.ConfigFile())
	mp := MetricsPort(config)
	for _, h := range e.Engine.Hosts {
		if e.Deploy == env.Compose && slices.Contains(d.Hosts, h) {
			continue
		}
		addr := e.Inventory.Hosts[h].Address
		if mp > 0 && e.Deploy == env.Systemd {
			// Each process of the host at its own metrics port (Process.Metrics).
			for _, p := range Processes(e) {
				if p.Metrics != "" && (len(p.Hosts) == 0 || slices.Contains(p.Hosts, h)) {
					targets = append(targets, addr+p.Metrics)
				}
			}
			continue
		}
		if mp > 0 {
			targets = append(targets, fmt.Sprintf("%s:%d", addr, mp))
			continue
		}
		for _, p := range Processes(e) {
			if p.Port > 0 && (len(p.Hosts) == 0 || slices.Contains(p.Hosts, h)) && (e.Deploy == env.Systemd || p.API || p.State) {
				targets = append(targets, fmt.Sprintf("%s:%d", addr, p.Port))
			}
		}
	}
	v["targets"] = targets
}

// MetricsPort is the port of the engine's own metrics listener
// (telemetry.metrics.listen); 0 — the metrics are on its HTTP ingress.
func MetricsPort(config []byte) int {
	var c struct {
		Telemetry struct {
			Metrics struct {
				Listen string `yaml:"listen"`
			} `yaml:"metrics"`
		} `yaml:"telemetry"`
	}
	if yaml.Unmarshal(config, &c) != nil {
		return 0
	}
	l := c.Telemetry.Metrics.Listen
	if i := strings.LastIndex(l, ":"); i >= 0 {
		l = l[i+1:]
	}
	port, _ := strconv.Atoi(l)
	return port
}
