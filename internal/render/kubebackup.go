package render

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/reasonr-lang/reasonr-deploy/internal/env"
)

// The Kubernetes way's Vault and backups (plan 0042 §6, §8): Vault keeps
// its data in raft on a volume, kept initialised and unsealed by the
// keeper; the backups go to the environment's S3 in the bucket backups,
// versioned and locked: PostgreSQL by CloudNativePG (Barman Cloud: the WAL
// and a daily base backup, so any point of the last 30 days), Vault by a
// daily raft snapshot, every tenant by a daily logical export
// (reasonrd export), kept a year.

// toolsImage has kubectl, curl, jq and the AWS CLI: the keeper's and the
// backups' jobs.
const toolsImage = "alpine/k8s:1.37.4"

// The backups' bucket and its prefixes.
const (
	backupBucket   = "backups"
	postgresPrefix = "postgres"
	vaultPrefix    = "vault"
	logicalPrefix  = "logical"
)

// vaultHCL is Vault's configuration: raft on the volume, plain HTTP inside
// the cluster.
const vaultHCL = `ui = false
disable_mlock = true
listener "tcp" {
  address = "[::]:8200"
  cluster_address = "[::]:8201"
  tls_disable = 1
}
storage "raft" {
  path = "/vault/data"
}
api_addr = "http://vault:8200"
cluster_addr = "http://vault-0.vault-internal:8201"
`

// vaultValues are the Vault chart's values: one server on raft.
func vaultValues(n int) map[string]any {
	server := map[string]any{
		"standalone":  map[string]any{"enabled": true, "config": vaultHCL},
		"dataStorage": map[string]any{"enabled": true, "size": "1Gi"},
		"service":     map[string]any{"port": Ports["vault"]},
		// No Kubernetes auth: no binding of the cluster's to share.
		"authDelegator": map[string]any{"enabled": false},
	}
	if n > 1 {
		// A raft cluster of n pods (compiler plan 0046), each joining the
		// others; updated a pod at a time, each unsealed again by the keeper
		// (ready only then) before the next — the chart's OnDelete would
		// leave a new version waiting for someone to delete the pods.
		joins := ""
		for i := range n {
			joins += fmt.Sprintf("  retry_join {\n    leader_api_addr = \"http://vault-%d.vault-internal:%d\"\n  }\n", i, Ports["vault"])
		}
		server["standalone"] = map[string]any{"enabled": false}
		server["ha"] = map[string]any{"enabled": true, "replicas": n, "raft": map[string]any{"enabled": true, "setNodeId": true,
			"config": strings.Replace(vaultHAHCL, "  path = \"/vault/data\"\n", "  path = \"/vault/data\"\n"+joins, 1)}}
		server["updateStrategyType"] = "RollingUpdate"
		// Apart where the cluster has nodes enough; on one node (a local
		// cluster) together rather than pending.
		server["affinity"] = `podAntiAffinity:
  preferredDuringSchedulingIgnoredDuringExecution:
    - weight: 100
      podAffinityTerm:
        labelSelector:
          matchLabels:
            app.kubernetes.io/name: vault
            component: server
        topologyKey: kubernetes.io/hostname
`
	}
	return map[string]any{
		"fullnameOverride": "vault",
		"server":           server,
		"injector":         map[string]any{"enabled": false},
	}
}

// vaultHAHCL is a raft member's configuration: its own addresses by the
// chart's (the pod's name, the headless Service vault-internal).
const vaultHAHCL = `ui = false
disable_mlock = true
listener "tcp" {
  address = "[::]:8200"
  cluster_address = "[::]:8201"
  tls_disable = 1
}
storage "raft" {
  path = "/vault/data"
}
service_registration "kubernetes" {}
`

