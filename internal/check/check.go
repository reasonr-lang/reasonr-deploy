// Package check checks an environment's description against the platform:
// the dependencies it deploys are exactly the ones the engine uses, each
// placed in a way the engine's way supports, reachable, at a version the
// framework is tested with, and the artifact in the format the way takes.
package check

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
	"github.com/reasonr-lang/reasonr-deploy/internal/needs"
)

// refRe is a reference in engine.env: ${connections.x} or ${secrets.y}.
var refRe = regexp.MustCompile(`\$\{(connections|secrets)\.([A-Za-z0-9_-]+)\}`)

// Problem is one finding: an error stops a deployment, a warning does not.
type Problem struct {
	Error bool
	Text  string
}

func (p Problem) String() string {
	if p.Error {
		return "error: " + p.Text
	}
	return "warning: " + p.Text
}

// Supported are the versions of each dependency the framework's release is
// tested with (plan 0042 §6, the support matrix), by their major version.
var Supported = map[string][]string{
	"postgres":   {"17", "18", "19"},
	"mongodb":    {"8.0", "9.0"},
	"clickhouse": {"25", "26"},
	"kafka":      {"4"},
	"vault":      {"1", "2"},
	"keycloak":   {"26"},
	"s3":         {"1"},
	// The monitoring stack's own version: its parts' versions pinned together.
	"monitoring": {"1"},
	// Presidio's analyzer (compiler plan 0054), its NLP models in the image.
	"presidio": {"2"},
}

// Servers are the implementations a dependency may name.
var Servers = map[string][]string{
	"s3": {"rustfs"},
}

// Rendered are the ways a renderer exists for: the others are described
// and checked, not deployed yet (the stages of plan 0042).
var Rendered = map[string]bool{env.Compose: true, env.Kubernetes: true, env.Systemd: true}

// supports reports whether the engine's way takes a dependency's placement
// (plan 0042 §4).
func supports(engine, dep string) bool {
	if dep == env.Managed || engine == dep {
		return true
	}
	switch engine {
	case env.Kubernetes:
		return dep == env.Systemd
	case env.Compose, env.Systemd:
		return dep == env.Compose || dep == env.Systemd
	}
	return false
}

