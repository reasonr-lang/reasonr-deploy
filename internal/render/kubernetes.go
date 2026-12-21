package render

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// GitOps is where Argo CD reads the rendered environment: the repository,
// its revision and the path of the rendered directory in it.
type GitOps struct {
	Repo, Revision, Path string
	// Image is the engine's image, by digest or a tag of this build, in
	// place of the artifact's (reasonr-deploy image); "" — the artifact's.
	Image string
	// Preview names a pull request's preview environment: the environment
	// renamed <env>-<preview> in its own namespace, sharing the cluster's
	// operators with the environment (CloudNativePG is cluster-wide).
	Preview string
	// Restore makes the environment from another one's backups (a drill,
	// or a restore beside it): PostgreSQL recovered from its base backup
	// and WAL to To (RFC 3339; "" — the latest), Vault from its latest
	// snapshot. It takes no backups of its own.
	Restore *Restore
	// Hold keeps the engine's Deployments at no replicas: a restore holds
	// the traffic until the forget journal is replayed (§8, rule 2).
	Hold bool
	// Endpoints is the file the parts on hosts' EndpointSlices go to:
	// Argo CD leaves EndpointSlices out (its default resource.exclusions),
	// so they are applied beside the GitOps repository (kubectl apply);
	// "" — endpoints.yaml in the output, out of the Applications' paths.
	Endpoints string
}

// Restore names the environment whose backups an environment is made from.
type Restore struct {
	From string // the environment backed up: its namespace's S3 holds them
	To   string
	// Since, JournalEnv and Tenants are the plan's (internal/restore): the
	// forget journal is replayed from Since, read through JournalEnv at the
	// environment backed up; then every tenant is verified.
	Since      string
	JournalEnv string
	Tenants    []string
}

// The operators' versions (plan 0042 §6): the charts and manifests Argo
// CD installs before the environment.
const (
	cnpgChart     = "0.30.0"  // CloudNativePG 1.31
	barmanChart   = "0.9.0"   // its Barman Cloud plugin 0.16
	certChart     = "v1.21.3" // cert-manager, the plugin's certificates
	vaultChart    = "0.35.0"  // Vault 2.2
	keycloakOpRev = "26.5.7"  // the Keycloak operator's manifests
)

