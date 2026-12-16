package render

// pgUpgradeJob turns a major update of PostgreSQL over (compiler plan 0046,
// plan 0042's D5): once the new cluster's subscriptions are in step with
// the old one, the old one read-only and its sessions closed (the engine
// waits and the apps repeat), the new one awaited at its last change, the
// sequences carried over, the Service postgres turned to the new cluster's
// primary, the sessions still on the old one closed, the subscriptions
// stopped. Idempotent: once the Service is turned, it does nothing.
func pgUpgradeJob(meta func(string, int) map[string]any, old, new string) []any {
	labels := map[string]any{"app": "postgres-upgrade"}
	return []any{
		map[string]any{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": meta("postgres-upgrade", 2)},
		map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": meta("postgres-upgrade", 2),
			"rules": []any{
				map[string]any{"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": []any{"get", "list"}},
				map[string]any{"apiGroups": []any{""}, "resources": []any{"pods/exec"}, "verbs": []any{"create"}},
				map[string]any{"apiGroups": []any{""}, "resources": []any{"services"}, "verbs": []any{"get", "patch"}},
			}},
		map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding", "metadata": meta("postgres-upgrade", 2),
			"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "postgres-upgrade"},
			"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "postgres-upgrade"}}},
		map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta("postgres-upgrade", 2), "data": map[string]any{"upgrade.sh": pgUpgradeScript}},
		// A Deployment, not a Job: Argo CD waits for a Job to end before
		// it applies anything newer, and this one waits for the new cluster
		// to come in step; done, it stays idle (as the Vault keeper).
		map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": meta("postgres-upgrade", 3),
			"spec": map[string]any{"replicas": 1, "selector": map[string]any{"matchLabels": labels}, "template": map[string]any{"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{"serviceAccountName": "postgres-upgrade",
					"containers": []any{map[string]any{"name": "upgrade", "image": toolsImage, "command": []any{"bash", "/upgrade/upgrade.sh"},
						"env": []any{
							map[string]any{"name": "OLD", "value": old},
							map[string]any{"name": "NEW", "value": new},
							map[string]any{"name": "DBS", "value": "reasonr audit keycloak"},
						},
						"volumeMounts": []any{map[string]any{"name": "upgrade", "mountPath": "/upgrade"}}}},
					"volumes": []any{map[string]any{"name": "upgrade", "configMap": map[string]any{"name": "postgres-upgrade"}}}}}}},
	}
}