// keeperScript keeps Vault initialised, unsealed and set up as the compose
// way's role does: the transit engine, the KMS's key and policy, the
// engine's token (the environment's secret vault-token, with the KMS's
// policy only, renewed) and the snapshots' token. The unseal key and the
// root token are in the Secret vault-keys: copy it offline. With RESTORE
// (a snapshot's key in the backups' bucket) a new Vault is first restored
// from it and unsealed with vault-keys copied from the environment backed
// up (a drill).
const keeperScript = `#!/bin/bash
set -u
V=http://vault:8200
# The members to unseal, the first initialised: the Service alone, or each
# pod of a raft cluster (compiler plan 0046).
M=${MEMBERS:-$V}
F=${M%% *}
secret() { kubectl get secret "$1" -o jsonpath="{.data.$2}" 2>/dev/null | base64 -d; }
call() { curl -fsS -H "X-Vault-Token: $1" "${@:2}"; }
configured=0
renewed=0
while true; do
  sleep 3
  st=$(curl -fsS "$F/v1/sys/seal-status") || continue
  if [ "$(jq -r .initialized <<<"$st")" = false ]; then
    if [ -n "${RESTORE:-}" ]; then
      # A restore: the snapshot fetched first (latest: the newest), so a
      # failure leaves Vault as it was.
      snap=$RESTORE
      if [ "$snap" = latest ]; then
        snap=$(aws --endpoint-url "$S3" s3 ls "s3://$BUCKET/vault/" | awk '{print $4}' | sort | tail -1)
        [ -n "$snap" ] && snap=vault/$snap
      fi
      [ -n "$snap" ] && aws --endpoint-url "$S3" s3 cp --quiet "s3://$BUCKET/$snap" /tmp/vault.snap || { echo "vault: no snapshot yet"; continue; }
    fi
    init=$(curl -fsS -X PUT "$F/v1/sys/init" -d '{"secret_shares":1,"secret_threshold":1}') || continue
    key=$(jq -r '.keys_base64[0]' <<<"$init")
    root=$(jq -r .root_token <<<"$init")
    if [ -n "${RESTORE:-}" ]; then
      # The new Vault takes the snapshot, then the keys it was made with.
      # Just initialised, it restarts its raft: the snapshot is given again
      # until it is taken; the Secret vault-restored says it was.
      curl -fsS -X PUT "$F/v1/sys/unseal" -d "{\"key\":\"$key\"}" >/dev/null
      restored=0
      for _ in $(seq 1 60); do
        if call "$root" "$F/v1/sys/leader" | jq -e .is_self >/dev/null &&
          call "$root" -X POST --data-binary @/tmp/vault.snap "$F/v1/sys/storage/raft/snapshot-force"; then
          restored=1
          break
        fi
        sleep 2
      done
      [ $restored = 1 ] && kubectl create secret generic vault-restored --from-literal=snapshot="$snap" >/dev/null || exit 1
      echo "vault: restored from $snap"
    else
      kubectl create secret generic vault-keys --from-literal=unseal="$key" --from-literal=root="$root" || exit 1
      echo "vault: initialised; copy the Secret vault-keys offline"
    fi
    continue
  fi
  if [ -n "${RESTORE:-}" ] && ! kubectl get secret vault-restored >/dev/null 2>&1; then
    echo "vault: initialised but not restored from its snapshot: delete the environment and restore it again"
    exit 1
  fi
  # Every member unsealed, a pod restarted by an update too; one not
  # joined yet (not initialised) is left to its retry_join.
  sealed=0
  for m in $M; do
    s=$(curl -fsS "$m/v1/sys/seal-status") || { sealed=1; continue; }
    [ "$(jq -r .initialized <<<"$s")" = true ] && [ "$(jq -r .sealed <<<"$s")" = true ] || continue
    key=$(secret vault-keys unseal) && curl -fsS -X PUT "$m/v1/sys/unseal" -d "{\"key\":\"$key\"}" >/dev/null && echo "vault: $m unsealed"
    sealed=1
  done
  [ "$(jq -r .sealed <<<"$st")" = true ] && continue
  root=$(secret vault-keys root) || continue
  if [ $configured = 0 ]; then
    call "$root" -X POST "$V/v1/sys/mounts/transit" -d '{"type":"transit"}' >/dev/null 2>&1
    call "$root" -X POST "$V/v1/transit/keys/$KEY" >/dev/null || continue
    call "$root" -X PUT "$V/v1/sys/policies/acl/reasonr-kms" -d "$(jq -n --arg k "$KEY" '{policy: "path \"transit/encrypt/\($k)\" { capabilities = [\"update\"] }\npath \"transit/decrypt/\($k)\" { capabilities = [\"update\"] }\npath \"transit/datakey/*/\($k)\" { capabilities = [\"update\"] }\npath \"transit/keys/\($k)\" { capabilities = [\"read\"] }"}')" || continue
    call "$root" -X PUT "$V/v1/sys/policies/acl/reasonr-snapshot" -d '{"policy":"path \"sys/storage/raft/snapshot\" { capabilities = [\"read\"] }"}' || continue
    if ! call "$VAULT_TOKEN" "$V/v1/auth/token/lookup-self" >/dev/null 2>&1; then
      call "$root" -X POST "$V/v1/auth/token/create-orphan" -d "$(jq -n --arg id "$VAULT_TOKEN" '{id: $id, policies: ["reasonr-kms"], period: "768h", display_name: "reasonr-engine"}')" >/dev/null || continue
      echo "vault: the engine's token made"
    fi
    if ! kubectl get secret vault-snapshot >/dev/null 2>&1; then
      t=$(call "$root" -X POST "$V/v1/auth/token/create-orphan" -d '{"policies":["reasonr-snapshot"],"period":"768h","display_name":"reasonr-snapshot"}' | jq -r .auth.client_token) || continue
      kubectl create secret generic vault-snapshot --from-literal=token="$t" || continue
    fi
    configured=1
    echo "vault: ready"
  fi
  # The periodic tokens renewed daily.
  if [ $(( $(date +%s) - renewed )) -gt 86400 ]; then
    call "$VAULT_TOKEN" -X POST "$V/v1/auth/token/renew-self" >/dev/null &&
      call "$(secret vault-snapshot token)" -X POST "$V/v1/auth/token/renew-self" >/dev/null && renewed=$(date +%s)
  fi
done
`

