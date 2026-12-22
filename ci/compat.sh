#!/usr/bin/env bash
# The compatibility checks of a release (plan 0042 §5), for a model: the
# apps of the releases before draw the new screens (0.); during a rollout
# the old and the new engines run together on the schema the new one
# migrated (1., 2.); a rolling update under load fails nothing (3.).
#   1. the old release's tests pass on a database the new release migrated;
#   2. both releases' engines serve that database at once, each running its
#      own tests: each engine runs the other's test tenants' units with its
#      own model (shared test tenants, engine 0.7.8 and later; with an older
#      old release the check is skipped and says so). COMPAT_MIXED=false
#      skips it.
# OLD is the old release, a git ref of the model (by default its tag before
# HEAD; in a merge request its target branch); the new one is the working
# tree. Each release's engine is built by its own Makefile (make tools)
# into a GOPATH of its own. PostgreSQL comes from COMPAT_DSN or a container
# (POSTGRES_IMAGE).
set -euo pipefail
OLD=${OLD:-$(git describe --tags --abbrev=0 HEAD^)}
work=$(mktemp -d)
cleanup() {
  [ -z "${pids:-}" ] || kill $pids 2>/dev/null || true
  [ -z "${pg:-}" ] || docker rm -f "$pg" >/dev/null 2>&1 || true
  [ -z "${proxy:-}" ] || docker rm -f "$proxy" >/dev/null 2>&1 || true
  git worktree remove --force "$work/old" >/dev/null 2>&1 || true
  for w in "$work"/ui-*; do [ -d "$w" ] && git worktree remove --force "$w" >/dev/null 2>&1; done || true
}
trap cleanup EXIT
pids=
# Tests at once on each engine (COMPAT_PARALLEL): both engines share one
# PostgreSQL, and a moved clock fires a tenant's timers at once.
par=${COMPAT_PARALLEL:-4}
say() { echo "compat: $*"; }

git worktree add -q --detach "$work/old" "$OLD"
modcache=$(go env GOMODCACHE)
engine() { # the release in $1 built into $2/bin
  (cd "$1" && export GOPATH="$2" GOMODCACHE="$modcache" PATH="$2/bin:$PATH" &&
    make -s tools >/dev/null && reasonr mod download >/dev/null &&
    # A model's own engine (reasonrd.yaml) keeps its tests in memory: the
    # checks build it again with the PostgreSQL store of its version.
    if [ -f reasonrd.yaml ] && ! grep -q reasonr-postgres reasonrd.yaml; then
      v=$(sed -n 's/^engine: github.com\/reasonr-lang\/reasonr-engine //p' reasonrd.yaml)
      { cat reasonrd.yaml; echo "  - github.com/reasonr-lang/reasonr-postgres/src $v"; } > "$2/reasonrd.compat.yaml"
      cp "$2/reasonrd.compat.yaml" reasonrd.compat.yaml
      reasonr-build -f reasonrd.compat.yaml -o "$2/bin/reasonrd" >/dev/null
      rm -f reasonrd.compat.yaml
    fi) || return 1
  echo "$2/bin"
}
newbin=$(engine "$PWD" "$work/new")
oldbin=$(engine "$work/old" "$work/oldgo")
say "the old release $OLD and the new one built"

# 0. The apps of the releases before (compiler plan 0046, D5: two): a phone
#    keeps its app until its store updates it, and the app draws the new
#    screens with its own primitives' implementations, so the new model's
#    primitives keep what those releases' rely on (reasonr check
#    --against-ui). Their UIs read by this release's reasonr from their
#    sources; one it cannot read is said, not compared.
uis=()
for tag in $(git tag --merged HEAD^ --sort=-v:refname | head -"${COMPAT_APP_RELEASES:-2}"); do
  git worktree add -q --detach "$work/ui-$tag" "$tag"
  if (cd "$work/ui-$tag" && export PATH="$newbin:$PATH" && reasonr mod download >/dev/null 2>&1 &&
    reasonr build --dump-ui src >"$work/ui-$tag.json" 2>/dev/null); then
    uis+=(--against-ui "$work/ui-$tag.json")
  else
    say "0. the UI of $tag is not read by this release's reasonr: not compared"
  fi
  git worktree remove --force "$work/ui-$tag"