// Kubernetes writes an environment deployed by Kubernetes with GitOps into
// out (plan 0042, P4): argocd/root.yaml, the Application Argo CD starts
// from; apps/, an Application per operator (CloudNativePG, the Keycloak
// operator, Vault) and the environment's; env/, the environment: the
// namespace, the dependencies as the operators' resources
// (a PostgreSQL cluster, Keycloak with the realms made from the model,
// Vault, RustFS), the engine's configuration, its migration before the
// rollout and a Deployment per role. Every part keeps the name the
// engine's configuration reaches it by (postgres:5432, vault:8200…), as
// in the other ways. app/ builds the image the engine runs: the
// artifact's image with the model. The secrets stay out of the
// repository: KubernetesSecrets makes them from their references.
func Kubernetes(e *env.Environment, out string, g GitOps) ([]string, error) {
	if e.Deploy != env.Kubernetes {
		return nil, fmt.Errorf("the environment deploys by %s, not by Kubernetes", e.Deploy)
	}
	if m := e.Engine.Migration; m != nil && m.Stopped {
		return nil, fmt.Errorf("engine.migration.stopped: Compose and Linux services only; in Kubernetes scale the engine to 0, run reasonrd migrate --stopped as a Job, then sync")
	}
	if g.Preview != "" {
		e = e.Preview(g.Preview)
	}
	secrets, err := Secrets(e)
	if err != nil {
		return nil, err
	}
	ns := "reasonr-" + e.Name
	var files []string
	write := func(name string, docs ...any) error {
		var b strings.Builder
		fmt.Fprintf(&b, "# Rendered by reasonr-deploy from deploy/environments/%s: do not edit.\n", e.Name)
		for i, d := range docs {
			if i > 0 {
				b.WriteString("---\n")
			}
			data, err := yaml.Marshal(d)
			if err != nil {
				return err
			}
			b.Write(data)
		}
		file := name
		if !filepath.IsAbs(file) {
			file = filepath.Join(out, name)
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		files = append(files, file)
		return os.WriteFile(file, []byte(b.String()), 0o644)
	}
	path := func(sub string) string { return strings.TrimSuffix(filepath.ToSlash(filepath.Join(g.Path, sub)), "/") }
	revision := g.Revision
	if revision == "" {
		revision = "HEAD"
	}
	app := func(name, namespace string, wave int, source map[string]any, opts ...string) map[string]any {
		sync := map[string]any{"automated": map[string]any{"prune": true, "selfHeal": true}, "syncOptions": append([]string{"CreateNamespace=true"}, opts...)}
		return map[string]any{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
			// Deleting an Application deletes what it applied: the root, the
			// environment (a preview's end).
			"metadata": map[string]any{"name": e.Name + "-" + name, "namespace": "argocd",
				"annotations": map[string]any{"argocd.argoproj.io/sync-wave": strconv.Itoa(wave)},
				"finalizers":  []any{"resources-finalizer.argocd.argoproj.io"}},
			"spec": map[string]any{"project": "default", "source": source,
				"destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": namespace}, "syncPolicy": sync},
		}
	}

	// The root: Argo CD syncs apps/, the operators first.
	if err := write("argocd/root.yaml", app("root", "argocd", 0, map[string]any{"repoURL": g.Repo, "targetRevision": revision, "path": path("apps")})); err != nil {
		return nil, err
	}
	apps := []any{}
	if d := e.Dependencies["postgres"]; d != nil && d.Placement == env.Kubernetes && g.Preview == "" {
		apps = append(apps, app("cnpg", "cnpg-system", -2, map[string]any{"repoURL": "https://cloudnative-pg.github.io/charts", "chart": "cloudnative-pg", "targetRevision": cnpgChart}, "ServerSideApply=true"))
		if e.Dependencies["s3"] != nil && e.Dependencies["s3"].Placement == env.Kubernetes {
			// The backups by the Barman Cloud plugin, beside the operator; its
			// certificates by cert-manager, the plugin's sync repeated until
			// cert-manager's resources are known.
			apps = append(apps, app("cert-manager", "cert-manager", -3, map[string]any{"repoURL": "https://charts.jetstack.io", "chart": "cert-manager", "targetRevision": certChart,
				"helm": map[string]any{"valuesObject": map[string]any{"crds": map[string]any{"enabled": true}}}}, "ServerSideApply=true"))
			barman := app("barman-cloud", "cnpg-system", -2, map[string]any{"repoURL": "https://cloudnative-pg.github.io/charts", "chart": "plugin-barman-cloud", "targetRevision": barmanChart},
				"ServerSideApply=true", "SkipDryRunOnMissingResource=true")
			barman["spec"].(map[string]any)["syncPolicy"].(map[string]any)["retry"] = map[string]any{"limit": 10,
				"backoff": map[string]any{"duration": "10s", "factor": 2, "maxDuration": "3m"}}
			apps = append(apps, barman)
		}
	}
	// A preview shares the environment's Keycloak: the operator's roles
	// are the cluster's.
	if d := e.Dependencies["keycloak"]; d != nil && d.Placement == env.Kubernetes && g.Preview == "" {
		apps = append(apps, app("keycloak-operator", ns, -1, map[string]any{"repoURL": "https://github.com/keycloak/keycloak-k8s-resources", "targetRevision": keycloakOpRev, "path": "kubernetes"}, "ServerSideApply=true"))
	}
	if d := e.Dependencies["vault"]; d != nil && d.Placement == env.Kubernetes {
		apps = append(apps, app("vault", ns, -1, map[string]any{"repoURL": "https://helm.releases.hashicorp.com", "chart": "vault", "targetRevision": vaultChart,
			"helm": map[string]any{"valuesObject": vaultValues(max(d.Instances, 1))}}))
	}
	if d := e.Dependencies["monitoring"]; d != nil && g.Preview == "" {
		apps = append(apps, monitoringApps(e, d, app)...)
	}
	envApp := app("environment", ns, 0, map[string]any{"repoURL": g.Repo, "targetRevision": revision, "path": path("env")}, "SkipDryRunOnMissingResource=true", "RespectIgnoreDifferences=true")
	if d := e.Dependencies["postgres"]; d != nil && d.Placement == env.Kubernetes {
		// The selectors of postgres's Services: a major update's Job turns
		// them to the new cluster (compiler plan 0046), which Argo CD leaves.
		ignored := []any{}
		for _, name := range append([]string{"postgres", "postgres-members"}, pgInstanceServices(d)...) {
			ignored = append(ignored, map[string]any{"group": "", "kind": "Service", "name": name, "jsonPointers": []any{"/spec/selector"}})
		}
		envApp["spec"].(map[string]any)["ignoreDifferences"] = ignored
	}
	apps = append(apps, envApp)
	for i, a := range apps {
		if err := write(fmt.Sprintf("apps/%02d-%s.yaml", i, a.(map[string]any)["metadata"].(map[string]any)["name"]), a); err != nil {
			return nil, err
		}
	}

	// The environment.
	meta := func(name string, wave int) map[string]any {
		return map[string]any{"name": name, "namespace": ns, "annotations": map[string]any{"argocd.argoproj.io/sync-wave": strconv.Itoa(wave)}}
	}
	alias := func(name string, port int, selector map[string]any, wave ...int) map[string]any {
		return map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta(name, append(wave, 0)[0]),
			"spec": map[string]any{"selector": selector, "ports": []any{map[string]any{"name": name, "port": port, "targetPort": port}}}}
	}
	// The parts on hosts (Compose, Linux services: a combination like C2):
	// a Service without a selector by the name the configuration reaches
	// each by, its endpoint the host as the cluster reaches it.
	var hosted, endpoints []any
	for _, name := range e.Names() {
		d := e.Dependencies[name]
		if (d.Placement != env.Systemd && d.Placement != env.Compose) || len(d.Hosts) == 0 || e.Inventory == nil {
			continue
		}
		svc := func(svcName, host string) {
			h := e.Inventory.Hosts[host]
			addr, port := h.Address, Ports[name]
			if r := h.Reach; r != nil {
				addr = cmpOr(r.Address, addr)
				if p, ok := r.Ports[Ports[name]]; ok {
					port = p
				}
			}
			hosted = append(hosted,
				map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta(svcName, -2),
					"spec": map[string]any{"ports": []any{map[string]any{"name": name, "port": Ports[name], "targetPort": port}}}})
			endpoints = append(endpoints,
				map[string]any{"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice", "addressType": "IPv4",
					"metadata":  map[string]any{"name": svcName, "namespace": ns, "labels": map[string]any{"kubernetes.io/service-name": svcName}},
					"endpoints": []any{map[string]any{"addresses": []any{addr}}},
					"ports":     []any{map[string]any{"name": name, "port": port, "protocol": "TCP"}}})
		}
		svc(name, d.Hosts[0])
		if len(d.Hosts) > 1 {
			for i, h := range d.Hosts {
				svc(fmt.Sprintf("%s-%d", name, i+1), h)
			}
		}
	}
	if len(hosted) > 0 {
		if err := write("env/01-hosted.yaml", hosted...); err != nil {
			return nil, err
		}
		if err := write(cmpOr(g.Endpoints, "endpoints.yaml"), endpoints...); err != nil {
			return nil, err
		}
	}
	s3Here := e.Dependencies["s3"] != nil && e.Dependencies["s3"].Placement == env.Kubernetes
	backedUp := s3Here && g.Preview == "" && g.Restore == nil
	if d := e.Dependencies["postgres"]; d != nil && d.Placement == env.Kubernetes {
		name := cmpOr(d.Cluster, "postgres")
		spec := cnpgSpec(d.Version, d.Instances)
		var stores []any
		if backedUp {
			postgresArchive(spec, d.Version)
			stores = append(stores, postgresStore(meta, "backups", fmt.Sprintf("http://s3:%d", Ports["s3"]), "30d"))
		}
		if r := g.Restore; r != nil {
			// Recovered from the other environment's base backup and WAL, to
			// To or to the latest; its users and databases are the backup's.
			recovery := map[string]any{"source": "origin", "database": "reasonr", "owner": "reasonr", "secret": map[string]any{"name": "postgres-reasonr"}}
			if r.To != "" {
				recovery["recoveryTarget"] = map[string]any{"targetTime": r.To}
			}
			spec["bootstrap"] = map[string]any{"recovery": recovery}
			stores = append(stores, postgresStore(meta, "origin", fmt.Sprintf("http://s3.reasonr-%s.svc.cluster.local:%d", r.From, Ports["s3"]), ""))
			spec["externalClusters"] = []any{map[string]any{"name": "origin", "plugin": postgresPlugin("origin", d.Version)}}
		}
		serving := name
		var upgrade []any
		if f := d.From; f != nil && g.Restore == nil {
			// A major update (compiler plan 0046, plan 0042's D5): the old
			// cluster serves while this one, its schema imported, is filled
			// by logical replication; the upgrade Job then turns the
			// engine's connection to it.
			serving = f.Cluster
			old := cnpgSpec(f.Version, d.Instances)
			old["enableSuperuserAccess"] = true
			if backedUp {
				postgresArchive(old, f.Version)
			}
			spec["enableSuperuserAccess"] = true
			// Its import runs at wal_level minimal, which slots synchronized
			// refuse: they come with the cluster's next change, from removed.
			delete(spec["postgresql"].(map[string]any)["parameters"].(map[string]any), "sync_replication_slots")
			delete(spec, "replicationSlots")
			spec["bootstrap"] = map[string]any{"initdb": map[string]any{"import": map[string]any{
				"type": "monolith", "databases": pgDatabases, "roles": []any{"reasonr"}, "schemaOnly": true,
				"source": map[string]any{"externalCluster": "previous"}}}}
			spec["externalClusters"] = []any{map[string]any{"name": "previous",
				"connectionParameters": map[string]any{"host": f.Cluster + "-rw", "user": "postgres", "dbname": "postgres"},
				"password":             map[string]any{"name": f.Cluster + "-superuser", "key": "password"}}}
			upgrade = append(upgrade, map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": meta(f.Cluster, 0), "spec": old})
			for _, v := range pgDatabases {
				db := v.(string)
				upgrade = append(upgrade,
					map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Publication", "metadata": meta(f.Cluster+"-"+db, 1),
						// A publication's name is the cluster's, not the database's.
						"spec": map[string]any{"cluster": map[string]any{"name": f.Cluster}, "dbname": db, "name": "reasonr_upgrade_" + db,
							"target": map[string]any{"allTables": true}}},
					map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Subscription", "metadata": meta(name+"-"+db, 2),
						"spec": map[string]any{"cluster": map[string]any{"name": name}, "dbname": db, "name": "reasonr_upgrade_" + db,
							// The publication's database, not the external cluster's own.
							"publicationName": "reasonr_upgrade_" + db, "publicationDBName": db, "externalClusterName": "previous",
							"parameters": subscriptionParameters(f.Version)}})
			}
			upgrade = append(upgrade, pgUpgradeJob(meta, f.Cluster, name)...)
		}
		if backedUp {
			clusters := map[string]string{name: d.Version}
			if f := d.From; f != nil {
				clusters[f.Cluster] = f.Version
			}
			stores = append(stores, pgArchiveHook(meta, clusters)...)
		}
		docs := append(stores,
			map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": meta(name, 0), "spec": spec},
			// The engine's configuration reaches it as postgres:5432, as in
			// the other ways: the serving cluster's primary (during a major
			// update the old one's until the upgrade Job turns it).
			alias("postgres", Ports["postgres"], map[string]any{"cnpg.io/cluster": serving, "cnpg.io/instanceRole": "primary"}),
		)
		if d.Instances > 1 {
			// The engine's: every instance of the serving cluster, ready or
			// not; the client takes the writable one (Connection).
			docs = append(docs, map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta("postgres-members", 0),
				"spec": map[string]any{"clusterIP": "None", "publishNotReadyAddresses": true,
					"selector": map[string]any{"cnpg.io/cluster": serving, "cnpg.io/podRole": "instance"},
					"ports":    []any{map[string]any{"name": "postgres", "port": Ports["postgres"]}}}})
			// Keycloak's: an address per instance, as JDBC takes one address
			// a name (keycloakDB).
			for i := 1; i <= d.Instances; i++ {
				m := meta(fmt.Sprintf("postgres-%d", i), 0)
				m["labels"] = map[string]any{"reasonr.dev/postgres-instance": strconv.Itoa(i)}
				docs = append(docs, map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": m,
					"spec": map[string]any{"publishNotReadyAddresses": true,
						"selector": map[string]any{"cnpg.io/cluster": serving, "cnpg.io/instanceName": fmt.Sprintf("%s-%d", serving, i)},
						"ports":    []any{map[string]any{"name": "postgres", "port": Ports["postgres"]}}}})
			}
		}
		if err := write("env/10-postgres.yaml", append(docs, upgrade...)...); err != nil {
			return nil, err
		}
	}
	if d := e.Dependencies["s3"]; d != nil && d.Placement == env.Kubernetes {
		// First: the backups' bucket and the cluster's WAL archive are on it.
		n := max(d.Instances, 1)
		envs := []any{
			map[string]any{"name": "RUSTFS_ACCESS_KEY", "valueFrom": secretRef("s3-access-key")},
			map[string]any{"name": "RUSTFS_SECRET_KEY", "valueFrom": secretRef("s3-secret-key")},
			map[string]any{"name": "RUSTFS_ADDRESS", "value": fmt.Sprintf(":%d", Ports["s3"])},
		}
		c := map[string]any{"name": "rustfs", "image": "rustfs/rustfs:" + d.Version, "args": []any{"/data"}, "env": envs,
			"ports":          []any{map[string]any{"containerPort": Ports["s3"]}},
			"readinessProbe": map[string]any{"httpGet": map[string]any{"path": "/health/ready", "port": Ports["s3"]}, "periodSeconds": 2},
			"volumeMounts":   []any{map[string]any{"name": "data", "mountPath": "/data"}}}
		spec := map[string]any{"serviceName": "s3", "replicas": n, "selector": map[string]any{"matchLabels": map[string]any{"app": "s3"}},
			"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": "s3"}},
				"spec": map[string]any{"containers": []any{c}}},
			"volumeClaimTemplates": []any{map[string]any{"metadata": map[string]any{"name": "data"},
				"spec": map[string]any{"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "2Gi"}}}}}}
		docs := []any{}
		if n > 1 {
			// One distributed store of n pods, a drive each (compiler plan
			// 0046): they find each other by the headless Service's names,
			// start together (its quorum) and update one at a time.
			delete(c, "args")
			c["env"] = append(envs, map[string]any{"name": "RUSTFS_VOLUMES",
				"value": fmt.Sprintf("http://s3-{0...%d}.s3-members.%s.svc.cluster.local:%d/data", n-1, ns, Ports["s3"])})
			spec["serviceName"] = "s3-members"
			spec["podManagementPolicy"] = "Parallel"
			docs = append(docs,
				map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta("s3-members", -2),
					"spec": map[string]any{"clusterIP": "None", "publishNotReadyAddresses": true, "selector": map[string]any{"app": "s3"},
						"ports": []any{map[string]any{"name": "s3", "port": Ports["s3"]}}}},
				map[string]any{"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": meta("s3", -2),
					"spec": map[string]any{"maxUnavailable": 1, "selector": map[string]any{"matchLabels": map[string]any{"app": "s3"}}}})
		}
		sts := map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": meta("s3", -2), "spec": spec}
		docs = append(docs, sts, alias("s3", Ports["s3"], map[string]any{"app": "s3"}, -2))
		if err := write("env/20-s3.yaml", docs...); err != nil {
			return nil, err
		}
	}
	if d := e.Dependencies["presidio"]; d != nil && d.Placement == env.Kubernetes {
		// Presidio's analyzer (compiler plan 0054): stateless, its NLP
		// models in its image; the engine's egress guard calls it inside
		// the cluster.
		port := Ports["presidio"]
		probe := map[string]any{"httpGet": map[string]any{"path": "/health", "port": port}, "periodSeconds": 5, "failureThreshold": 60}
		c := map[string]any{"name": "presidio", "image": "mcr.microsoft.com/presidio-analyzer:" + d.Version,
			"env":            []any{map[string]any{"name": "PORT", "value": strconv.Itoa(port)}},
			"ports":          []any{map[string]any{"name": "http", "containerPort": port}},
			"readinessProbe": probe, "startupProbe": probe,
			"resources": map[string]any{"requests": map[string]any{"cpu": "250m", "memory": "1Gi"}, "limits": map[string]any{"memory": "2Gi"}}}
		dep := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": meta("presidio", -2),
			"spec": map[string]any{"replicas": max(d.Instances, 1), "selector": map[string]any{"matchLabels": map[string]any{"app": "presidio"}},
				"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": "presidio"}},
					"spec": map[string]any{"containers": []any{c}}}}}
		if err := write("env/20-presidio.yaml", dep, alias("presidio", port, map[string]any{"app": "presidio"}, -2)); err != nil {
			return nil, err
		}
	}
	if d := e.Dependencies["clickhouse"]; d != nil && d.Placement == env.Kubernetes {
		// The analytics store (compiler plan 0047, A10): one server or a
		// cluster of n that each keep the whole data set, Keeper on each;
		// the engine's user reasonr, who makes the tenants' BI users. Its
		// rows are rebuilt from the event store (reasonrd analytics
		// rebuild), so it has no backups of its own.
		n := max(d.Instances, 1)
		envs := []any{
			map[string]any{"name": "CLICKHOUSE_USER", "value": "reasonr"},
			map[string]any{"name": "CLICKHOUSE_PASSWORD", "valueFrom": secretRef("clickhouse-password")},
			map[string]any{"name": "CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT", "value": "1"},
		}
		// Its HTTP interface's ping: the server's newer images leave no
		// shell to a probe's exec.
		probe := map[string]any{"httpGet": map[string]any{"path": "/ping", "port": 8123}, "periodSeconds": 2}
		conf := clickhouseConfig(n)
		c := map[string]any{"name": "clickhouse", "image": "clickhouse/clickhouse-server:" + d.Version, "env": envs,
			"ports":          []any{map[string]any{"name": "native", "containerPort": 9000}},
			"readinessProbe": probe,
			"volumeMounts": []any{map[string]any{"name": "data", "mountPath": "/var/lib/clickhouse"},
				map[string]any{"name": "config", "mountPath": "/etc/clickhouse-server/config.d/reasonr.xml", "subPath": "reasonr.xml"}}}
		sum := sha256.Sum256([]byte(conf))
		spec := map[string]any{"serviceName": "clickhouse", "replicas": n, "selector": map[string]any{"matchLabels": map[string]any{"app": "clickhouse"}},
			// A changed configuration rolls the servers, one at a time.
			"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": "clickhouse"},
				"annotations": map[string]any{"reasonr.dev/config": hex.EncodeToString(sum[:8])}},
				"spec": map[string]any{"containers": []any{c},
					"volumes": []any{map[string]any{"name": "config", "configMap": map[string]any{"name": "clickhouse"}}}}},
			"volumeClaimTemplates": []any{map[string]any{"metadata": map[string]any{"name": "data"},
				"spec": map[string]any{"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "10Gi"}}}}}}
		docs := []any{map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta("clickhouse", -2), "data": map[string]any{"reasonr.xml": conf}}}
		if n > 1 {
			// Each server by its name in the headless Service: its macro,
			// its address for the others' fetches and its Keeper's number
			// (the pod's ordinal + 1). They start together, Keeper's
			// quorum, and stop one at a time.
			c["env"] = append(envs,
				map[string]any{"name": "POD_NAME", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.name"}}},
				map[string]any{"name": "CH_NAME", "value": "$(POD_NAME).clickhouse-members"})
			c["command"] = []any{"sh", "-c", `export CH_KEEPER_ID=$(( ${POD_NAME##*-} + 1 )); exec /entrypoint.sh`}
			c["ports"] = []any{map[string]any{"name": "native", "containerPort": 9000}, map[string]any{"name": "interserver", "containerPort": 9009},
				map[string]any{"name": "keeper", "containerPort": 9181}, map[string]any{"name": "raft", "containerPort": 9234}}
			spec["serviceName"] = "clickhouse-members"
			spec["podManagementPolicy"] = "Parallel"
			docs = append(docs,
				map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta("clickhouse-members", -2),
					"spec": map[string]any{"clusterIP": "None", "publishNotReadyAddresses": true, "selector": map[string]any{"app": "clickhouse"},
						"ports": []any{map[string]any{"name": "native", "port": 9000}, map[string]any{"name": "interserver", "port": 9009},
							map[string]any{"name": "keeper", "port": 9181}, map[string]any{"name": "raft", "port": 9234}}}},
				map[string]any{"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": meta("clickhouse", -2),
					"spec": map[string]any{"maxUnavailable": 1, "selector": map[string]any{"matchLabels": map[string]any{"app": "clickhouse"}}}})
		}
		svc := map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta("clickhouse", -2),
			"spec": map[string]any{"selector": map[string]any{"app": "clickhouse"},
				"ports": []any{map[string]any{"name": "clickhouse", "port": Ports["clickhouse"], "targetPort": 9000}}}}
		sts := map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": meta("clickhouse", -2), "spec": spec}
		if err := write("env/20-clickhouse.yaml", append(docs, sts, svc)...); err != nil {
			return nil, err
		}
	}
	if d := e.Dependencies["keycloak"]; d != nil && d.Placement == env.Kubernetes && g.Preview != "" {
		// The environment's Keycloak, by its name in this namespace.
		svc := map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta("keycloak", 0),
			"spec": map[string]any{"type": "ExternalName", "externalName": "keycloak.reasonr-" + strings.TrimSuffix(e.Name, "-"+g.Preview) + ".svc.cluster.local"}}
		if err := write("env/30-keycloak.yaml", svc); err != nil {
			return nil, err
		}
	} else if d != nil && d.Placement == env.Kubernetes {
		docs := []any{
			map[string]any{"apiVersion": "k8s.keycloak.org/v2alpha1", "kind": "Keycloak", "metadata": meta("keycloak", 1),
				// The stock image of the version: the operator takes an image
				// it is given for one built already, unless told it is not.
				"spec": map[string]any{"instances": max(d.Instances, 1), "image": "quay.io/keycloak/keycloak:" + d.Version, "startOptimized": false,
					"db":       keycloakDB(e),
					"http":     map[string]any{"httpEnabled": true, "httpPort": Ports["keycloak"]},
					"hostname": map[string]any{"hostname": e.Domains.SSO, "strict": false},
					"proxy":    map[string]any{"headers": "xforwarded"}}},
			alias("keycloak", Ports["keycloak"], map[string]any{"app": "keycloak", "app.kubernetes.io/instance": "keycloak"}),
		}
		for i, r := range d.Realms {
			data, err := os.ReadFile(filepath.Join(e.Root, r))
			if err != nil {
				return nil, fmt.Errorf("the realm %s: %w (reasonr-auth realm makes it)", r, err)
			}
			var realm map[string]any
			if err := yaml.Unmarshal(data, &realm); err != nil {
				return nil, fmt.Errorf("the realm %s: %w", r, err)
			}
			docs = append(docs, map[string]any{"apiVersion": "k8s.keycloak.org/v2alpha1", "kind": "KeycloakRealmImport", "metadata": meta(fmt.Sprintf("realm-%d", i), 2),
				"spec": map[string]any{"keycloakCRName": "keycloak", "realm": realm}})
		}
		if err := write("env/30-keycloak.yaml", docs...); err != nil {
			return nil, err
		}
	}

	// The engine.
	config, err := os.ReadFile(e.ConfigFile())
	if err != nil {
		return nil, err
	}
	image := cmpOr(g.Image, appImage(e.Artifact.Image))
	var envs []any
	for _, name := range sortedKeys(secrets) {
		envs = append(envs, map[string]any{"name": secretVar(name), "valueFrom": secretRef(name)})
	}
	var names []string
	for k := range e.Engine.Env {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := refRe.ReplaceAllStringFunc(e.Engine.Env[k], func(m string) string {
			p := refRe.FindStringSubmatch(m)
			if p[1] == "secrets" {
				return "$(" + secretVar(p[2]) + ")"
			}
			return Connection(e, p[2])
		})
		envs = append(envs, map[string]any{"name": k, "value": v})
	}
	// The role with state (compiler plan 0046): a StatefulSet whose pods
	// every engine process reaches by their names in its headless Service.
	stateRole := e.StateRoleName()
	if stateRole != "" {
		envs = append(envs, map[string]any{"name": "REASONR_MEMBERS", "value": stateMembers(e, ns)})
	}
	container := func(args ...string) map[string]any {
		return map[string]any{"name": "engine", "image": image, "imagePullPolicy": "IfNotPresent",
			"args": append(args, "--config", "/etc/reasonr/engine.yaml", "--model", imageModel(config)), "env": envs,
			"volumeMounts": []any{map[string]any{"name": "config", "mountPath": "/etc/reasonr"}}}
	}
	volumes := []any{map[string]any{"name": "config", "configMap": map[string]any{"name": "engine"}}}
	migrateSpec := map[string]any{"restartPolicy": "OnFailure", "containers": []any{container("migrate")}, "volumes": volumes}
	if m := e.Engine.Migration; m != nil && m.RefuseRows > 0 {
		// The plan first (compiler plan 0046): a migration that would make
		// writes wait on a bigger table fails the Job before it runs.
		plan := container("migrate", "--plan", "--refuse-rows", fmt.Sprint(m.RefuseRows))
		plan["name"] = "plan"
		migrateSpec["initContainers"] = []any{plan}
	}
	sum := sha256.Sum256(config)
	configSum := hex.EncodeToString(sum[:8])
	docs := []any{
		map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta("engine", 1), "data": map[string]any{"engine.yaml": string(config)}},
		// The migration first (plan 0042 §5): a hook before the rollout.
		map[string]any{"apiVersion": "batch/v1", "kind": "Job", "metadata": map[string]any{"name": "engine-migrate", "namespace": ns,
			"annotations": map[string]any{"argocd.argoproj.io/hook": "Sync", "argocd.argoproj.io/sync-wave": "3", "argocd.argoproj.io/hook-delete-policy": "BeforeHookCreation"}},
			"spec": map[string]any{"backoffLimit": 20, "template": map[string]any{"spec": migrateSpec}}},
	}
	replicas := func(n int) int {
		if g.Hold {
			return 0
		}
		return n
	}
	roles := make([]string, 0, len(e.Engine.Roles))
	for r := range e.Engine.Roles {
		roles = append(roles, r)
	}
	sort.Strings(roles)
	engineConfig, _ := os.ReadFile(e.ConfigFile())
	metricsPort := MetricsPort(engineConfig)
	for _, r := range roles {
		name := "engine-" + strings.ReplaceAll(r, ",", "-")
		labels := map[string]any{"app": "engine", "role": strings.ReplaceAll(r, ",", "-")}
		c := container("serve", "--roles", r)
		c["ports"] = []any{map[string]any{"name": "http", "containerPort": Ports["engine"]}}
		if metricsPort > 0 {
			c["ports"] = append(c["ports"].([]any), map[string]any{"name": "metrics", "containerPort": metricsPort})
		}
		if stateRole != "" {
			c["env"] = append(slices.Clone(envs), map[string]any{"name": "REASONR_ROLE", "value": r})
		}
		if env.Gateway(r) {
			// A gateway (compiler plan 0049) forwards its writes to the api
			// role, behind the Service engine.
			ce, _ := c["env"].([]any)
			c["env"] = append(slices.Clone(ce), map[string]any{"name": "REASONR_GATEWAY_API", "value": fmt.Sprintf("http://engine:%d", Ports["engine"])})
		}
		probe := map[string]any{"httpGet": map[string]any{"path": "/readyz", "port": Ports["engine"]}, "periodSeconds": 5, "failureThreshold": 60}
		c["readinessProbe"] = probe
		c["livenessProbe"] = map[string]any{"httpGet": map[string]any{"path": "/healthz", "port": Ports["engine"]}, "periodSeconds": 10, "initialDelaySeconds": 60}
		if st := e.Engine.State[r]; st != nil {
			docs = append(docs, stateSet(meta, name, labels, c, volumes, st, replicas(e.Engine.Roles[r]), configSum)...)
			continue
		}
		m := meta(name, 4)
		m["labels"] = labels
		docs = append(docs, map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": m,
			"spec": map[string]any{"replicas": replicas(e.Engine.Roles[r]), "selector": map[string]any{"matchLabels": labels},
				// Rolling: one at a time, the new one ready first.
				"strategy": map[string]any{"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxUnavailable": 0, "maxSurge": 1}},
				// A changed engine.yaml rolls the processes: the pods read it at start.
				"template": map[string]any{"metadata": map[string]any{"labels": labels, "annotations": map[string]any{"reasonr.dev/config": configSum}},
					// The engine drains on SIGTERM (5 s out of the Service,
					// then the requests in flight): well within the grace.
					"spec": map[string]any{"containers": []any{c}, "volumes": volumes, "terminationGracePeriodSeconds": 30}}}})
		// A node drained for maintenance takes one replica at a time
		// (compiler plan 0046): the role keeps serving.
		if e.Engine.Roles[r] >= 2 {
			docs = append(docs, map[string]any{"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": meta(name, 4),
				"spec": map[string]any{"maxUnavailable": 1, "selector": map[string]any{"matchLabels": labels}}})
		}
	}
	// A kind's own steps after the rollout (engine.after), in order.
	for i, cmd := range e.Engine.After {
		docs = append(docs, map[string]any{"apiVersion": "batch/v1", "kind": "Job", "metadata": map[string]any{"name": fmt.Sprintf("engine-after-%d", i+1), "namespace": ns,
			"annotations": map[string]any{"argocd.argoproj.io/hook": "PostSync", "argocd.argoproj.io/sync-wave": strconv.Itoa(i), "argocd.argoproj.io/hook-delete-policy": "BeforeHookCreation"}},
			"spec": map[string]any{"backoffLimit": 20, "template": map[string]any{"spec": map[string]any{"restartPolicy": "OnFailure",
				"containers": []any{container(cmd...)}, "volumes": volumes}}}})
	}
	// The engine's Service in the first wave: Keycloak's realm reaches the
	// engine's phone provider by it, and its name resolves before the
	// engine runs.
	docs = append(docs, map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta("engine", 0),
		"spec": map[string]any{"selector": map[string]any{"app": "engine", "role": "api"}, "ports": []any{map[string]any{"name": "http", "port": Ports["engine"], "targetPort": Ports["engine"]}}}})
	// The gateways' Service (compiler plan 0049): the live screens and the
	// reads by it, apart from the processes that run commands.
	for _, r := range roles {
		if env.Gateway(r) {
			docs = append(docs, map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta("engine-gateway", 0),
				"spec": map[string]any{"selector": map[string]any{"app": "engine", "role": strings.ReplaceAll(r, ",", "-")},
					"ports": []any{map[string]any{"name": "http", "port": Ports["engine"], "targetPort": Ports["engine"]}}}})
			break
		}
	}
	if err := write("env/40-engine.yaml", docs...); err != nil {
		return nil, err
	}
	if d := e.Dependencies["monitoring"]; d != nil {
		mdocs, err := monitoringEnv(e, d, ns, meta, metricsPort)
		if err != nil {
			return nil, err
		}
		if err := write("env/50-monitoring.yaml", mdocs...); err != nil {
			return nil, err
		}
	}

	// A restore's last steps, before the engine takes traffic (§8): the
	// forget journal replayed from the environment backed up, at its
	// latest point; then every tenant's state verified.
	if r := g.Restore; r != nil && r.Since != "" {
		var hooks []any
		hook := func(name string, wave int, c map[string]any) map[string]any {
			return map[string]any{"apiVersion": "batch/v1", "kind": "Job", "metadata": map[string]any{"name": name, "namespace": ns,
				"annotations": map[string]any{"argocd.argoproj.io/hook": "Sync", "argocd.argoproj.io/sync-wave": strconv.Itoa(wave), "argocd.argoproj.io/hook-delete-policy": "BeforeHookCreation"}},
				"spec": map[string]any{"backoffLimit": 10, "template": map[string]any{"spec": map[string]any{"restartPolicy": "OnFailure",
					"containers": []any{c}, "volumes": volumes}}}}
		}
		replay := container("sensitive", "replay", "--since", r.Since)
		if r.JournalEnv != "" {
			// The journal's store read at the environment backed up.
			var replayEnv []any
			for _, v := range envs {
				if v := v.(map[string]any); v["name"] == r.JournalEnv {
					replayEnv = append(replayEnv, map[string]any{"name": r.JournalEnv, "value": strings.Replace(v["value"].(string), Connection(e, "postgres"),
						fmt.Sprintf("postgres.reasonr-%s.svc.cluster.local:%d", r.From, Ports["postgres"]), 1)})
					continue
				}
				replayEnv = append(replayEnv, v)
			}
			replay["env"] = replayEnv
		}
		hooks = append(hooks, hook("restore-replay", 5, replay))
		for i, t := range r.Tenants {
			hooks = append(hooks, hook("restore-verify-"+t, 6+i, container("verify", "--tenant", t)))
		}
		if e.Dependencies["clickhouse"] != nil {
			// ClickHouse keeps no backups: the restored namespace's own is
			// empty, its rows rebuilt from the restored event store
			// (compiler plan 0047).
			hooks = append(hooks, hook("restore-analytics", 6+len(r.Tenants), container("analytics", "rebuild")))
		}
		if err := write("env/45-restore.yaml", hooks...); err != nil {
			return nil, err
		}
	}

	// Vault kept initialised and unsealed; restored from the other
	// environment's latest snapshot in a restore.
	if d := e.Dependencies["vault"]; d != nil && d.Placement == env.Kubernetes {
		restore := ""
		if g.Restore != nil {
			restore = "latest"
		}
		keeper := vaultKeeper(meta, kmsKey(config), restore, max(d.Instances, 1))
		if g.Restore != nil {
			dep := keeper[len(keeper)-1].(map[string]any)
			c := dep["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
			for _, v := range c["env"].([]any) {
				if v := v.(map[string]any); v["name"] == "S3" {
					v["value"] = fmt.Sprintf("http://s3.reasonr-%s.svc.cluster.local:%d", g.Restore.From, Ports["s3"])
				}
			}
		}
		if err := write("env/05-vault.yaml", keeper...); err != nil {
			return nil, err
		}
	}
	// The backups: the bucket, PostgreSQL's schedule, Vault's snapshots,
	// every tenant's export.
	if backedUp {
		if err := write("env/50-backups.yaml", backups(e, meta, container, volumes, tenantsOf(config))...); err != nil {
			return nil, err
		}
	}

	// The image the engine runs: the artifact's with the model's program
	// (or, with tenants of several models, the model and its modules);
	// reasonr-deploy image builds it.
	if e.Artifact.Model != "" {
		df, err := appDockerfile(e, config)
		if err != nil {
			return nil, err
		}
		file := filepath.Join(out, "app", "Dockerfile")
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return nil, err
		}
		files = append(files, file)
		if err := os.WriteFile(file, []byte(df), 0o644); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// appImage is the image with the model: fareline-engine:0.7.6 →
// fareline-engine-app:0.7.6.
func appImage(image string) string {
	name, tag, ok := strings.Cut(image, ":")
	if !ok {
		return image + "-app"
	}
	return name + "-app:" + tag
}

// AppImage is the image the Kubernetes way runs.
func AppImage(e *env.Environment) string { return appImage(e.Artifact.Image) }

func secretVar(name string) string {
	return "SECRET_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(name))
}

// clickhouseConfig is the ClickHouse servers' configuration of a cluster of
// n: a table's last blocks' deduplication tokens kept (compiler plan 0047);
// of several, the cluster reasonr of the pods by their names, Keeper on
// each. A server's own name and Keeper's number come from its environment.
func clickhouseConfig(n int) string {
	var b strings.Builder
	b.WriteString(`<clickhouse>
  <!-- A table keeps its last blocks' deduplication tokens, so a batch the
       engine retries after a failure is written once. -->
  <merge_tree>
    <non_replicated_deduplication_window>10000</non_replicated_deduplication_window>
  </merge_tree>
`)
	if n > 1 {
		b.WriteString(`  <macros>
    <shard>1</shard>
    <replica from_env="CH_NAME"/>
  </macros>
  <interserver_http_host from_env="CH_NAME"/>
  <remote_servers>
    <reasonr>
      <shard>
        <internal_replication>true</internal_replication>
`)
		for i := range n {
			fmt.Fprintf(&b, "        <replica><host>clickhouse-%d.clickhouse-members</host><port>9000</port></replica>\n", i)
		}
		b.WriteString(`      </shard>
    </reasonr>
  </remote_servers>
  <keeper_server>
    <tcp_port>9181</tcp_port>
    <server_id from_env="CH_KEEPER_ID"/>
    <log_storage_path>/var/lib/clickhouse/coordination/log</log_storage_path>
    <snapshot_storage_path>/var/lib/clickhouse/coordination/snapshots</snapshot_storage_path>
    <raft_configuration>
`)
		for i := range n {
			fmt.Fprintf(&b, "      <server><id>%d</id><hostname>clickhouse-%d.clickhouse-members</hostname><port>9234</port></server>\n", i+1, i)
		}
		b.WriteString(`    </raft_configuration>
  </keeper_server>
  <zookeeper>
`)
		for i := range n {
			fmt.Fprintf(&b, "    <node><host>clickhouse-%d.clickhouse-members</host><port>9181</port></node>\n", i)
		}
		b.WriteString("  </zookeeper>\n")
	}
	b.WriteString("</clickhouse>\n")
	return b.String()
}

func secretRef(name string) map[string]any {
	return map[string]any{"secretKeyRef": map[string]any{"name": "reasonr-secrets", "key": name}}
}

// imageExtension is the model every tenant of the engine's configuration
// uses (tenants: {t: {extension: …}}), "" — the base; one is false when
// they use several. A model's program (reasonr build -o) holds one.
func imageExtension(config []byte) (ext string, one bool) {
	var c struct {
		Tenants map[string]struct {
			Extension string `yaml:"extension"`
		} `yaml:"tenants"`
	}
	_ = yaml.Unmarshal(config, &c)
	exts := map[string]bool{}
	for _, t := range c.Tenants {
		exts[t.Extension] = true
		ext = t.Extension
	}
	if len(exts) > 1 {
		return "", false
	}
	return ext, true
}

// imageModel is where the engine's image holds the model: its program
// /model.rrm when the tenants use one model, its sources /model otherwise.
func imageModel(config []byte) string {
	if _, one := imageExtension(config); one {
		return "/model.rrm"
	}
	return "/model"
}

// BuildProgram writes the program of the model in dir with extension ext
// ("" — the base) to file out: reasonr build -o, with the reasonr of
// $REASONR or of PATH, in the model's project.
var BuildProgram = func(dir, ext, out string) error {
	out, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	args := []string{"build", "-o", out}
	if ext != "" {
		args = append(args, "--extension", ext)
	}
	cmd := exec.Command(cmpOr(os.Getenv("REASONR"), "reasonr"), append(args, filepath.Base(dir))...)
	cmd.Dir = filepath.Dir(dir)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("reasonr build: %v\n%s", err, b)
	}
	return nil
}