// kmsKey is the transit key the engine's configuration names
// (crypto.kms.key), reasonr by default.
func kmsKey(config []byte) string {
	var c struct {
		Crypto struct {
			KMS struct {
				Key string `yaml:"key"`
			} `yaml:"kms"`
		} `yaml:"crypto"`
	}
	_ = yaml.Unmarshal(config, &c)
	return cmpOr(c.Crypto.KMS.Key, "reasonr")
}

// s3Env is the AWS CLI's access to the environment's S3.
func s3Env() []any {
	return []any{
		map[string]any{"name": "AWS_ACCESS_KEY_ID", "valueFrom": secretRef("s3-access-key")},
		map[string]any{"name": "AWS_SECRET_ACCESS_KEY", "valueFrom": secretRef("s3-secret-key")},
		map[string]any{"name": "AWS_DEFAULT_REGION", "value": "us-east-1"},
		map[string]any{"name": "S3", "value": fmt.Sprintf("http://s3:%d", Ports["s3"])},
		map[string]any{"name": "BUCKET", "value": backupBucket},
	}
}

// vaultKeeper is the keeper's ServiceAccount, its Role (the namespace's
// Secrets), the script and its Deployment.
func vaultKeeper(meta func(string, int) map[string]any, key, restore string, n int) []any {
	envs := append(s3Env(),
		map[string]any{"name": "VAULT_TOKEN", "valueFrom": secretRef("vault-token")},
		map[string]any{"name": "KEY", "value": key})
	if n > 1 {
		var members []string
		for i := range n {
			members = append(members, fmt.Sprintf("http://vault-%d.vault-internal:%d", i, Ports["vault"]))
		}
		envs = append(envs, map[string]any{"name": "MEMBERS", "value": strings.Join(members, " ")})
	}
	if restore != "" {
		envs = append(envs, map[string]any{"name": "RESTORE", "value": restore})
	}
	labels := map[string]any{"app": "vault-keeper"}
	return []any{
		map[string]any{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": meta("vault-keeper", -1)},
		map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": meta("vault-keeper", -1),
			"rules": []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"secrets"}, "verbs": []any{"get", "create"}}}},
		map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding", "metadata": meta("vault-keeper", -1),
			"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "vault-keeper"},
			"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "vault-keeper"}}},
		map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta("vault-keeper", -1), "data": map[string]any{"keeper.sh": keeperScript}},
		map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": meta("vault-keeper", -1),
			"spec": map[string]any{"replicas": 1, "selector": map[string]any{"matchLabels": labels},
				"template": map[string]any{"metadata": map[string]any{"labels": labels},
					"spec": map[string]any{"serviceAccountName": "vault-keeper",
						"containers": []any{map[string]any{"name": "keeper", "image": toolsImage, "command": []any{"bash", "/keeper/keeper.sh"},
							"env": envs, "volumeMounts": []any{map[string]any{"name": "keeper", "mountPath": "/keeper"}}}},
						"volumes": []any{map[string]any{"name": "keeper", "configMap": map[string]any{"name": "vault-keeper"}}}}}}},
	}
}

