#!/usr/bin/env bash
# Restores ENVIRONMENT's backups into the environment <ENVIRONMENT>-<INTO>
# beside it (plan 0042 §8), as reasonr-deploy restore runs it once its plan
# keeps the three rules: every store to the point TO (or the latest), the
# forget journal replayed from the environment's own before the engine
# takes traffic, nothing older than the backups' retention. With
# DRILL=true it is the monthly drill: the restore checked (the replay,
# every tenant's verify, the readiness), its time to recover measured, the
# environment deleted. CHECK, a command run against the restored
# environment (its namespace in NS) before the time is taken: the smoke
# and acceptance tests, a forgotten subject checked forgotten.
#
# Kubernetes: the environment rendered with its backups as the source
# (PostgreSQL recovered by CloudNativePG, Vault from its latest snapshot
# with the keys it was made with) into the GitOps repository GITOPS_URL at
# restores/<INTO>, the engine held at no replicas; Argo CD recovers it and
# runs the replay and the verify; then the engine is released.
set -euo pipefail
: "${ENVIRONMENT:?}" "${INTO:?}" "${GITOPS_URL:?}" "${REASONR_DEPLOY_BIN:?}"
platform=$PWD
deploy() { "$REASONR_DEPLOY_BIN" -C "$platform" "$@"; }
name=$ENVIRONMENT-$INTO
ns=reasonr-$name
src=reasonr-$ENVIRONMENT
path=restores/$INTO
started=$(date +%s)
say() { echo "restore: $(( $(date +%s) - started ))s: $*"; }