// BuildCompiled writes the program of the model in dir with extension ext
// compiled to Go into goDir and the model file with no code for the
// interpreter to out: reasonr build --go goDir -o out (compiler plan 0055).
var BuildCompiled = func(dir, ext, goDir, out string) error {
	out, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	if goDir, err = filepath.Abs(goDir); err != nil {
		return err
	}
	args := []string{"build", "--go", goDir, "-o", out}
	if ext != "" {
		args = append(args, "--extension", ext)
	}
	cmd := exec.Command(cmpOr(os.Getenv("REASONR"), "reasonr"), append(args, filepath.Base(dir))...)
	cmd.Dir = filepath.Dir(dir)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("reasonr build --go: %v\n%s", err, b)
	}
	return nil
}

// compiledDockerfile is the engine image's build with the model's program
// compiled (artifact.compiled): reasonr-build of the manifest's engine
// version links the program's Go code into the engine, which replaces the
// image's, beside the model file.
func compiledDockerfile(e *env.Environment) (string, error) {
	manifest, err := os.ReadFile(filepath.Join(e.Root, e.Artifact.Compiled))
	if err != nil {
		return "", fmt.Errorf("artifact.compiled: %w", err)
	}
	var m struct {
		Engine string `yaml:"engine"`
	}
	if err := yaml.Unmarshal(manifest, &m); err != nil {
		return "", fmt.Errorf("artifact.compiled: %w", err)
	}
	_, version, ok := strings.Cut(strings.TrimSpace(m.Engine), " ")
	if !ok {
		return "", fmt.Errorf("artifact.compiled: %s has no engine: module version", e.Artifact.Compiled)
	}
	entry := cmpOr(e.Artifact.Entrypoint, "/reasonrd")
	var b strings.Builder
	fmt.Fprintf(&b, "# syntax=docker/dockerfile:1\n# The engine's image of %s: %s with its engine built anew with the model's\n# program compiled to Go, and the model file (reasonr-deploy image).\n", e.Name, e.Artifact.Image)
	fmt.Fprintf(&b, "FROM golang:%s AS build\nRUN go install github.com/reasonr-lang/reasonr-engine/cmd/reasonr-build@%s\nWORKDIR /build\nCOPY components.yaml ./\nCOPY compiled ./compiled\n", goVersion, version)
	b.WriteString("RUN CGO_ENABLED=0 reasonr-build -f components.yaml --compiled compiled -o /engine\n\n")
	fmt.Fprintf(&b, "FROM %s\nCOPY --from=build /engine %s\nCOPY model.rrm /model.rrm\n", e.Artifact.Image, entry)
	return b.String(), nil
}

