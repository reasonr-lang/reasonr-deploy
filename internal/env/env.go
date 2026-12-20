// Package env reads an environment's description (plan 0042 of
// reasonr-compiler, §3): deploy/defaults.yaml under
// deploy/environments/<name>/environment.yaml, the engine's configuration
// beside it, the inventory of hosts for the Ansible ways.
package env

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// The ways to deploy, and the placements of a part.
const (
	Kubernetes = "kubernetes"
	Compose    = "compose"
	Systemd    = "systemd"
	Managed    = "managed"
)

// Environment is one environment: staging, production, a preview.
type Environment struct {
	Name string `yaml:"-"`
	// Dir is the environment's directory; Root is the platform's.
	Dir  string `yaml:"-"`
	Root string `yaml:"-"`

	// Deploy is the way the engine is deployed.
	Deploy   string   `yaml:"deploy"`
	Artifact Artifact `yaml:"artifact"`
	Engine   Engine   `yaml:"engine"`
	// Dependencies by name: postgres, mongodb, clickhouse, kafka, vault, keycloak, s3, presidio, monitoring.
	Dependencies map[string]*Dependency `yaml:"dependencies"`
	// Services are the product's own processes beside the engine: the
	// integrations' image, by name.
	Services map[string]*Service `yaml:"services"`
	// Connections are the managed dependencies' addresses, by name.
	Connections map[string]*Connection `yaml:"connections"`
	Domains     Domains                `yaml:"domains"`
	Tenants     []string               `yaml:"tenants"`
	// Backup is the targets of plan 0042 §8.
	Backup Backup `yaml:"backup"`
	// Balancer is the balancer before the engine's api role on hosts;
	// nil — none, the api role on one instance per host at the
	// configuration's address.
	Balancer *Balancer `yaml:"balancer"`

	Inventory *Inventory `yaml:"-"`
}

// Balancer is HAProxy before the engine's api role on hosts (compiler
// plan 0046): it sends a request to an instance whose /readyz answers, so
// that a rolling update takes one instance out at a time without a failed
// request; over two hosts or more keepalived keeps its floating address on
// one of them.
type Balancer struct {
	Placement string   `yaml:"placement"`
	Hosts     []string `yaml:"hosts"`
	Version   string   `yaml:"version"`
	// Address is the floating address; one host — none, the host's own.
	Address string `yaml:"address"`
}

// APIPorts are the ports of a host's instances of an api role behind the
// balancer: 18081 and on.
func APIPorts(count int) []int {
	ports := make([]int, count)
	for i := range ports {
		ports[i] = 18081 + i
	}
	return ports
}

// Gateway reports whether a role is a gateway's (compiler plan 0049): it
// serves the reads and the live queries and forwards its writes to the api
// role.
func Gateway(role string) bool {
	return !Serves(role) && slices.Contains(strings.Split(role, ","), "gateway")
}

// Serves reports whether a role (its names joined by commas, or "" — all)
// serves the API.
func Serves(role string) bool {
	if role == "" || role == "all" {
		return true
	}
	for _, r := range strings.Split(role, ",") {
		if r == "api" {
			return true
		}
	}
	return false
}

// Artifact is the release built once: the image and the archive by hash.
type Artifact struct {
	Image   string `yaml:"image"`
	Archive string `yaml:"archive"`
	SHA256  string `yaml:"sha256"`
	// Entrypoint is the engine's binary in the archive (the image's
	// entry point); /reasonrd by default.
	Entrypoint string `yaml:"entrypoint"`
	// Model is the model's sources, relative to the platform: the engine's
	// image holds their program (reasonr build -o), or the sources when
	// the tenants use several models.
	Model string `yaml:"model"`
	// Files are images saved by docker save, loaded on the hosts where no
	// registry is reached (a local virtual machine); relative to the
	// platform.
	Files []string `yaml:"files"`
	// Compiled is the engine's build manifest (reasonr-build), relative to
	// the platform: the image's engine (Entrypoint) is built anew with the
	// model's program compiled to Go (compiler plan 0055), its logic
	// machine code, the model file beside it with no code for the
	// interpreter. "" — the engine runs the program as it is.
	Compiled string `yaml:"compiled"`
}

