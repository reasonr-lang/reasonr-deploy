# reasonr-deploy

[![CI](https://github.com/reasonr-lang/reasonr-deploy/actions/workflows/ci.yml/badge.svg)](https://github.com/reasonr-lang/reasonr-deploy/actions/workflows/ci.yml) [![coverage](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2Freasonr-lang%2Freasonr-site%2Fstatus%2Freasonr-deploy%2Fcoverage.json)](https://reasonr.dev/status/) [![tests](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2Freasonr-lang%2Freasonr-site%2Fstatus%2Freasonr-deploy%2Ftests.json)](https://reasonr.dev/status/) [![release](https://img.shields.io/github/v/tag/reasonr-lang/reasonr-deploy?filter=v*&label=release)](https://github.com/reasonr-lang/reasonr-deploy/tags) [![license](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE) [![Go reference](https://pkg.go.dev/badge/github.com/reasonr-lang/reasonr-deploy.svg)](https://pkg.go.dev/github.com/reasonr-lang/reasonr-deploy)

Delivering a product on ReasonR ([plan 0042](https://github.com/reasonr-lang/reasonr-compiler/blob/main/docs/plans/0042-delivery.md)): an environment is described once, in the platform's `deploy/`, and deployed one of three ways — Kubernetes with GitOps, an Ansible collection with Docker Compose, the same collection with Linux services — for the engine and every dependency, joined only by connections.

| | What it is |
|---|---|
| `cmd/reasonr-deploy` | `check` an environment against the platform, `render` it for Ansible or for Kubernetes with Argo CD, `secrets` for a scratch environment (and as Kubernetes Secrets), `image` the engine's image with the model, `needs` |
| `ci/`, `.github/workflows/`, `templates/` | The pipelines (plan 0042 §5): the scripts, the same on both forges, called by GitHub's reusable workflows and GitLab's CI/CD components |
| `ansible/ansible_collections/reasonr/platform` | The collection `reasonr.platform`: a role per part (`engine`, `postgres`, `mongodb`, `kafka`, `vault`, `s3`, `keycloak`, `docker`), each with `mode: compose` or `mode: systemd` |

## The description

```text
deploy/
  defaults.yaml                 what every environment shares
  environments/<name>/
    environment.yaml            the way, the artifact, the engine's roles and variables, each dependency's placement
    engine.yaml                 the engine's configuration, checked against the model
    secrets.yaml                references to the secrets (env, file, vault), never values
    inventory.yaml              the hosts, for the Ansible ways
```

```yaml
deploy: compose                     # kubernetes | compose | systemd
artifact: {image: acme-engine:1.4.2, model: ../model/src}
engine:
  hosts: [app1]
  env:                              # every variable engine.yaml reads (dsn_env, token_env…)
    REASONR_DSN: "postgres://reasonr:${secrets.postgres-password}@${connections.postgres}/reasonr"
    VAULT_TOKEN: "${secrets.vault-token}"
dependencies:                       # exactly what engine.yaml and the manifest use
  postgres: {placement: compose, version: "19", hosts: [app1]}
  vault:    {placement: managed, connection: kms}
connections:
  kms: {address: "https://vault.example.com", secret: "vault:secret/acme#token"}
```

`reasonr-deploy check` refuses a description that deploys a dependency the engine does not use or misses one it does, uses an adapter the manifest does not link, places a dependency where the engine's way cannot reach it (plan 0042 §4), names a host the inventory lacks, spreads a PostgreSQL cluster of Linux services over distributions (its replicas are physical copies), leaves a variable the engine reads unset, or names a secret `secrets.yaml` does not; it warns of a version outside the release's support matrix.

**A role with state** (compiler plan 0046): an engine kind may run a role whose processes keep state, `engine.state` names it with the ports its instances reach each other at. Each instance keeps a directory that outlives it — a StatefulSet's claim in Kubernetes (`volume`, 1Gi by default), a volume in Compose, a `StateDirectory` on Linux services (an instance on each of its `hosts`) — and is updated one at a time, each ready (caught up with the others) before the next; at the first start the instances start together and wait for none. Every engine process is given `REASONR_ROLE` (its role) and `REASONR_MEMBERS` (the instances, `1=host,2=host,…`), an instance `REASONR_MEMBER` and `REASONR_STATE`. `engine.after` are `reasonrd` commands run once after the rollout, in order — a kind's own step (a hook after Argo CD's sync, a play after the engine's):

```yaml
engine:
  roles: {api: 2, node: 3}
  state: {node: {ports: [7100, 7200], volume: 2Gi}}
  after: [[cluster, upgrade]]       # each with --config and --model
```

**Gateways** (compiler plan 0049): `engine.roles: {api: 2, gateway: 2, "timers,dispatch": 1}` runs the `gateway` role apart — processes that hold the WebSockets and the live queries and serve the reads, and forward the writes to the engine (`REASONR_GATEWAY_API=http://engine:8080`). In Kubernetes their Service is `engine-gateway`; in Compose and on Linux services each listens at a port of its own. Point the clients' ingress at the gateways, and give the environment a notification hub every instance reads (`notifications.hub`: `postgres` or `kafka`).

In the Compose way every container resolves the dependencies by their names (`postgres`, `vault`, `keycloak`, `s3`) and the environment's domains through `extra_hosts`, so an environment's `engine.yaml` names them the same on any host.

## Applying

```sh
reasonr-deploy secrets staging     # a scratch environment's generated secrets
reasonr-deploy render staging      # .deploy/staging: inventory.yml, group_vars/all.yml, site.yml
ANSIBLE_COLLECTIONS_PATH=<this>/ansible ansible-playbook -i .deploy/staging/inventory.yml .deploy/staging/site.yml
```

The playbook installs Docker where a part runs in Compose, the dependencies (Vault initialised and unsealed, its keys kept on the controller), Keycloak with the realms made from the model, then the engine one host at a time, waiting for `/readyz`.

An environment with `deploy: kubernetes` renders into a GitOps repository instead:

```sh
reasonr-deploy render -o <gitops>/staging-k8s --repo <gitops URL> --path staging-k8s staging-k8s
reasonr-deploy image staging-k8s   # the artifact's image with the model and its modules: <image>-app:<tag>
reasonr-deploy secrets --kubernetes staging-k8s | kubectl apply -f -
kubectl apply -f <gitops>/staging-k8s/argocd/root.yaml
```

`argocd/root.yaml` is the Application Argo CD starts from: it syncs `apps/`, an Application per operator — CloudNativePG with its Barman Cloud plugin and cert-manager (the plugin's certificates), the Keycloak operator, Vault's chart — before the environment's, `env/`: a PostgreSQL cluster (with the audit's and Keycloak's databases), RustFS, Keycloak with the realms made from the model, the engine's configuration, its migration as a hook before the rollout and a Deployment per role, rolled one at a time. Each part keeps the name the engine's configuration reaches it by (`postgres:5432`, `vault:8200`…), as in the other ways. A PostgreSQL cluster of several instances is reached by `${connections.postgres}` as `postgres-members:5432`, every instance's address, as a Patroni cluster on Linux services by every member: the engine's DSN takes `target_session_attrs=read-write` (`check` says so) and finds the primary as soon as it is promoted, not when the operator moves its Service's label, up to 3.5 s later. The secrets never enter the repository: the manifests name the Secret `reasonr-secrets`, which `secrets --kubernetes` makes from the references.

## The pipelines

A product's CI calls them; `reasonr new --ci github|gitlab` writes the calls. They rely on the parts' Makefiles: `make tools` installs the framework's tools, `make check` checks the part, the platform's `make deps` checks out the parts it pins.

| | GitHub (`uses: reasonr-lang/reasonr-deploy/.github/workflows/<name>.yml@vX.Y.Z`) | GitLab (`component: $CI_SERVER_FQDN/<group>/reasonr-deploy/<name>@vX.Y.Z`, or `include: remote` of `templates/<name>.yml`) |
|---|---|---|
| `model` | the model's checks; in a pull request only the tests the change may affect (`--affected`) | the same |
| `platform` | the tools, the parts, `make check`; on main the image pushed by digest with its SBOM and provenance, signed by cosign | the checks |
| `promote` | on a part's tag, a pull request moving its pin in the platform's Makefile, merging itself once the checks pass (auto-merge) | a merge request set to auto-merge |
| `deploy` | an environment from main; a pull request's preview (`preview: pr-12`), removed when it closes | the environment from main, a preview per merge request (`preview/mr-N`, stopped when it closes) |

A release of the model thus reaches staging with no step by hand: its tag opens the platform's merge request, which merges once green; main's pipeline builds the engine's image with the model and renders the environment into the GitOps repository, and Argo CD applies it. Production takes the same merge request merged by a person. In Kubernetes a deploy needs the GitOps repository (`GITOPS_URL`, `GITOPS_TOKEN`) and a registry, or a kind cluster beside the runner (`KIND`); a preview also needs the cluster (`KUBECONFIG`) for its secrets. In Compose and Linux services it runs the collection's playbook from a runner that reaches the hosts.

**ClickHouse**, the analytics store (compiler plan 0047): a dependency the engine's `analytics` store of type `clickhouse` or the manifest's reasonr-clickhouse asks for, versions 25 and 26, its native port 9010 (the S3's is 9000 on a shared host). Its servers keep a table's last blocks' deduplication tokens, so a batch the engine retries after a failure is written once (the store checks it when it connects). Of several — `instances: 3` in Compose (on its host, the ports 9010–9012) or Kubernetes, three `hosts` on Linux services — it is a cluster `reasonr` that keeps the whole data set on each server, ClickHouse Keeper on each; `${connections.clickhouse}` gives the engine every server, and its store names the cluster (`check` says so); the store takes the engines of copies the servers have:

```yaml
analytics: {type: clickhouse, addr_env: REASONR_CLICKHOUSE_ADDR, user: reasonr, password_env: REASONR_CLICKHOUSE_PASSWORD, cluster: reasonr}
```

Its servers restart one at a time, each answering before the next (a changed configuration rolls the StatefulSet). It has no backups: its rows are rebuilt from the event store (`reasonrd analytics rebuild`). A restore gives the restored environment a ClickHouse of its own, empty — in Compose a server of the restore's project (a cluster's configuration on that one server), in Kubernetes the restored namespace's — and rebuilds its analytics before the engine takes traffic; the environment's own ClickHouse is never written. A restore beside on Linux services refuses an environment with ClickHouse for now.

**The monitoring** (compiler plan 0048): the dependency `monitoring` places Prometheus, Alertmanager, Grafana, OpenSearch with its dashboards and the OpenTelemetry collector beside an environment whose engine serves its metrics or exports its traces, with the rule file and the dashboards the platform makes from the model (`reasonrd telemetry rules`, `dashboards`):

```yaml
monitoring: {placement: compose, version: "1", hosts: [app1], rules: .deploy/monitoring/rules.yaml,
  dashboards: .deploy/monitoring/dashboards, alerts: deploy/alertmanager.yaml, retention: {metrics: 15d, logs: 7d, traces: 3d}}
```

In Compose Prometheus finds the engine's processes by their containers' labels (the dispatch's and the timers' too, which publish no port) and the collector reads their logs from Docker; on Linux services the parts run from their release archives as units, Prometheus scrapes every engine process at its address and the collector reads the engine's units from journald; in Kubernetes kube-prometheus-stack, OpenSearch and the collector are Applications in `reasonr-monitoring`, and the environment brings its PodMonitor, PrometheusRule and dashboards' ConfigMaps (`placement: managed`, a cluster's own stack: only those). The engine sends its traces to `${connections.monitoring}` (`http://monitoring:4318`); OpenSearch keeps the logs and the traces an index a day, deleted past their retention; `alerts` is Alertmanager's configuration with the operator's receivers.

## Backups and restores

Where an environment has its S3, its backups go to the bucket `backups` there, versioned and locked for 30 days (a stolen credential cannot delete one): PostgreSQL's WAL as it fills and a daily base backup by Barman Cloud (CloudNativePG's Barman Cloud plugin in Kubernetes, a container with Barman Cloud in Compose: one format), so any point of the last 30 days; Vault's daily raft snapshot; every tenant's daily `reasonrd export`, kept a year. CloudNativePG 1.32 removes its own Barman Cloud, and its plugin archives and backs up instead. A cluster the operator archived for itself (a release before 0.7.8) takes the plugin in one sync: a hook first attaches the plugin without its archive and waits for its sidecar on every instance, rolled out with a switchover, then the sync gives the plugin the archive, which changes no pod. Given the archive at once, the operator would recreate the primary in place, without its sidecar, and writes would stop for seconds. In Kubernetes Vault keeps its data in raft, kept initialised, unsealed and set up by its keeper; its unseal key and root token are in the Secret `vault-keys`, to copy offline.

```sh
reasonr-deploy restore [--to 2026-12-14T10:00:00Z] [--into restore] staging   # beside it: <env>-<into>
reasonr-deploy drill [--to …] staging                                          # restored, checked, timed, deleted
```

The restore keeps three rules (plan 0042 §8): every store to one point — the plan refuses a store the environment's PostgreSQL does not hold; the forget journal replayed from the environment's own, at its latest point, before the engine takes traffic (held at no replicas until the replay and every tenant's `reasonrd verify` ran); no point older than the backups' 30 days. In Kubernetes it renders the environment with the backups as its source into the GitOps repository (`GITOPS_URL`) at `restores/<into>`, and Vault comes from its newest snapshot with the keys it was made with; in Compose the collection's role `restore` makes a Compose project beside the environment. The drill also runs `CHECK` against the restored environment (the smoke and acceptance tests, a forgotten subject checked forgotten) and prints its time to recover (`RTO=`); in Kubernetes, with `PROBE_PASSWORD`, it then updates the restored environment under the platform's probe (`deploy/probe.yaml`): its PostgreSQL's primary switched over and its engine rolled, a failed action failing the drill (compiler plan 0046; the probe runs in a pod there, `REASONR_DEPLOY_PROBE_BIN` naming a build for the cluster's platform when the tool's own is not). A scheduled pipeline runs it monthly.

## Updating the framework

`renovate/default.json` is Renovate's preset for a product (`extends: ["github>reasonr-lang/reasonr-deploy//renovate/default"]`): every pin of a ReasonR release — the Makefiles' tools, the manifests' modules, `reasonr.yaml`'s requires, the npm packages, the pipelines' versions — moved together in one merge request per repository, merged by the pipeline when it passes. A self-hosted Renovate also runs `go mod tidy`, `reasonr mod download` and `reasonr fmt --migrate` on the branch.

## Stages

| Stage | Status |
|---|---|
| P0. The description, `check`, the template's `deploy/` | done 2026-12-13 |
| P1. Compose: the collection's roles in the compose mode | done 2026-12-13: the pilot's staging on a Lima virtual machine (C3), the drift check empty |
| P2. S3 files | — |
| P3. The pipelines for GitHub and GitLab | built 2026-12-14 |
| P4. Kubernetes: Argo CD, the operators | done 2026-12-14: the pilot's staging-k8s on kind (C1) |
| P5. Linux services | described and checked, not rendered |
| P6–P8. Dependencies' life cycle, framework updates, backups | — |