// goVersion is the Go of the compiled engine's build: the framework's.
const goVersion = "1.27.4"

// appDockerfile is the engine image's build: the artifact's image and the
// model's program in /model.rrm; with tenants of several models, the
// model's sources in /model and module i of reasonr.yaml in /modules/i
// (REASONR_MODULES).
func appDockerfile(e *env.Environment, config []byte) (string, error) {
	var b strings.Builder
	if _, one := imageExtension(config); one {
		fmt.Fprintf(&b, "# The engine's image of %s: %s with the model's program (reasonr-deploy image).\nFROM %s\nCOPY model.rrm /model.rrm\n", e.Name, e.Artifact.Image, e.Artifact.Image)
		return b.String(), nil
	}
	mods, err := Modules(filepath.Join(e.Root, e.Artifact.Model))
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "# The engine's image of %s: %s with the model and its modules (reasonr-deploy image).\nFROM %s\nCOPY model /model\n", e.Name, e.Artifact.Image, e.Artifact.Image)
	var list []string
	for i, m := range mods {
		fmt.Fprintf(&b, "COPY modules/%d /modules/%d\n", i, i)
		list = append(list, fmt.Sprintf("%s=/modules/%d", m.Path, i))
	}
	if len(list) > 0 {
		fmt.Fprintf(&b, "ENV REASONR_MODULES=%s\n", strings.Join(list, ";"))
	}
	return b.String(), nil
}