// Engine is how the engine runs.
type Engine struct {
	// Roles are the processes by their roles ("api", "timers,dispatch")
	// and how many of each; 0 takes away a role the defaults give.
	Roles map[string]int `yaml:"roles"`
	// Migration is what a release's migration may do; nil — anything.
	Migration *Migration `yaml:"migration"`
	// Config is the engine's configuration, relative to the environment.
	Config string `yaml:"config"`
	// Hosts are the hosts it runs on (compose, systemd).
	Hosts []string `yaml:"hosts"`
	// Env are the variables the configuration reads (dsn_env, token_env,
	// key_env…): text with ${connections.<part>} and ${secrets.<name>}.
	Env map[string]string `yaml:"env"`
	// State are the roles with state (compiler plan 0046), a kind's own:
	// each instance keeps a directory that outlives it and knows the
	// others, and an update takes one instance at a time, each ready
	// (caught up) before the next. Every engine process is given
	// REASONR_ROLE (its role) and REASONR_MEMBERS (the instances of the
	// role with state, "1=host,2=host,…"); an instance REASONR_MEMBER (its
	// number, from 1) and REASONR_STATE (its directory).
	State map[string]*StateRole `yaml:"state"`
	// After are reasonrd commands run once after a rollout, in order: a
	// kind's own step (an engine that changes its program in place).
	After [][]string `yaml:"after"`
}

// StateRole is a role with state.
type StateRole struct {
	// Ports are the ports its instances reach each other at.
	Ports []int `yaml:"ports"`
	// Volume is an instance's claim in Kubernetes: 1Gi by default.
	Volume string `yaml:"volume"`
	// Hosts are its hosts on Linux services: an instance on each, numbered
	// in this order; in Compose and Kubernetes engine.roles counts them.
	Hosts []string `yaml:"hosts"`
}

// StateRoleName is the role with state; "" — none.
func (e *Environment) StateRoleName() string {
	for r := range e.Engine.State {
		return r
	}
	return ""
}

// Migration limits a release's migration (compiler plan 0046).
type Migration struct {
	// RefuseRows refuses, before it runs, a migration whose locks make
	// writes wait until it commits on a table of more rows (reasonrd
	// migrate --plan --refuse-rows): such a change is split over releases.
	RefuseRows int64 `yaml:"refuseRows"`
	// Stopped makes a release's migration with the engine stopped: every
	// engine process stops, reasonrd migrate --stopped runs, the new
	// release starts. A change the previous release cannot read while it
	// still runs (a field that becomes @sensitive, E1109) then takes one
	// release instead of two, with downtime. Compose and Linux services.
	Stopped bool `yaml:"stopped"`
}

// Dependency is a part the engine needs and where it is placed.
type Dependency struct {
	Placement string   `yaml:"placement"`
	Version   string   `yaml:"version"`
	Hosts     []string `yaml:"hosts"`
	// Server is the implementation where there are several: s3's rustfs.
	Server string `yaml:"server"`
	// Connection names the connection of a managed dependency.
	Connection string `yaml:"connection"`
	// Realms are Keycloak's realms made from the model (reasonr-auth
	// realm), relative to the platform.
	Realms []string `yaml:"realms"`
	// Instances are its instances in Compose (on its host) or Kubernetes
	// (compiler plan 0046): 0 or 1 — one, updated with a stop; several — no
	// single point of failure, updated one instance at a time (Compose: a
	// proxy in its project, PostgreSQL by Patroni with its etcd;
	// Kubernetes: CloudNativePG's switchover, StatefulSets; Vault: raft).
	Instances int `yaml:"instances"`
	// Cluster names PostgreSQL's cluster in Kubernetes or on Linux
	// services (Patroni's scope); "" — postgres.
	Cluster string `yaml:"cluster"`
	// From is the cluster a major update of PostgreSQL in Kubernetes or on
	// Linux services comes from (compiler plan 0046): it serves while this
	// one, of the new version, is filled beside it by logical replication;
	// then the engine's connection turns to this one. Removed, the old
	// cluster is deleted (Kubernetes) or left to its hosts (Linux
	// services); kept, it stays for a rollback.
	From *From `yaml:"from"`
	// Etcd are the hosts of Patroni's etcd on Linux services; by default
	// PostgreSQL's hosts, then others up to three. A major update's new
	// cluster takes the old one's: named here, they stay when from goes.
	Etcd []string `yaml:"etcd"`
	// The monitoring stack's (compiler plan 0048, §7): Rules is the
	// Prometheus rule file reasonrd telemetry rules makes from the model,
	// Dashboards the directory of reasonrd telemetry dashboards, Alerts
	// Alertmanager's configuration (the operator's receivers; none — the
	// alerts are only shown), relative to the platform.
	Rules      string     `yaml:"rules"`
	Dashboards string     `yaml:"dashboards"`
	Alerts     string     `yaml:"alerts"`
	Retention  *Retention `yaml:"retention"`
}

