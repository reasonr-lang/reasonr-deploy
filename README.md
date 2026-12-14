# reasonr-deploy

Delivering a product on ReasonR ([plan 0042](https://github.com/tycheg/reasonr-compiler/blob/main/docs/plans/0042-delivery.md)): an environment is described once, in the platform's `deploy/`, and deployed one of three ways — Kubernetes with GitOps, an Ansible collection with Docker Compose, the same collection with Linux services — for the engine and every dependency, joined only by connections.

| | What it is |
|---|---|
| `cmd/reasonr-deploy` | `check` an environment against the platform, `render` it for Ansible or for Kubernetes with Argo CD, `secrets` for a scratch environment (and as Kubernetes Secrets), `image` the engine's image with the model, `needs` |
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

`reasonr-deploy check` refuses a description that deploys a dependency the engine does not use or misses one it does, uses an adapter the manifest does not link, places a dependency where the engine's way cannot reach it (plan 0042 §4), names a host the inventory lacks, leaves a variable the engine reads unset, or names a secret `secrets.yaml` does not; it warns of a version outside the release's support matrix.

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

`argocd/root.yaml` is the Application Argo CD starts from: it syncs `apps/`, an Application per operator — CloudNativePG, the Keycloak operator, Vault's chart — before the environment's, `env/`: a PostgreSQL cluster (with the audit's and Keycloak's databases), RustFS, Keycloak with the realms made from the model, the engine's configuration, its migration as a hook before the rollout and a Deployment per role, rolled one at a time. Each part keeps the name the engine's configuration reaches it by (`postgres:5432`, `vault:8200`…), as in the other ways. The secrets never enter the repository: the manifests name the Secret `reasonr-secrets`, which `secrets --kubernetes` makes from the references.

## Stages

| Stage | Status |
|---|---|
| P0. The description, `check`, the template's `deploy/` | done 2026-12-13 |
| P1. Compose: the collection's roles in the compose mode | done 2026-12-13: the pilot's staging on a Lima virtual machine (C3), the drift check empty |
| P2. S3 files | — |
| P3. The pipelines for GitHub and GitLab | — |
| P4. Kubernetes: Argo CD, the operators | done 2026-12-14: the pilot's staging-k8s on kind (C1) |
| P5. Linux services | described and checked, not rendered |
| P6–P8. Dependencies' life cycle, framework updates, backups | — |