// AppContext puts the engine image's build into dir: its Dockerfile and
// the model's program — or, with tenants of several models, the model
// (with its reasonr.yaml) and its modules. A program starts the engine at
// once, and the image carries no sources.
func AppContext(e *env.Environment, dir string) error {
	config, err := os.ReadFile(e.ConfigFile())
	if err != nil {
		return err
	}
	df, err := appDockerfile(e, config)
	if err != nil {
		return err
	}
	model := filepath.Join(e.Root, e.Artifact.Model)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if ext, one := imageExtension(config); one && e.Artifact.Compiled != "" {
		if df, err = compiledDockerfile(e); err != nil {
			return err
		}
		if err := BuildCompiled(model, ext, filepath.Join(dir, "compiled"), filepath.Join(dir, "model.rrm")); err != nil {
			return err
		}
		manifest, err := os.ReadFile(filepath.Join(e.Root, e.Artifact.Compiled))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "components.yaml"), manifest, 0o644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o644)
	} else if one {
		if err := BuildProgram(model, ext, filepath.Join(dir, "model.rrm")); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o644)
	} else if e.Artifact.Compiled != "" {
		return fmt.Errorf("artifact.compiled: the tenants use several models; a compiled engine holds one model's program")
	}
	mods, err := Modules(model)
	if err != nil {
		return err
	}
	if err := copyDir(model, filepath.Join(dir, "model")); err != nil {
		return err
	}
	if y, err := os.ReadFile(filepath.Join(filepath.Dir(model), "reasonr.yaml")); err == nil {
		if err := os.WriteFile(filepath.Join(dir, "model", "reasonr.yaml"), y, 0o644); err != nil {
			return err
		}
	}
	for i, m := range mods {
		if err := copyDir(m.Dir, filepath.Join(dir, "modules", strconv.Itoa(i))); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o644)
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
}

