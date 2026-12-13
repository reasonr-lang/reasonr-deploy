# reasonr.platform

The Ansible collection of plan 0042: a role per part of a ReasonR platform,
each with `mode: compose` (a Compose project on the host) or `mode: systemd`
(the distribution's packages and units; stage P5). `reasonr-deploy render
<env>` writes the inventory, the variables and the playbook from the
platform's `deploy/environments/<env>`; the roles read only those variables:

| Role | The variables | Gives |
|---|---|---|
| `docker` | — | Docker and its Compose plugin (Debian, Rocky) |
| `postgres` | `reasonr_postgres`, `reasonr_secrets['postgres-password']` | `reasonr_connections['postgres']` |
| `mongodb` | `reasonr_mongodb` | a one-node replica set |
| `kafka` | `reasonr_kafka` | one KRaft node |
| `vault` | `reasonr_vault`, `reasonr_secrets['vault-token']` | the KMS's transit key `reasonr` |
| `s3` | `reasonr_s3` (server `rustfs`), `reasonr_secrets['s3-access-key']`, `['s3-secret-key']` | the buckets `files`, `backups` |
| `keycloak` | `reasonr_keycloak`, `reasonr_secrets['keycloak-admin-password']`, the realms in `reasonr_keycloak.realms` | the sign-in |
| `engine` | `reasonr_engine`, `reasonr_artifact`, `reasonr_services` | the engine's roles, the product's services, waits for `/readyz` |
