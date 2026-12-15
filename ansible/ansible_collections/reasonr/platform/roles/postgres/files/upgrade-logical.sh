#!/bin/sh
# A major update of PostgreSQL in several instances (compiler plan 0046,
# plan 0042's D5): the next major's cluster beside the serving one, filled
# by logical replication, which sends rows rather than files and so works
# between majors.
#
#   upgrade-logical.sh sync|cutover|finish OLD NEW INSTANCES DB...
#
# sync: the schema copied, each database's tables published by the old
# cluster's leader and subscribed by the new one's, awaited in step;
# cutover: the old cluster read-only, its sessions closed (the engine waits
# and its apps repeat), the new one awaited at the old one's last change,
# the sequences carried over — then the caller points the proxy at the new
# cluster; finish: the sessions still held on the old cluster closed, the
# subscriptions dropped. PGPASS is the superuser's password the
# subscriptions connect with.
set -eu
step=$1 old=$2 new=$3 n=$4
shift 4
dbs="$*"
f=/opt/reasonr/postgres/compose.yaml
leader() {
  for i in $(seq 1 "$n"); do
    if [ "$(docker compose -f $f exec -T "pg$1-$i" psql -U reasonr -d postgres -tAc 'select pg_is_in_recovery()' 2>/dev/null)" = f ]; then
      echo "pg$1-$i"
      return
    fi
  done
  echo "no leader of PostgreSQL $1" >&2
  return 1
}
q() { docker compose -f $f exec -T "$1" psql -U reasonr -d "$2" -v ON_ERROR_STOP=1 -tAc "$3"; }
O=$(leader "$old")
N=$(leader "$new")
list=$(printf "'%s'," $dbs | sed 's/,$//')
case $step in
sync)
  for db in $dbs; do
    if [ "$(q "$N" "$db" "select count(*) from pg_subscription where subname = 'reasonr_upgrade_$db'")" = 0 ]; then
      docker compose -f $f exec -T "$O" pg_dump -U reasonr --schema-only --no-publications --no-subscriptions "$db" |
        docker compose -f $f exec -T "$N" psql -U reasonr -d "$db" -v ON_ERROR_STOP=1 -q >/dev/null
      # A table without a primary key replicates its updates and deletes whole.
      for t in $(q "$O" "$db" "select format('%I.%I', n.nspname, c.relname) from pg_class c join pg_namespace n on n.oid = c.relnamespace
          where c.relkind in ('r', 'p') and n.nspname not in ('pg_catalog', 'information_schema') and c.relreplident = 'd'
          and not exists (select 1 from pg_constraint k where k.conrelid = c.oid and k.contype = 'p')"); do
        q "$O" "$db" "alter table $t replica identity full" >/dev/null
      done
      [ "$(q "$O" "$db" "select count(*) from pg_publication where pubname = 'reasonr_upgrade'")" = 1 ] ||
        q "$O" "$db" "create publication reasonr_upgrade for all tables" >/dev/null
      q "$N" "$db" "create subscription reasonr_upgrade_$db connection 'host=$O port=5432 dbname=$db user=reasonr password=$PGPASS' publication reasonr_upgrade with (run_as_owner = true)" >/dev/null
    fi
  done
  for i in $(seq 1 1800); do
    # every table the old one publishes subscribed and copied
    behind=0
    for db in $dbs; do
      pub=$(q "$O" "$db" "select count(*) from pg_publication_tables where pubname = 'reasonr_upgrade'")
      got=$(q "$N" "$db" "select count(*) filter (where srsubstate = 'r') from pg_subscription_rel")
      # The subscription holds to the old cluster's leader and its slot
      # there: a switchover of the old cluster meanwhile loses them.
      if [ "$(q "$O" postgres "select count(*) from pg_replication_slots where slot_name = 'reasonr_upgrade_$db'")" = 0 ]; then
        echo "the slot of reasonr_upgrade_$db is gone on $O (a switchover of PostgreSQL $old): drop the new cluster to begin again" >&2
        exit 1
      fi
      [ "$pub" -gt 0 ] && [ "$got" = "$pub" ] || behind=1
    done
    [ $behind = 0 ] && { echo "in step: $dbs"; exit 0; }
    sleep 1
  done
  echo "the new cluster did not come in step" >&2
  exit 1
  ;;
cutover)
  for db in $dbs; do
    q "$O" postgres "alter database $db set default_transaction_read_only = on" >/dev/null
  done
  q "$O" postgres "select count(pg_terminate_backend(pid)) from pg_stat_activity
    where backend_type = 'client backend' and pid <> pg_backend_pid() and datname in ($list)" >/dev/null
  lsn=$(q "$O" postgres "select pg_current_wal_lsn()")
  for i in $(seq 1 600); do
    [ "$(q "$O" postgres "select coalesce(bool_and(confirmed_flush_lsn >= '$lsn'), false) from pg_replication_slots where slot_name like 'reasonr_upgrade_%'")" = t ] && break
    sleep 0.1
  done
  for db in $dbs; do
    q "$O" "$db" "select format('select setval(%L, %s, true);', format('%I.%I', schemaname, sequencename), last_value)
      from pg_sequences where last_value is not null" |
      docker compose -f $f exec -T "$N" psql -U reasonr -d "$db" -v ON_ERROR_STOP=1 -q >/dev/null
  done
  echo "the new cluster at the old one's last change ($lsn)"
  ;;
finish)
  q "$O" postgres "select count(pg_terminate_backend(pid)) from pg_stat_activity
    where backend_type = 'client backend' and pid <> pg_backend_pid() and datname in ($list)" >/dev/null
  for db in $dbs; do
    [ "$(q "$N" "$db" "select count(*) from pg_subscription where subname = 'reasonr_upgrade_$db'")" = 0 ] ||
      q "$N" "$db" "drop subscription reasonr_upgrade_$db" >/dev/null
  done
  # A table copy stopped halfway leaves its temporary slot, which keeps WAL.
  q "$O" postgres "select count(pg_drop_replication_slot(slot_name)) from pg_replication_slots
    where (slot_name like 'reasonr_upgrade_%' or slot_name like 'pg_%_sync_%') and not active" >/dev/null || true
  echo "PostgreSQL $new serves"
  ;;
esac