// KubernetesSecrets is the environment's secrets as Kubernetes Secrets,
// the values read from their references, never kept in the GitOps
// repository: reasonr-secrets, a key a secret, and postgres-reasonr, the
// PostgreSQL user's (basic-auth, CloudNativePG's). reasonr-deploy secrets
// --kubernetes prints them for kubectl apply; a preview's, in its
// namespace, are the environment's.
func KubernetesSecrets(e *env.Environment, preview string) ([]byte, error) {
	if e.Deploy != env.Kubernetes {
		return nil, fmt.Errorf("the environment deploys by %s, not by Kubernetes", e.Deploy)
	}
	if preview != "" {
		e = e.Preview(preview)
	}
	secrets, err := Secrets(e)
	if err != nil {
		return nil, err
	}
	ns := "reasonr-" + e.Name
	data := map[string]any{}
	for _, name := range sortedKeys(secrets) {
		v, err := secrets[name].value()
		if err != nil {
			return nil, fmt.Errorf("secret %s: %v", name, err)
		}
		data[name] = v
	}
	docs := []any{
		map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": ns}},
		map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "metadata": map[string]any{"name": "reasonr-secrets", "namespace": ns}, "stringData": data},
	}
	if p, ok := data["postgres-password"]; ok {
		docs = append(docs, map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/basic-auth",
			"metadata": map[string]any{"name": "postgres-reasonr", "namespace": ns}, "stringData": map[string]any{"username": "reasonr", "password": p}})
	}
	var b strings.Builder
	for i, d := range docs {
		if i > 0 {
			b.WriteString("---\n")
		}
		out, err := yaml.Marshal(d)
		if err != nil {
			return nil, err
		}
		b.Write(out)
	}
	return []byte(b.String()), nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// keycloakDB is Keycloak's database: the environment's PostgreSQL by its