// Environment checks one environment. manifest is the platform's
// components.yaml.
func Environment(e *env.Environment, manifest string) []Problem {
	var ps []Problem
	errf := func(format string, args ...any) { ps = append(ps, Problem{true, fmt.Sprintf(format, args...)}) }
	warnf := func(format string, args ...any) { ps = append(ps, Problem{false, fmt.Sprintf(format, args...)}) }

	switch e.Deploy {
	case env.Kubernetes, env.Compose, env.Systemd:
		if !Rendered[e.Deploy] {
			warnf("deploy: %s is described and checked; its renderer comes with a later stage of plan 0042", e.Deploy)
		}
	default:
		errf("deploy: %q is not a way to deploy: kubernetes, compose or systemd", e.Deploy)
	}
	switch e.Deploy {
	case env.Kubernetes, env.Compose:
		if e.Artifact.Image == "" {
			errf("artifact: %s takes the image (artifact.image)", e.Deploy)
		} else if !strings.Contains(e.Artifact.Image, "@sha256:") && !strings.Contains(e.Artifact.Image, ":") {
			errf("artifact.image: %s names no tag nor digest", e.Artifact.Image)
		} else if !strings.Contains(e.Artifact.Image, "@sha256:") && e.Name == "production" {
			warnf("artifact.image: production should name the image by digest, the one staging ran")
		}
	case env.Systemd:
		// A released archive is named by its hash; one the platform builds
		// is hashed as it is rendered.
		remote := strings.Contains(e.Artifact.Archive, "://")
		if e.Artifact.Archive == "" || remote && e.Artifact.SHA256 == "" {
			errf("artifact: systemd takes the archive, a downloaded one with its hash (artifact.archive, artifact.sha256)")
		}
	}

	config := e.ConfigFile()
	if _, err := os.Stat(config); err != nil {
		errf("engine.config: %v", err)
		return ps
	}
	need, err := needs.Config(config)
	if err != nil {
		errf("%v", err)
		return ps
	}
	linked, err := needs.Manifest(manifest)
	if err != nil {
		errf("the manifest: %v", err)
		return ps
	}
	for _, name := range need.Names() {
		if needs.Adapted(name) && !linked[name] {
			errf("%s uses %s (%s), but the manifest %s links no adapter for it", rel(e, config), name, strings.Join(need[name].Why, ", "), rel(e, manifest))
		}
		if e.Dependencies[name] == nil {
			errf("dependencies: %s is not deployed, but %s uses it for %s", name, rel(e, config), strings.Join(need[name].Why, ", "))
		}
	}
	for _, name := range e.Names() {
		d := e.Dependencies[name]
		if need[name] == nil {
			errf("dependencies.%s: the platform does not use it (%s nor the manifest): deploy only what the engine needs", name, rel(e, config))
			continue
		}
		switch d.Placement {
		case env.Kubernetes, env.Compose, env.Systemd:
			if !supports(e.Deploy, d.Placement) {
				errf("dependencies.%s: placement %s with the engine on %s is not supported (plan 0042 §4)", name, d.Placement, e.Deploy)
			}
			if d.Placement != env.Kubernetes {
				hosts(e, "dependencies."+name, d.Hosts, errf)
			}
			if name == "postgres" && d.Placement == env.Systemd {
				oneDistribution(e, d.Hosts, errf)
			}
			if d.Cluster != "" || d.From != nil || len(d.Etcd) > 0 {
				onHosts := d.Placement == env.Systemd
				switch f := d.From; {
				case name != "postgres" || (d.Placement != env.Kubernetes && !onHosts):
					errf("dependencies.%s: cluster and from are PostgreSQL's in Kubernetes and on Linux services", name)
				case len(d.Etcd) > 0 && !onHosts:
					errf("dependencies.%s: etcd is Patroni's on Linux services", name)
				case f != nil && !onHosts && (f.Cluster == "" || f.Version == ""):
					errf("dependencies.%s.from: the serving cluster's name and version", name)
				case f != nil && onHosts && (f.Version == "" || len(f.Hosts) == 0):
					errf("dependencies.%s.from: the serving cluster's version and hosts", name)
				case f != nil && onHosts && slices.ContainsFunc(f.Hosts, func(h string) bool { return slices.Contains(d.Hosts, h) }):
					errf("dependencies.%s: the new cluster's hosts are none of from's: a host runs one Patroni", name)
				case f != nil && onHosts && len(d.Hosts) < 2:
					errf("dependencies.%s: a cluster beside is for several hosts; one host's major update is pg_upgrade's", name)
				case f != nil && onHosts && len(d.Etcd) == 0:
					errf("dependencies.%s: name Patroni's etcd hosts (etcd: %v): the new cluster takes the old one's, and they stay when from goes", name, env.EtcdHosts(e, f.Hosts))
				case f != nil && f.Cluster == cmpOr(d.Cluster, "postgres"):
					errf("dependencies.%s: the new cluster needs a name of its own (cluster), not %s", name, f.Cluster)
				case f != nil && atoi(f.Version) >= atoi(d.Version):
					errf("dependencies.%s.from: version %s is not older than %s: a major update goes up", name, f.Version, d.Version)
				}
			}
			if f := d.From; f != nil && d.Placement == env.Systemd {
				hosts(e, "dependencies."+name+".from", f.Hosts, errf)
			}
			if len(d.Etcd) > 0 {
				hosts(e, "dependencies."+name+".etcd", d.Etcd, errf)
			}
			if name == "clickhouse" {
				clickhouse(e, d, config, errf)
			}
			if name == "monitoring" {
				monitoring(e, d, errf)
			}
			if d.Instances > 1 {
				switch min, ok := env.MinInstances[name]; {
				case d.Placement != env.Compose && d.Placement != env.Kubernetes:
					errf("dependencies.%s: instances are Compose's and Kubernetes'; on hosts each host runs one", name)
				case !ok:
					errf("dependencies.%s: no several instances of it yet", name)
				case d.Instances < min:
					errf("dependencies.%s: %d instances: at least %d", name, d.Instances, min)
				case d.Placement == env.Compose && len(d.Hosts) != 1:
					errf("dependencies.%s: several instances run on one host", name)
				}
			}
			versions(name, d.Version, errf, warnf)
			if name == "presidio" && d.Placement != env.Systemd && strings.Count(d.Version, ".") < 2 {
				// mcr.microsoft.com/presidio-analyzer has no tag of a minor.
				errf("dependencies.presidio: version %s: its images are tagged by the patch only, as 2.2.362", d.Version)
			}
		case env.Managed:
			if d.Connection == "" {
				errf("dependencies.%s: a managed dependency names its connection", name)
			} else if c := e.Connections[d.Connection]; c == nil {
				errf("dependencies.%s: no connection %q in connections", name, d.Connection)
			} else {
				if c.Address == "" {
					errf("connections.%s: no address", d.Connection)
				}
				if c.Secret == "" {
					errf("connections.%s: no secret reference: the credentials are in the secrets' store, never here", d.Connection)
				}
			}
		default:
			errf("dependencies.%s: placement %q: kubernetes, compose, systemd or managed", name, d.Placement)
		}
		if list, ok := Servers[name]; ok && d.Placement != env.Managed {
			if !contains(list, d.Server) {
				errf("dependencies.%s: server %q: one of %s", name, d.Server, strings.Join(list, ", "))
			}
		}
	}
	if e.Deploy != env.Kubernetes {
		hosts(e, "engine", e.Engine.Hosts, errf)
	}
	if b := e.Balancer; b != nil {
		switch {
		case e.Deploy == env.Kubernetes:
			errf("balancer: in Kubernetes the engine's Service balances: no balancer")
		case b.Placement != env.Compose && b.Placement != env.Systemd:
			errf("balancer: placement %q: compose or systemd", b.Placement)
		case !supports(e.Deploy, b.Placement):
			errf("balancer: placement %s with the engine on %s is not supported (plan 0042 §4)", b.Placement, e.Deploy)
		}
		if e.Deploy != env.Kubernetes {
			hosts(e, "balancer", b.Hosts, errf)
		}
		if len(b.Hosts) > 1 && b.Address == "" {
			errf("balancer: over %d hosts it needs the floating address keepalived keeps (address)", len(b.Hosts))
		}
		if b.Version == "" {
			errf("balancer: no version")
		}
	}
	vars, _ := needs.EnvVars(config)
	for _, v := range vars {
		if _, ok := e.Engine.Env[v]; !ok {
			errf("engine.env: %s reads %s, which the environment does not set", rel(e, config), v)
		}
	}
	for name, svc := range e.Services {
		if svc.Image == "" {
			errf("services.%s: no image", name)
		}
		for v, text := range svc.Env {
			for _, ref := range refRe.FindAllStringSubmatch(text, -1) {
				if ref[1] == "secrets" && !e.HasSecret(ref[2]) {
					errf("services.%s.env.%s: ${secrets.%s}: not in secrets.yaml", name, v, ref[2])
				}
			}
		}
	}
	for v, text := range e.Engine.Env {
		for _, ref := range refRe.FindAllStringSubmatch(text, -1) {
			switch ref[1] {
			case "connections":
				if ref[2] != "engine" && e.Dependencies[ref[2]] == nil {
					errf("engine.env.%s: ${connections.%s}: no such dependency", v, ref[2])
				}
				// Every member of the cluster: the client must take the
				// writable one, or it writes to a replica.
				if d := e.Dependencies[ref[2]]; ref[2] == "postgres" && d != nil && pgMembers(d) &&
					!strings.Contains(text, "target_session_attrs=read-write") && !strings.Contains(text, "target_session_attrs=primary") {
					errf("engine.env.%s: ${connections.postgres} names every member of PostgreSQL's cluster: add target_session_attrs=read-write to the DSN", v)
				}
			case "secrets":
				if !e.HasSecret(ref[2]) {
					errf("engine.env.%s: ${secrets.%s}: not in secrets.yaml", v, ref[2])
				}
			}
		}
	}
	for role, n := range e.Engine.Roles {
		if n < 1 {
			errf("engine.roles.%s: at least one process", role)
		}
		for _, r := range strings.Split(role, ",") {
			if _, state := e.Engine.State[role]; r != "" && !state && !contains([]string{"api", "gateway", "timers", "dispatch"}, strings.TrimSpace(r)) {
				errf("engine.roles: %q is not a role: api, gateway, timers, dispatch, or one of engine.state", r)
			}
		}
	}
	if len(e.Engine.State) > 1 {
		errf("engine.state: one role with state")
	}
	for role, st := range e.Engine.State {
		n, ok := e.Engine.Roles[role]
		switch {
		case !ok:
			errf("engine.state.%s: not in engine.roles", role)
		case strings.Contains(role, ","):
			errf("engine.state.%s: a role with state runs alone in its process", role)
		case len(st.Ports) == 0:
			errf("engine.state.%s: no ports — the ports its instances reach each other at", role)
		case e.Deploy == env.Systemd && len(st.Hosts) != n:
			errf("engine.state.%s.hosts: an instance on each of its %d hosts (engine.roles.%s)", role, n, role)
		case e.Deploy != env.Systemd && len(st.Hosts) > 0:
			errf("engine.state.%s.hosts: only on Linux services; engine.roles counts its instances", role)
		}
		if e.Deploy == env.Systemd {
			hosts(e, "engine.state."+role, st.Hosts, errf)
		}
		if n%2 == 0 {
			errf("engine.state.%s: %d instances — an odd number keeps a majority when one stops", role, n)
		}
	}
	for i, cmd := range e.Engine.After {
		if len(cmd) == 0 {
			errf("engine.after[%d]: an empty command", i)
		}
	}
	if e.Deploy != env.Kubernetes && e.Inventory != nil {
		for name, h := range e.Inventory.Hosts {
			if h.Address == "" {
				errf("inventory.hosts.%s: no address", name)
			}
		}
	}
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].Error && !ps[j].Error })
	return ps
}