// bucketScript makes the backups' bucket: versioned, locked (a stolen
// credential cannot delete a backup for 30 days), the logical exports
// kept a year and the snapshots 30 days.
const bucketScript = `set -eu
a="aws --endpoint-url $S3"
if ! $a s3api head-bucket --bucket "$BUCKET" 2>/dev/null; then
  $a s3api create-bucket --bucket "$BUCKET" --object-lock-enabled-for-bucket
fi
$a s3api put-bucket-versioning --bucket "$BUCKET" --versioning-configuration Status=Enabled
$a s3api put-object-lock-configuration --bucket "$BUCKET" \
  --object-lock-configuration '{"ObjectLockEnabled":"Enabled","Rule":{"DefaultRetention":{"Mode":"GOVERNANCE","Days":30}}}'
$a s3api put-bucket-lifecycle-configuration --bucket "$BUCKET" --lifecycle-configuration '{"Rules":[
  {"ID":"logical","Status":"Enabled","Filter":{"Prefix":"logical/"},"Expiration":{"Days":365},"NoncurrentVersionExpiration":{"NoncurrentDays":30}},
  {"ID":"vault","Status":"Enabled","Filter":{"Prefix":"vault/"},"Expiration":{"Days":30},"NoncurrentVersionExpiration":{"NoncurrentDays":30}}]}'
echo "the bucket $BUCKET: versioned, locked 30 days"
`

// snapshotScript is the daily raft snapshot of Vault.
const snapshotScript = `set -eu
f=/tmp/vault-$(date -u +%Y-%m-%dT%H%M%SZ).snap
# A standby redirects to the active node, whose snapshot it is; one
# that is not a whole archive is not uploaded (the job repeats).
curl -fsSL -H "X-Vault-Token: $VAULT_SNAPSHOT_TOKEN" http://vault:8200/v1/sys/storage/raft/snapshot -o "$f"
gzip -t "$f"
aws --endpoint-url "$S3" s3 cp "$f" "s3://$BUCKET/vault/$(basename "$f")"
`

// uploadScript uploads the tenants' exports the init container wrote.
const uploadScript = `set -eu
d=$(date -u +%Y-%m-%dT%H%M%SZ)
for f in /backup/*.ndjson; do
  t=$(basename "$f" .ndjson)
  aws --endpoint-url "$S3" s3 cp "$f" "s3://$BUCKET/logical/$t/$d.ndjson"
done
`