// Retention is how long the monitoring stack keeps what it collects.
type Retention struct {
	Metrics string `yaml:"metrics"` // Prometheus's, 15d by default
	Logs    string `yaml:"logs"`    // OpenSearch's logs, 7d
	Traces  string `yaml:"traces"`  // OpenSearch's traces, 3d
}

// MetricsRetention, LogsRetention, TracesRetention are the retentions with their defaults.
func (r *Retention) MetricsRetention() string {
	return pick(r, func(r *Retention) string { return r.Metrics }, "15d")
}
func (r *Retention) LogsRetention() string {
	return pick(r, func(r *Retention) string { return r.Logs }, "7d")
}
func (r *Retention) TracesRetention() string {
	return pick(r, func(r *Retention) string { return r.Traces }, "3d")
}

func pick(r *Retention, f func(*Retention) string, def string) string {
	if r == nil || f(r) == "" {
		return def
	}
	return f(r)
}

// From is the serving cluster of a major update.
type From struct {
	Cluster string `yaml:"cluster"`
	Version string `yaml:"version"`
	// Hosts are its hosts on Linux services, none of this cluster's: a
	// host runs one Patroni.
	Hosts []string `yaml:"hosts"`
}

// MinInstances are the fewest instances of a dependency in several: a
// quorum of three where its store needs one.
var MinInstances = map[string]int{"postgres": 2, "keycloak": 2, "vault": 3, "s3": 3, "clickhouse": 3}

// Service is a process of the product's own: placed with the engine.
type Service struct {
	Image string            `yaml:"image"`
	Port  int               `yaml:"port"`
	Args  []string          `yaml:"args"`
	Env   map[string]string `yaml:"env"`
}

// Connection is what a placed dependency gives its users: an address, a
// CA, a reference to the secret with the credentials.
type Connection struct {
	Address string `yaml:"address"`
	CA      string `yaml:"ca"`
	Secret  string `yaml:"secret"`
}

// Domains are the public names.
type Domains struct {
	App string `yaml:"app"`
	SSO string `yaml:"sso"`
}

// Backup is the recovery targets.
type Backup struct {
	RPO string `yaml:"rpo"`
	RTO string `yaml:"rto"`
}

// Inventory is the hosts of the Ansible ways: inventory.yaml.
type Inventory struct {
	Hosts map[string]Host `yaml:"hosts"`
}

// Host is a host and how Ansible reaches it.
type Host struct {
	Address string `yaml:"address"`
	User    string `yaml:"user"`
	Port    int    `yaml:"port"`
	// OS is the distribution: debian-13, rocky-10.
	OS string `yaml:"os"`
	// SSH is where Ansible reaches the host when it is not Address
	// (host:port; a local virtual machine's forwarded port).
	SSH string `yaml:"ssh"`
	// Jump is the host Ansible goes through to reach Address on its own
	// port ([user@]host:port; a local virtual machine's forwarded port), so
	// the controller and the hosts reach each other alike (autobase's
	// major update has the hosts copy to each other by SSH).
	Jump string `yaml:"jump"`
	// Key is the private key Ansible uses.
	Key string `yaml:"key"`
	// Reach is how a Kubernetes cluster reaches the host's parts when not
	// at Address and their own ports (a local virtual machine behind NAT:
	// the address of the host it runs on, the ports forwarded there).
	Reach *Reach `yaml:"reach"`
}

// Reach is a host's address and ports as a cluster reaches them.
type Reach struct {
	Address string      `yaml:"address"`
	Ports   map[int]int `yaml:"ports"` // a part's port → the port reached
}