// ClickHouseCluster is the cluster's name in the servers' remote_servers
// that reasonr-deploy makes of several (compiler plan 0047, A10).
const ClickHouseCluster = "reasonr"

// clickhouse checks a cluster of ClickHouse servers: three at least, for
// Keeper's quorum, and the engine's store naming it.
func clickhouse(e *env.Environment, d *env.Dependency, config string, errf func(string, ...any)) {
	n := max(d.Instances, 1)
	if d.Placement == env.Systemd {
		n = len(d.Hosts)
		if n == 2 {
			errf("dependencies.clickhouse: 2 hosts: one or at least 3, Keeper's quorum")
		}
	}
	stores, err := needs.ClickHouseStores(config)
	if err != nil {
		return
	}
	names := make([]string, 0, len(stores))
	for name := range stores {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		switch c := stores[name]; {
		case n > 1 && c != ClickHouseCluster:
			errf("%s: stores.%s: ClickHouse is a cluster of %d servers: cluster: %s", rel(e, config), name, n, ClickHouseCluster)
		case n == 1 && c != "":
			errf("%s: stores.%s: cluster %s, but ClickHouse is one server", rel(e, config), name, c)
		}
	}
}

// pgMembers reports whether the engine reaches PostgreSQL by every member
// of its cluster (Patroni on several hosts, CloudNativePG of several
// instances), not by one address.
func pgMembers(d *env.Dependency) bool {
	switch d.Placement {
	case env.Systemd:
		return len(d.Hosts) > 1
	case env.Kubernetes:
		return d.Instances > 1
	}
	return false
}