// name, or every member of a Patroni cluster (its primary).
func keycloakDB(e *env.Environment) map[string]any {
	db := map[string]any{"vendor": "postgres", "database": "keycloak",
		"usernameSecret": map[string]any{"name": "postgres-reasonr", "key": "username"},
		"passwordSecret": map[string]any{"name": "postgres-reasonr", "key": "password"}}
	// A new connection gives up on an address that does not answer within
	// a second: during PostgreSQL's switchover the pool's, made towards the
	// stopping primary, held every sign-in for the pool's 5 s.
	if c := Connection(e, "postgres"); strings.Contains(c, ",") {
		db["url"] = "jdbc:postgresql://" + c + "/keycloak?targetServerType=primary&hostRecheckSeconds=1&connectTimeout=1"
	} else if d := e.Dependencies["postgres"]; d != nil && d.Placement == env.Kubernetes && d.Instances > 1 {
		// Every instance by its Service, then the primary's: it finds the
		// promoted one at once, not when the operator moves its label (up
		// to 3.5 s after); a new instance's name is reached by the last.
		var hosts []string
		for _, name := range append(pgInstanceServices(d), "postgres") {
			hosts = append(hosts, fmt.Sprintf("%s:%d", name, Ports["postgres"]))
		}
		db["url"] = "jdbc:postgresql://" + strings.Join(hosts, ",") + "/keycloak?targetServerType=primary&hostRecheckSeconds=1&connectTimeout=1"
	} else {
		db["url"] = fmt.Sprintf("jdbc:postgresql://postgres:%d/keycloak?connectTimeout=1", Ports["postgres"])
	}
	return db
}