// backups are the bucket's job, the PostgreSQL cluster's schedule, the
// Vault snapshots' and the logical exports' CronJobs. engine is the
// engine's container (the export runs in its image with its
// configuration).
func backups(e *env.Environment, meta func(string, int) map[string]any, engine func(...string) map[string]any, volumes []any, tenants []string) []any {
	var docs []any
	job := func(script string, envs []any) map[string]any {
		return map[string]any{"restartPolicy": "OnFailure",
			"containers": []any{map[string]any{"name": "backup", "image": toolsImage, "command": []any{"bash", "-c", script}, "env": envs}}}
	}
	if d := e.Dependencies["s3"]; d != nil && d.Placement == env.Kubernetes {
		bucket := map[string]any{"apiVersion": "batch/v1", "kind": "Job", "metadata": meta("backups-bucket", -1),
			"spec": map[string]any{"backoffLimit": 30, "template": map[string]any{"spec": job(bucketScript, s3Env())}}}
		bucket["metadata"].(map[string]any)["annotations"].(map[string]any)["argocd.argoproj.io/hook"] = "Sync"
		bucket["metadata"].(map[string]any)["annotations"].(map[string]any)["argocd.argoproj.io/hook-delete-policy"] = "BeforeHookCreation"
		docs = append(docs, bucket)
	}
	// A run missed while the cluster was down starts with it, before Vault
	// is unsealed and the S3 ready: its retries span about ten minutes.
	daily := func(name, schedule string, spec map[string]any) map[string]any {
		return map[string]any{"apiVersion": "batch/v1", "kind": "CronJob", "metadata": meta(name, 5),
			"spec": map[string]any{"schedule": schedule, "concurrencyPolicy": "Forbid", "successfulJobsHistoryLimit": 3, "failedJobsHistoryLimit": 3,
				"jobTemplate": map[string]any{"spec": map[string]any{"backoffLimit": 6, "template": map[string]any{"spec": spec}}}}}
	}
	if d := e.Dependencies["postgres"]; d != nil && d.Placement == env.Kubernetes {
		// Named by its cluster: its cluster is immutable, a major update's new
		// cluster has a schedule of its own.
		cluster := cmpOr(d.Cluster, "postgres")
		scheduled := backupMethod()
		scheduled["schedule"], scheduled["immediate"], scheduled["backupOwnerReference"] = "0 0 2 * * *", true, "self"
		scheduled["cluster"] = map[string]any{"name": cluster}
		docs = append(docs, map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "ScheduledBackup", "metadata": meta(cluster+"-daily", 5),
			"spec": scheduled})
	}
	if d := e.Dependencies["vault"]; d != nil && d.Placement == env.Kubernetes {
		docs = append(docs, daily("vault-snapshot", "15 2 * * *", job(snapshotScript,
			append(s3Env(), map[string]any{"name": "VAULT_SNAPSHOT_TOKEN", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "vault-snapshot", "key": "token"}}}))))
	}
	// Every tenant's export, then their upload.
	var exports []any
	for _, t := range tenants {
		c := engine("export", "--tenant", t, "--out", "/backup/"+t+".ndjson")
		c["name"] = "export-" + t
		c["volumeMounts"] = append(c["volumeMounts"].([]any), map[string]any{"name": "backup", "mountPath": "/backup"})
		delete(c, "ports")
		exports = append(exports, c)
	}
	spec := job(uploadScript, s3Env())
	spec["initContainers"] = exports
	spec["containers"].([]any)[0].(map[string]any)["volumeMounts"] = []any{map[string]any{"name": "backup", "mountPath": "/backup"}}
	spec["volumes"] = append(append([]any{}, volumes...), map[string]any{"name": "backup", "emptyDir": map[string]any{}})
	docs = append(docs, daily("logical-export", "30 2 * * *", spec))
	return docs
}

// barmanPlugin is CloudNativePG's Barman Cloud plugin: its backups, WAL
// archive and recovery (1.32 removes the operator's own).
const barmanPlugin = "barman-cloud.cloudnative-pg.io"

// postgresStore is the object store of the CloudNativePG clusters'
// backups: the bucket of the S3 at endpoint, compressed; retention, how
// long the backups are kept ("" — the store is only read).
// Its WAL restored eight files at a time: a file not found marks the end
// of the archive, and the next request fails at once. A replica promoted
// in a switchover asks the archive less (compiler plan 0046, D4).
func postgresStore(meta func(string, int) map[string]any, name, endpoint, retention string) map[string]any {
	cred := func(key string) map[string]any { return map[string]any{"name": "reasonr-secrets", "key": key} }
	spec := map[string]any{"configuration": map[string]any{
		"destinationPath": "s3://" + backupBucket + "/" + postgresPrefix,
		"endpointURL":     endpoint,
		"s3Credentials":   map[string]any{"accessKeyId": cred("s3-access-key"), "secretAccessKey": cred("s3-secret-key")},
		"wal":             map[string]any{"compression": "gzip", "maxParallel": 8},
		"data":            map[string]any{"compression": "gzip"},
	}}
	if retention != "" {
		spec["retentionPolicy"] = retention
	}
	return map[string]any{"apiVersion": "barmancloud.cnpg.io/v1", "kind": "ObjectStore", "metadata": meta(name, -2), "spec": spec}
}

// postgresPlugin is a cluster's use of the store: under pg<major>, so a
// major update starts its own chain, as in the other ways.
func postgresPlugin(store, major string) map[string]any {
	return map[string]any{"name": barmanPlugin, "parameters": map[string]any{"barmanObjectName": store, "serverName": "pg" + major}}
}

// postgresArchive makes a cluster backed up by the Barman Cloud plugin:
// its WAL archived and its base backups taken under pg<major>, to the
// backups' store. A cluster the operator archived for itself takes the
// plugin's sidecar first (pgArchiveHook): once the plugin archives, a
// primary without the sidecar cannot be switched over — its demotion
// archives its last WAL through it — and the operator recreates it in
// place, seconds of writes refused (16 s of sign-ins on C1).
func postgresArchive(spec map[string]any, major string) {
	p := postgresPlugin("backups", major)
	p["isWALArchiver"] = true
	spec["plugins"] = []any{p}
}