// Load reads the environment name of the platform in root.
func Load(root, name string) (*Environment, error) {
	dir := filepath.Join(root, "deploy", "environments", name)
	var merged map[string]any
	for _, f := range []string{filepath.Join(root, "deploy", "defaults.yaml"), filepath.Join(dir, "environment.yaml")} {
		data, err := os.ReadFile(f)
		if err != nil {
			if os.IsNotExist(err) && strings.HasSuffix(f, "defaults.yaml") {
				continue
			}
			return nil, err
		}
		var m map[string]any
		if err := yaml.Unmarshal(data, &m); err != nil {
			return nil, fmt.Errorf("%s: %v", f, err)
		}
		merged = merge(merged, m)
	}
	data, _ := yaml.Marshal(merged)
	e := &Environment{Name: name, Dir: dir, Root: root}
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(e); err != nil {
		return nil, fmt.Errorf("%s: %v", filepath.Join(dir, "environment.yaml"), err)
	}
	if e.Engine.Config == "" {
		e.Engine.Config = "engine.yaml"
	}
	// A role at 0 is not run: an environment takes away one of the
	// defaults' (an engine kind without it).
	for r, n := range e.Engine.Roles {
		if n == 0 {
			delete(e.Engine.Roles, r)
		}
	}
	if len(e.Engine.Roles) == 0 {
		e.Engine.Roles = map[string]int{"": 1}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "inventory.yaml")); err == nil {
		var inv Inventory
		if err := yaml.Unmarshal(data, &inv); err != nil {
			return nil, fmt.Errorf("%s: %v", filepath.Join(dir, "inventory.yaml"), err)
		}
		e.Inventory = &inv
	}
	return e, nil
}

// List is the environments of the platform in root.
func List(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "deploy", "environments"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, en := range entries {
		if en.IsDir() {
			names = append(names, en.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// merge lays b over a: maps merge key by key, anything else is replaced.
func merge(a, b map[string]any) map[string]any {
	if a == nil {
		return b
	}
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		if bm, ok := v.(map[string]any); ok {
			if am, ok := out[k].(map[string]any); ok {
				out[k] = merge(am, bm)
				continue
			}
		}
		out[k] = v
	}
	return out
}

// ConfigFile is the engine's configuration file.
func (e *Environment) ConfigFile() string {
	if filepath.IsAbs(e.Engine.Config) {
		return e.Engine.Config
	}
	return filepath.Join(e.Dir, e.Engine.Config)
}

// Preview is the environment as a pull request's preview: named
// <env>-<name>, the rest the same.
func (e *Environment) Preview(name string) *Environment {
	c := *e
	c.Name = e.Name + "-" + name
	return &c
}

// Names are the dependencies' names, sorted.
func (e *Environment) Names() []string {
	var names []string
	for n := range e.Dependencies {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// RoleNames are the engine's roles, sorted.
func (e *Environment) RoleNames() []string {
	var names []string
	for n := range e.Engine.Roles {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// HasSecret reports whether secrets.yaml names a secret.
func (e *Environment) HasSecret(name string) bool {
	data, err := os.ReadFile(filepath.Join(e.Dir, "secrets.yaml"))
	if err != nil {
		return false
	}
	var m map[string]any
	if yaml.Unmarshal(data, &m) != nil {
		return false
	}
	_, ok := m[name]
	return ok
}

// Path is a path of the description, relative to the platform.
func (e *Environment) Path(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[2:])
	}
	abs, _ := filepath.Abs(filepath.Join(e.Root, p))
	return abs
}

// EtcdHosts are Patroni's consensus: the cluster's hosts, and while they
// are fewer than three, the other Linux services' hosts up to three, so a
// two-member cluster keeps its quorum when one host goes.
func EtcdHosts(e *Environment, pg []string) []string {
	hosts := append([]string(nil), pg...)
	for _, name := range e.Names() {
		d := e.Dependencies[name]
		if d.Placement != Systemd {
			continue
		}
		for _, h := range d.Hosts {
			if len(hosts) < 3 && !slices.Contains(hosts, h) {
				hosts = append(hosts, h)
			}
		}
	}
	return hosts
}