// pgInstanceServices are the Services of a CloudNativePG cluster's
// instances, one each: postgres-1, postgres-2…
func pgInstanceServices(d *env.Dependency) []string {
	var out []string
	if d.Placement != env.Kubernetes || d.Instances < 2 {
		return out
	}
	for i := 1; i <= d.Instances; i++ {
		out = append(out, fmt.Sprintf("postgres-%d", i))
	}
	return out
}

// pgDatabases are the databases of the environment's PostgreSQL: the
// engine's, the audit store, Keycloak's.
var pgDatabases = []any{"reasonr", "audit", "keycloak"}

// cnpgSpec is a CloudNativePG cluster of the major version of n instances.
func cnpgSpec(version string, n int) map[string]any {
	return map[string]any{
		// Several: the operator updates the replicas first, then switches
		// the primary over to an updated one (compiler plan 0046), rather
		// than restarting it in place.
		"instances":           max(n, 1),
		"primaryUpdateMethod": "switchover",
		// A switchover's replica takes the released lease within a second,
		// not the two of the operator's default: the writes' wait
		// (compiler plan 0046, D4).
		"primaryLease": map[string]any{"retryPeriodSeconds": 1},
		"imageName":    cnpgImage(version),
		"storage":      map[string]any{"size": "2Gi"},
		// A replication slot left behind (a major update's subscription
		// stopped halfway) keeps the WAL it has not sent: past half the
		// volume the slot is given up rather than the disk filled and the
		// cluster stopped.
		"postgresql": map[string]any{"parameters": pgParameters(version)},
		// A major update's slot on this cluster follows its primary to a
		// replica (from PostgreSQL 17): a switchover here does not lose it.
		"replicationSlots": map[string]any{"highAvailability": map[string]any{"enabled": true, "synchronizeLogicalDecoding": pgMajor(version) >= 17}},
		"bootstrap": map[string]any{"initdb": map[string]any{"database": "reasonr", "owner": "reasonr",
			"secret": map[string]any{"name": "postgres-reasonr"},
			// The audit store and Keycloak's database, beside the engine's.
			"postInitSQL": []any{"CREATE DATABASE audit OWNER reasonr", "CREATE DATABASE keycloak OWNER reasonr"}}},
	}
}

// cnpgImage is CloudNativePG's image of the major version (from 19 only
// the suffixed tags): the standard one, on Debian trixie. The WAL archive
// and the backups run in the Barman Cloud plugin's sidecar, not in the
// instance; the system image, which carried Barman Cloud for the
// operator's own archive, stayed one release (0.7.8) so a rollback to the
// release before could archive again.
func cnpgImage(version string) string {
	return "ghcr.io/cloudnative-pg/postgresql:" + version + "-standard-trixie"
}

// pgParameters are a CloudNativePG cluster's: a major update's
// subscriptions copy tables in parallel — a WAL sender, a slot and (from
// 18) a replication origin each — a slot left behind keeps at most half
// the volume's WAL, and (from 17) the replicas keep the logical slots.
func pgParameters(version string) map[string]any {
	p := map[string]any{"max_slot_wal_keep_size": "1GB", "max_wal_senders": "32", "max_replication_slots": "32",
		"max_logical_replication_workers": "12", "max_sync_workers_per_subscription": "3"}
	if pgMajor(version) >= 17 {
		// The replicas take the logical slots over (synchronizeLogicalDecoding).
		p["sync_replication_slots"], p["hot_standby_feedback"] = "on", "on"
	}
	if pgMajor(version) >= 18 {
		p["max_active_replication_origins"] = "32"
	}
	return p
}

// subscriptionParameters are a major update's subscription's from the old
// cluster of the version: rows written as its owner, a superuser (as the
// tables' owner, row-level security refuses them); from 17 its slot one a
// switchover of the old cluster keeps.
func subscriptionParameters(from string) map[string]any {
	p := map[string]any{"run_as_owner": "true"}
	if pgMajor(from) >= 17 {
		p["failover"] = "true"
	}
	return p
}

func pgMajor(version string) int {
	n, _ := strconv.Atoi(version)
	return n
}

// stateMembers are the instances of the role with state by their pods'
// names in its headless Service: "1=engine-node-0.engine-node.<ns>.svc.cluster.local,…".
func stateMembers(e *env.Environment, ns string) string {
	r := e.StateRoleName()
	name := "engine-" + r
	parts := make([]string, e.Engine.Roles[r])
	for i := range parts {
		parts[i] = fmt.Sprintf("%d=%s-%d.%s.%s.svc.cluster.local", i+1, name, i, name, ns)
	}
	return strings.Join(parts, ",")
}

// stateSet is a role with state (compiler plan 0046): a StatefulSet whose
// pods start together (a cluster forms of all of them) and update one at a
// time, the highest first, each ready — caught up — before the next; a
// claim each for REASONR_STATE; the headless Service that names them,
// resolved before they are ready; at most one away for a node's
// maintenance. A pod finds its number by its name (REASONR_MEMBERS).
func stateSet(meta func(string, int) map[string]any, name string, labels map[string]any, c map[string]any, volumes []any, st *env.StateRole, replicas int, configSum string) []any {
	c["env"] = append(c["env"].([]any), map[string]any{"name": "REASONR_STATE", "value": "/var/lib/reasonr"})
	c["volumeMounts"] = append(slices.Clone(c["volumeMounts"].([]any)), map[string]any{"name": "state", "mountPath": "/var/lib/reasonr"})
	var ports []any
	for i, p := range st.Ports {
		c["ports"] = append(c["ports"].([]any), map[string]any{"containerPort": p})
		ports = append(ports, map[string]any{"name": fmt.Sprintf("state-%d", i+1), "port": p, "targetPort": p})
	}
	size := st.Volume
	if size == "" {
		size = "1Gi"
	}
	m := meta(name, 4)
	m["labels"] = labels
	svc := meta(name, 4)
	return []any{
		map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": svc,
			"spec": map[string]any{"clusterIP": "None", "publishNotReadyAddresses": true, "selector": labels, "ports": ports}},
		map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": m,
			"spec": map[string]any{"serviceName": name, "replicas": replicas, "podManagementPolicy": "Parallel",
				"updateStrategy": map[string]any{"type": "RollingUpdate"},
				"selector":       map[string]any{"matchLabels": labels},
				"template": map[string]any{"metadata": map[string]any{"labels": labels, "annotations": map[string]any{"reasonr.dev/config": configSum}},
					"spec": map[string]any{"containers": []any{c}, "volumes": volumes, "terminationGracePeriodSeconds": 30}},
				"volumeClaimTemplates": []any{map[string]any{"metadata": map[string]any{"name": "state"},
					"spec": map[string]any{"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": size}}}}}}},
		map[string]any{"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": meta(name, 4),
			"spec": map[string]any{"maxUnavailable": 1, "selector": map[string]any{"matchLabels": labels}}},
	}
}