const pgUpgradeScript = `#!/bin/bash
set -eu
primary() { kubectl get pod -l "cnpg.io/cluster=$1,cnpg.io/instanceRole=primary" -o jsonpath='{.items[0].metadata.name}'; }
q() { kubectl exec "$(primary "$1")" -c postgres -- psql -U postgres -d "$2" -v ON_ERROR_STOP=1 -tAc "$3"; }
list=$(printf "'%s'," $DBS | sed 's/,$//')
idle() { while true; do sleep 3600; done; }
# The engine's and Keycloak's connections turned: the primary's Service,
# every instance's and each instance's (several instances).
turn() {
  kubectl patch svc postgres --type merge -p "{\"spec\":{\"selector\":{\"cnpg.io/cluster\":\"$NEW\",\"cnpg.io/instanceRole\":\"primary\"}}}"
  if kubectl get svc postgres-members >/dev/null 2>&1; then
    kubectl patch svc postgres-members --type merge -p "{\"spec\":{\"selector\":{\"cnpg.io/cluster\":\"$NEW\",\"cnpg.io/podRole\":\"instance\"}}}"
  fi
  for svc in $(kubectl get svc -l reasonr.dev/postgres-instance -o jsonpath='{range .items[*]}{.metadata.name}={.metadata.labels.reasonr\.dev/postgres-instance}{" "}{end}'); do
    kubectl patch svc "${svc%%=*}" --type merge -p "{\"spec\":{\"selector\":{\"cnpg.io/cluster\":\"$NEW\",\"cnpg.io/instanceName\":\"$NEW-${svc#*=}\"}}}"
  done
}
if [ "$(kubectl get svc postgres -o jsonpath='{.spec.selector.cnpg\.io/cluster}')" = "$NEW" ]; then
  turn >/dev/null
  echo "postgres: $NEW serves"
  idle
fi
# The new cluster's subscriptions in step with the old one: every table
# the old one publishes subscribed and copied.
for i in $(seq 1 3600); do
  ok=1
  for db in $DBS; do
    pub=$(q "$OLD" "$db" "select count(*) from pg_publication_tables where pubname = 'reasonr_upgrade_$db'" 2>/dev/null || echo 0)
    got=$(q "$NEW" "$db" "select count(*) filter (where srsubstate = 'r') from pg_subscription_rel" 2>/dev/null || echo -1)
    # A subscription the operator made before the publication has no
    # tables: it takes them when refreshed.
    if [ "$pub" -gt 0 ] && [ "$(q "$NEW" "$db" "select count(*) from pg_subscription_rel" 2>/dev/null || echo 0)" -lt "$pub" ]; then
      q "$NEW" "$db" "alter subscription reasonr_upgrade_$db refresh publication" >/dev/null 2>&1 || true
    fi
    # Its slot on the old one gone (a primary changed there without the
    # slot synchronized): nothing more reaches the new one.
    if [ "$(q "$NEW" "$db" "select count(*) from pg_subscription where subname = 'reasonr_upgrade_$db'" 2>/dev/null || echo 0)" = 1 ] &&
      [ "$(q "$OLD" postgres "select count(*) from pg_replication_slots where slot_name = 'reasonr_upgrade_$db'" 2>/dev/null || echo 1)" = 0 ]; then
      echo "postgres: the slot of reasonr_upgrade_$db is gone on $OLD: remove cluster $NEW, its subscriptions and its WAL archive (its major's serverName in the backups' bucket) to begin again"
      exit 1
    fi
    [ "$pub" -gt 0 ] && [ "$got" = "$pub" ] || ok=0
  done
  [ $ok = 1 ] && break
  sleep 2
done
[ $ok = 1 ] || { echo "postgres: $NEW not in step with $OLD"; exit 1; }   # the pod restarts, the wait goes on
echo "postgres: $NEW in step with $OLD"
# The old one read-only, its sessions closed; the new one at its last change.
for db in $DBS; do q "$OLD" postgres "alter database $db set default_transaction_read_only = on" >/dev/null; done
q "$OLD" postgres "select count(pg_terminate_backend(pid)) from pg_stat_activity where backend_type = 'client backend' and pid <> pg_backend_pid() and datname in ($list)" >/dev/null
lsn=$(q "$OLD" postgres "select pg_current_wal_lsn()")
for i in $(seq 1 600); do
  [ "$(q "$OLD" postgres "select coalesce(bool_and(confirmed_flush_lsn >= '$lsn'), false) from pg_replication_slots where slot_name like 'reasonr_upgrade_%'")" = t ] && break
  sleep 0.1
done
for db in $DBS; do
  q "$OLD" "$db" "select format('select setval(%L, %s, true);', format('%I.%I', schemaname, sequencename), last_value) from pg_sequences where last_value is not null" |
    kubectl exec -i "$(primary "$NEW")" -c postgres -- psql -U postgres -d "$db" -v ON_ERROR_STOP=1 -q >/dev/null
done
# The engine's connections turned; the sessions still on the old one closed.
turn
sleep 2
q "$OLD" postgres "select count(pg_terminate_backend(pid)) from pg_stat_activity where backend_type = 'client backend' and pid <> pg_backend_pid() and datname in ($list)" >/dev/null
# The subscriptions stopped, their slots on the old one dropped.
for db in $DBS; do
  q "$NEW" "$db" "alter subscription reasonr_upgrade_$db disable" >/dev/null
  q "$NEW" "$db" "alter subscription reasonr_upgrade_$db set (slot_name = none)" >/dev/null
done
q "$OLD" postgres "select count(pg_drop_replication_slot(slot_name)) from pg_replication_slots where (slot_name like 'reasonr_upgrade_%' or slot_name like 'pg_%_sync_%') and not active" >/dev/null
# A former primary of the old one keeps the slots it had: they keep WAL,
# and a replica does not take a slot of a name it has.
for pod in $(kubectl get pod -l "cnpg.io/cluster=$OLD" -o jsonpath='{.items[*].metadata.name}'); do
  kubectl exec "$pod" -c postgres -- psql -U postgres -tAc "select count(pg_drop_replication_slot(slot_name)) from pg_replication_slots where slot_type = 'logical' and not synced and not active and pg_is_in_recovery()" >/dev/null || true
done
echo "postgres: $NEW serves, $OLD kept read-only until from is removed"
idle
`