func hosts(e *env.Environment, what string, list []string, errf func(string, ...any)) {
	if len(list) == 0 {
		errf("%s: no hosts", what)
		return
	}
	if e.Inventory == nil {
		errf("%s: the hosts %s, but the environment has no inventory.yaml", what, strings.Join(list, ", "))
		return
	}
	for _, h := range list {
		if _, ok := e.Inventory.Hosts[h]; !ok {
			errf("%s: the host %s is not in inventory.yaml", what, h)
		}
	}
}

// oneDistribution refuses a Patroni cluster over distributions: its
// replicas are physical copies, which a distribution's other collation
// (glibc) can corrupt, and a major update copies the data directory to the
// replicas at the same path.
func oneDistribution(e *env.Environment, list []string, errf func(string, ...any)) {
	if e.Inventory == nil {
		return
	}
	seen := map[string]string{}
	for _, h := range list {
		if dist := e.Inventory.Hosts[h].OS; dist != "" {
			seen[dist] = h
		}
	}
	if len(seen) > 1 {
		var each []string
		for dist, h := range seen {
			each = append(each, h+" "+dist)
		}
		sort.Strings(each)
		errf("dependencies.postgres: one cluster on hosts of one distribution, not %s: replicas are physical copies, and another collation corrupts them", strings.Join(each, ", "))
	}
}

func versions(name, v string, errf, warnf func(string, ...any)) {
	if v == "" {
		errf("dependencies.%s: no version: an environment pins it, and its update is a change of this file", name)
		return
	}
	list, ok := Supported[name]
	if !ok {
		return
	}
	for _, s := range list {
		if v == s || strings.HasPrefix(v, s+".") {
			return
		}
	}
	warnf("dependencies.%s: version %s is not in the release's support matrix (%s)", name, v, strings.Join(list, ", "))
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func rel(e *env.Environment, file string) string {
	if r, err := filepath.Rel(e.Root, file); err == nil {
		return r
	}
	return file
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.SplitN(s, ".", 2)[0])
	return n
}

// monitoring checks the stack's files: the rule file and the dashboards
// the platform makes from the model (reasonrd telemetry rules, dashboards).
func monitoring(e *env.Environment, d *env.Dependency, errf func(string, ...any)) {
	if d.Rules == "" {
		errf("dependencies.monitoring: rules, the file reasonrd telemetry rules --model makes")
	} else if _, err := os.Stat(e.Path(d.Rules)); err != nil {
		errf("dependencies.monitoring.rules: %v (reasonrd telemetry rules --model makes it)", err)
	}
	if d.Dashboards != "" {
		if fi, err := os.Stat(e.Path(d.Dashboards)); err != nil || !fi.IsDir() {
			errf("dependencies.monitoring.dashboards: %s is not a directory (reasonrd telemetry dashboards --out makes it)", d.Dashboards)
		}
	}
	if d.Alerts != "" {
		if _, err := os.Stat(e.Path(d.Alerts)); err != nil {
			errf("dependencies.monitoring.alerts: %v", err)
		}
	}
	if d.Instances > 1 {
		errf("dependencies.monitoring: one instance of the stack for now")
	}
}