// pgArchiveHook is a sync hook before the clusters (compiler plan 0046):
// a cluster the operator archived for itself — the release before —
// takes the plugin without its archive first, its sidecar rolled out on
// every instance with a switchover, and the sync goes on to give the
// plugin the archive, which changes no pod. A new cluster and one that
// has the sidecar pass at once. clusters are the clusters by their major.
func pgArchiveHook(meta func(string, int) map[string]any, clusters map[string]string) []any {
	var list []string
	for name, major := range clusters {
		list = append(list, name+"="+major)
	}
	sortStrings(list)
	job := meta("postgres-archive", -1)
	job["annotations"].(map[string]any)["argocd.argoproj.io/hook"] = "Sync"
	job["annotations"].(map[string]any)["argocd.argoproj.io/hook-delete-policy"] = "BeforeHookCreation"
	return []any{
		map[string]any{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": meta("postgres-archive", -2)},
		map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": meta("postgres-archive", -2),
			"rules": []any{
				map[string]any{"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": []any{"get", "list"}},
				map[string]any{"apiGroups": []any{"postgresql.cnpg.io"}, "resources": []any{"clusters"}, "verbs": []any{"get", "patch"}},
			}},
		map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding", "metadata": meta("postgres-archive", -2),
			"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "postgres-archive"},
			"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "postgres-archive"}}},
		map[string]any{"apiVersion": "batch/v1", "kind": "Job", "metadata": job,
			"spec": map[string]any{"backoffLimit": 3, "activeDeadlineSeconds": 1800, "template": map[string]any{"spec": map[string]any{
				"restartPolicy": "OnFailure", "serviceAccountName": "postgres-archive",
				"containers": []any{map[string]any{"name": "archive", "image": toolsImage, "command": []any{"bash", "-c", pgArchiveScript},
					"env": []any{map[string]any{"name": "CLUSTERS", "value": strings.Join(list, " ")}}}}}}}},
	}
}

const pgArchiveScript = `set -eu
for c in $CLUSTERS; do
  name=${c%%=*} major=${c#*=}
  kubectl get clusters.postgresql.cnpg.io "$name" >/dev/null 2>&1 || continue   # a new cluster starts with the plugin
  if ! kubectl get clusters.postgresql.cnpg.io "$name" -o jsonpath='{.spec.plugins[*].name}' | grep -q barman-cloud.cloudnative-pg.io; then
    kubectl patch clusters.postgresql.cnpg.io "$name" --type merge -p "{\"spec\":{\"plugins\":[{\"name\":\"barman-cloud.cloudnative-pg.io\",\"isWALArchiver\":false,\"parameters\":{\"barmanObjectName\":\"backups\",\"serverName\":\"pg$major\"}}]}}"
    echo "postgres: $name takes the Barman Cloud plugin's sidecar"
    sleep 5
  fi
  for i in $(seq 1 900); do
    missing=$(kubectl get pod -l "cnpg.io/cluster=$name,cnpg.io/podRole=instance" -o jsonpath='{range .items[*]}{.metadata.name} {.spec.initContainers[*].name}{"\n"}{end}' | grep -vc plugin-barman-cloud || true)
    phase=$(kubectl get clusters.postgresql.cnpg.io "$name" -o jsonpath='{.status.phase}')
    [ "$missing" = 0 ] && [ "$phase" = "Cluster in healthy state" ] && break
    sleep 2
  done
  [ "$missing" = 0 ] || { echo "postgres: $name's instances without the sidecar"; exit 1; }
  echo "postgres: $name has the sidecar on every instance"
done
`

// backupMethod is a scheduled backup's method: the plugin's.
func backupMethod() map[string]any {
	return map[string]any{"method": "plugin", "pluginConfiguration": map[string]any{"name": barmanPlugin}}
}

// tenantsOf are the tenants the engine's configuration serves (tenants:),
// default without them.
func tenantsOf(config []byte) []string {
	var c struct {
		Tenants map[string]any `yaml:"tenants"`
	}
	_ = yaml.Unmarshal(config, &c)
	var out []string
	for t := range c.Tenants {
		out = append(out, t)
	}
	if len(out) == 0 {
		return []string{"default"}
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && strings.Compare(s[j-1], s[j]) > 0; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}