done
if [ ${#uis[@]} -gt 0 ]; then
  "$newbin/reasonr" check "${uis[@]}" src
  say "0. the apps of the releases before draw the new screens"
fi

dsn=${COMPAT_DSN:-}
if [ -z "$dsn" ]; then
  pg=reasonr-compat-$$
  docker run -d --name "$pg" -e POSTGRES_USER=reasonr -e POSTGRES_PASSWORD=reasonr -e POSTGRES_DB=reasonr \
    -p 127.0.0.1::5432 "${POSTGRES_IMAGE:-postgres:19}" >/dev/null
  port=$(docker port "$pg" 5432/tcp | head -1 | cut -d: -f2)
  until docker exec "$pg" pg_isready -U reasonr >/dev/null 2>&1; do sleep 1; done
  dsn="postgres://reasonr:reasonr@127.0.0.1:$port/reasonr?sslmode=disable"
fi
cat > "$work/engine.yaml" <<YAML
stores:
  main: { type: postgres, dsn_env: COMPAT_DSN }
state: main
events: main
projections: { default: main }
# One master key for both releases' engines.
crypto: { kms: { type: local, key_env: COMPAT_KEY }, forget_log: main }
YAML
export COMPAT_DSN=$dsn
COMPAT_KEY=$(head -c 32 /dev/urandom | base64)
export COMPAT_KEY

# COMPAT_MIGRATE=old: the old release migrates instead (the checks' own
# baseline: what fails then is not the new schema's doing).
if [ "${COMPAT_MIGRATE:-new}" = old ]; then
  "$oldbin/reasonrd" migrate --config "$work/engine.yaml" --model "$work/old/src" >/dev/null
  say "the database migrated by the old release (the baseline)"
else
  "$newbin/reasonrd" migrate --config "$work/engine.yaml" --model src >/dev/null
  say "the database migrated by the new release"
fi

serve() { # bin model port [config]
  "$1/reasonrd" serve --test --config "${4:-$work/engine.yaml}" --model "$2" --listen "127.0.0.1:$3" >"$work/serve-$3.log" 2>&1 &
  pid=$!
  pids="$pids $pid"
  until curl -fsS "http://127.0.0.1:$3/readyz" >/dev/null 2>&1; do sleep 1; done
}
serve "$oldbin" "$work/old/src" 18901
"$oldbin/reasonrd" test --driver api --url http://127.0.0.1:18901 --parallel "$par" ${COMPAT_RUN:+--run "$COMPAT_RUN"} "$work/old/src"
say "1. the old release's tests pass on the new release's schema"

[ "${COMPAT_MIXED:-true}" = true ] || { say "2. skipped (COMPAT_MIXED=false)"; exit 0; }
# Shared test tenants came with the engine 0.7.8: an older engine passes
# over the other's test tenants' units, so the check would fail for it.
oldv=$(go version -m "$oldbin/reasonrd" | awk '$1 == "dep" && $2 == "github.com/reasonr-lang/reasonr-engine" {print $3}')
if [ -n "$oldv" ] && [ "$(printf '%s\nv0.7.8\n' "$oldv" | sort -V | head -1)" != v0.7.8 ]; then
  say "2. skipped: the old release's engine $oldv shares no test tenants (0.7.8 and later do)"
  exit 0
fi
serve "$newbin" src 18902
"$oldbin/reasonrd" test --driver api --url http://127.0.0.1:18901 --parallel "$par" "$work/old/src" >"$work/old.out" 2>&1 & o=$!
"$newbin/reasonrd" test --driver api --url http://127.0.0.1:18902 --parallel "$par" src >"$work/new.out" 2>&1 & n=$!
ok=0
wait $o || { ok=1; tail -20 "$work/old.out"; }
wait $n || { ok=1; tail -20 "$work/new.out"; }
tail -1 "$work/old.out" "$work/new.out"
[ $ok = 0 ] || { say "2. the releases do not run together"; exit 1; }
say "2. the old and the new engines serve one database at once, each release's tests passing"

# 3. A rolling update under load (compiler plan 0046, Z7): two processes of
#    the old release behind HAProxy, the old release's demos loading
#    through it, each process replaced by the new release's in turn — the
#    old one drained, the new one ready before the next. The demos load
#    without a failure. COMPAT_ROLLOUT=false skips it.
[ "${COMPAT_ROLLOUT:-true}" = true ] || { say "3. skipped (COMPAT_ROLLOUT=false)"; exit 0; }
kill $pids 2>/dev/null || true
wait 2>/dev/null || true
pids=
sed 's/^crypto:/ingress: [{ type: http, drain: 2s }]\ncrypto:/' "$work/engine.yaml" > "$work/rollout.yaml"
mkdir -p "$work/proxy"
cat > "$work/proxy/haproxy.cfg" <<CFG
defaults
    mode http
    timeout connect 3s
    timeout client 1h
    timeout server 1h
    option redispatch
    retries 3
    retry-on conn-failure empty-response 503
    default-server inter 500ms fall 1 rise 1
frontend engine
    bind :18930
    default_backend engine_api
backend engine_api
    option httpchk GET /readyz
    server a host.docker.internal:18931 check
    server b host.docker.internal:18932 check
CFG
proxy=reasonr-compat-proxy-$$
docker run -d --name "$proxy" --add-host host.docker.internal:host-gateway -p 127.0.0.1:18930:18930 \
  -v "$work/proxy:/usr/local/etc/haproxy:ro" "${HAPROXY_IMAGE:-haproxy:3.2}" >/dev/null
serve "$oldbin" "$work/old/src" 18931 "$work/rollout.yaml"
a=$pid
serve "$oldbin" "$work/old/src" 18932 "$work/rollout.yaml"
b=$pid
until curl -fsS http://127.0.0.1:18930/readyz >/dev/null 2>&1; do sleep 1; done
# The load: the old release's demos, again and again, through the proxy —
# public commands, as people send them — into shared test tenants (test-*,
# each process takes them on); a test's ephemeral tenant is the process's
# that made it, so the tests cannot run across processes.
# A demo that moves a test tenant's clock needs a tenant of its own
# process: only the demos one process loads into a shared tenant are used.
"$oldbin/reasonrd" demo list "$work/old/src" 2>/dev/null | while read -r d; do
  if "$oldbin/reasonrd" demo load "$d" --tenant "test-rollout-check-$(echo "$d" | cksum | cut -d' ' -f1)" --url http://127.0.0.1:18931 "$work/old/src" >/dev/null 2>&1; then
    echo "$d"
  fi
done >"$work/demos"
[ -s "$work/demos" ] || { say "3. skipped: no demo of the model loads into a shared test tenant"; exit 0; }
say "3. the load: $(paste -sd, "$work/demos")"
(n=0; while [ ! -f "$work/rolled" ]; do
  while read -r d; do
    n=$((n + 1)) # a tenant each load: a demo takes the names it makes
    "$oldbin/reasonrd" demo load "$d" --tenant "test-rollout-$n" --url http://127.0.0.1:18930 "$work/old/src" || exit 1
  done <"$work/demos"
done) >"$work/rollout.out" 2>&1 & t=$!
sleep "${COMPAT_ROLLOUT_AFTER:-5}"
for port in 18931 18932; do
  old=$a
  [ $port = 18931 ] || old=$b
  kill -TERM "$old"
  wait "$old" 2>/dev/null || true
  serve "$newbin" src $port "$work/rollout.yaml"
  say "3. the process at $port replaced by the new release's"
done
sleep "${COMPAT_ROLLOUT_AFTER:-5}"
touch "$work/rolled"
wait $t || { tail -20 "$work/rollout.out"; say "3. a request failed during the rolling update"; exit 1; }
say "3. a rolling update under load: the old release's demos loaded without a failure while its processes were replaced"