gitops=$(mktemp -d)
scheme=${GITOPS_URL%%://*}
rest=${GITOPS_URL#*://}
user=x-access-token
[ -n "${GITLAB_CI:-}" ] && user=oauth2
git clone -q "$scheme://${GITOPS_TOKEN:+$user:$GITOPS_TOKEN@}$rest" "$gitops"
publish() {
  (cd "$gitops" && git add -A &&
    if ! git diff --cached --quiet; then
      git -c user.name="${GIT_USER_NAME:-reasonr-deploy}" -c user.email="${GIT_USER_EMAIL:-reasonr-deploy@users.noreply.github.com}" \
        commit -qm "$1"
      for _ in 1 2 3 4 5; do
        git push -q origin HEAD && exit 0
        git pull -q --rebase origin "$(git rev-parse --abbrev-ref HEAD)"
      done
      exit 1
    fi)
}
refresh() {
  for a in root environment; do
    kubectl -n argocd annotate application "$name-$a" argocd.argoproj.io/refresh=normal --overwrite >/dev/null 2>&1 || true
  done
}
teardown() {
  say "deleting $name"
  kubectl -n argocd delete application "$name-root" --ignore-not-found --wait=true --timeout=3m >/dev/null 2>&1 || true
  # What did not go by its finalizers in time goes without them: the
  # Applications, the hooks' jobs, the operators' resources.
  for a in $(kubectl -n argocd get application -o name | grep "/$name-"); do
    kubectl -n argocd patch "$a" --type merge -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1 || true
    kubectl -n argocd delete "$a" --wait=false >/dev/null 2>&1 || true
  done
  kubectl delete namespace "$ns" --ignore-not-found --wait=false >/dev/null || true
  for r in $(kubectl -n "$ns" get jobs,clusters.postgresql.cnpg.io,keycloakrealmimports -o name 2>/dev/null); do
    kubectl -n "$ns" patch "$r" --type merge -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1 || true
  done
  rm -rf "${gitops:?}/$path"
  publish "Remove $name" || true
}
if [ "${DRILL:-}" = true ]; then
  trap teardown EXIT
fi

# The engine's image is the environment's.
engines() { kubectl -n "$1" get deployment -o name | grep '/engine-'; }
image=$(kubectl -n "$src" get "$(engines "$src" | head -1)" -o jsonpath='{.spec.template.spec.containers[0].image}')
render() {
  rm -rf "${gitops:?}/$path"
  deploy render -o "$gitops/$path" --repo "${GITOPS_REPO:-$GITOPS_URL}" --path "$path" --image "$image" \
    --preview "$INTO" --restore-from "$ENVIRONMENT" ${TO:+--restore-to "$TO"} "$@" "$ENVIRONMENT" >/dev/null
}

# The secrets: the environment's, and Vault's keys its snapshot was made with.
kubectl create namespace "$ns" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
deploy secrets --kubernetes --preview "$INTO" "$ENVIRONMENT" | kubectl apply -f - >/dev/null
kubectl -n "$ns" create secret generic vault-keys \
  --from-literal=unseal="$(kubectl -n "$src" get secret vault-keys -o jsonpath='{.data.unseal}' | base64 -d)" \
  --from-literal=root="$(kubectl -n "$src" get secret vault-keys -o jsonpath='{.data.root}' | base64 -d)" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null

render --hold
publish "Restore $ENVIRONMENT into $name, held"
kubectl apply -f "$gitops/$path/argocd/root.yaml" >/dev/null
refresh
say "recovering $image ${TO:-to the latest point}"

# The replay, then every tenant's verify, run by Argo CD once recovered.
wait_job() {
  until kubectl -n "$ns" get job "$1" >/dev/null 2>&1; do sleep 5; done
  kubectl -n "$ns" wait --for=condition=complete "job/$1" --timeout=30m >/dev/null
  say "$1: $(kubectl -n "$ns" logs "job/$1" --tail=1 2>/dev/null | cut -c1-200)"
}
wait_job restore-replay
for t in ${TENANTS:-default}; do
  wait_job "restore-verify-$t"
done

# The engine released.
render
publish "Restore $ENVIRONMENT into $name, released"
refresh
until kubectl -n "$ns" get deployment engine-api >/dev/null 2>&1 &&
  [ "$(kubectl -n "$ns" get deployment engine-api -o jsonpath='{.spec.replicas}')" != 0 ]; do sleep 5; done
for d in $(engines "$ns"); do kubectl -n "$ns" rollout status "$d" --timeout=15m >/dev/null; done
kubectl -n "$ns" exec deployment/vault-keeper -- curl -fsS http://engine:8080/readyz >/dev/null
if [ -n "${CHECK:-}" ]; then
  NS=$ns sh -c "$CHECK"
  say "checked: $CHECK"
fi
rto=$(( $(date +%s) - started ))
say "ready: the time to recover $((rto / 60))m$((rto % 60))s"
echo "RTO=$rto"

# The drill's update under load (compiler plan 0046 §7): the platform's
# probe (deploy/probe.yaml, its person's password in PROBE_PASSWORD) runs
# from a pod of the restored environment against its own API while its
# PostgreSQL's primary is switched over and its engine rolled; a failed
# action fails the drill.
if [ "${DRILL:-}" = true ] && [ -f deploy/probe.yaml ] && [ -n "${PROBE_PASSWORD:-}" ]; then
  arch=$(kubectl get node -o jsonpath='{.items[0].status.nodeInfo.architecture}')
  bin=${REASONR_DEPLOY_PROBE_BIN:-$REASONR_DEPLOY_BIN}
  if [ -z "${REASONR_DEPLOY_PROBE_BIN:-}" ] && [ "${REASONR_DEPLOY_PLATFORM:-}" != "linux/$arch" ]; then
    echo "restore: the probe runs in the cluster: set REASONR_DEPLOY_PROBE_BIN to a linux/$arch build of reasonr-deploy" >&2
    exit 1
  fi
  kubectl -n "$ns" run drill-probe --image=busybox:1.37 --restart=Never --command -- sleep 3600 >/dev/null
  kubectl -n "$ns" wait --for=condition=ready pod/drill-probe --timeout=5m >/dev/null
  kubectl -n "$ns" cp "$bin" drill-probe:/probe >/dev/null
  kubectl -n "$ns" cp deploy/probe.yaml drill-probe:/probe.yaml >/dev/null
  report=$(mktemp)
  printf '%s\n' "$PROBE_PASSWORD" | kubectl -n "$ns" exec -i drill-probe -- sh -c \
    'read -r PROBE_PASSWORD; export PROBE_PASSWORD; chmod +x /probe; exec /probe probe --config /probe.yaml --url http://engine:8080 --sso http://keycloak:8180 --duration 30m' >"$report" 2>&1 &
  probe=$!
  sleep 20
  cluster=$(kubectl -n "$ns" get clusters.postgresql.cnpg.io -o jsonpath='{.items[0].metadata.name}')
  primary() { kubectl -n "$ns" get pod -l "cnpg.io/cluster=$cluster,cnpg.io/instanceRole=primary" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null; }
  was=$(primary)
  replica=$(kubectl -n "$ns" get pod -l "cnpg.io/cluster=$cluster,cnpg.io/instanceRole=replica" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)
  if [ -n "$replica" ]; then
    kubectl -n "$ns" patch "clusters.postgresql.cnpg.io/$cluster" --subresource=status --type merge \
      -p "{\"status\":{\"targetPrimary\":\"$replica\"}}" >/dev/null
    until [ "$(primary)" = "$replica" ] &&
      [ "$(kubectl -n "$ns" get "clusters.postgresql.cnpg.io/$cluster" -o jsonpath='{.status.phase}')" = "Cluster in healthy state" ]; do sleep 2; done
    say "PostgreSQL switched over: $was -> $replica"
  else
    say "PostgreSQL in one instance: no switchover"
  fi
  sleep 20
  for d in $(engines "$ns"); do
    kubectl -n "$ns" rollout restart "$d" >/dev/null
    kubectl -n "$ns" rollout status "$d" --timeout=15m >/dev/null
  done
  say "the engine rolled"
  sleep 20
  kubectl -n "$ns" exec drill-probe -- pkill -INT -f "/probe probe" >/dev/null 2>&1 || true
  status=0
  wait "$probe" || status=$?
  cat "$report"
  if [ "$status" != 0 ]; then
    say "the update under load failed (the probe's report above)"
    exit 1
  fi
  say "the update under load: no failed action"
fi
