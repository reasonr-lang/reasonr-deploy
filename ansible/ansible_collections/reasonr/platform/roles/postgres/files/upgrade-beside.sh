#!/bin/sh
# A major update of PostgreSQL on Linux services (compiler plan 0046, plan
# 0042's D5): the next major's Patroni cluster on hosts beside the serving
# one's, filled by logical replication. Run as root on the new cluster's
# leader; the old cluster is reached as the engine's user over the network.
#
#   upgrade-beside.sh sync|cutover DB...
#
# The engine's DSN names both clusters' members with
# target_session_attrs=read-write, the old ones first. sync: the engine's
# user read-only on the new cluster (so the engine keeps to the old one),
# the schema copied, each database subscribed to the old leader's
# publication (made by the caller, a superuser's), awaited in step.
# cutover: the old cluster's databases read-only and their sessions closed
# (the engine waits, its apps repeat; reconnecting, the client skips the
# old members), the new one awaited at the old one's last change, the
# sequences carried over, the engine's user writing on the new one; then
# the subscriptions dropped. Again after a cutover, it finishes one left
# halfway and changes nothing else. OLD_HOSTS: the old members' addresses,
# comma-separated; PGPASS: the engine's user's password, which the
# caller's reasonr_upgrade has too: the subscriptions' and the slots' user,
# which row-level security does not hide rows from.
set -eu
step=$1
shift
dbs="$*"
: "${OLD_HOSTS:?}" "${PGPASS:?}"
qn() { runuser -u postgres -- psql -d "$1" -v ON_ERROR_STOP=1 -tAc "$2"; }
old() { echo "host=$OLD_HOSTS port=5432 dbname=$1 user=${2:-reasonr} password=$PGPASS connect_timeout=5 target_session_attrs=primary"; }
# The old leader, read-only or not: as the engine's user (the databases'
# owner), or as reasonr_upgrade.
qo() { psql "$(old "$1")" -v ON_ERROR_STOP=1 -tAc "$2"; }
qu() { psql "$(old "$1" reasonr_upgrade)" -v ON_ERROR_STOP=1 -tAc "$2"; }
list=$(printf "'%s'," $dbs | sed 's/,$//')
# Each table's rows (those of under five million, which count fast).
rows="select format('%I.%I', s.schemaname, s.relname) || ' ' || (xpath('/row/c/text()',
  query_to_xml(format('select count(*) as c from %I.%I', s.schemaname, s.relname), false, true, '')))[1]::text
  from pg_stat_user_tables s join pg_class c on c.oid = s.relid where c.reltuples < 5000000 order by 1"
cut=$(qo postgres "select count(*) from pg_db_role_setting s join pg_database d on d.oid = s.setdatabase
  where d.datname = 'reasonr' and s.setrole = 0 and 'default_transaction_read_only=on' = any(s.setconfig)")

case $step in
sync)
  if [ "$cut" != 0 ]; then
    echo "the old cluster is read-only: the cutover is next"
    exit 0
  fi
  for db in $dbs; do
    qn "$db" "alter role reasonr in database $db set default_transaction_read_only = on" >/dev/null
    if [ "$(qn "$db" "select count(*) from pg_subscription where subname = 'reasonr_upgrade_$db'")" = 0 ]; then
      PGPASSWORD=$PGPASS pg_dump "$(old "$db")" --schema-only --no-publications --no-subscriptions |
        runuser -u postgres -- psql -d "$db" -v ON_ERROR_STOP=1 -q >/dev/null
      # A table without a primary key replicates its updates and deletes whole.
      for t in $(qo "$db" "select format('%I.%I', n.nspname, c.relname) from pg_class c join pg_namespace n on n.oid = c.relnamespace
          where c.relkind in ('r', 'p') and n.nspname not in ('pg_catalog', 'information_schema') and c.relreplident = 'd'
          and not exists (select 1 from pg_constraint k where k.conrelid = c.oid and k.contype = 'p')"); do
        qo "$db" "alter table $t replica identity full" >/dev/null
      done
      # Rows read as reasonr_upgrade and written as the subscription's
      # owner, a superuser: as the tables' owner, row-level security hides
      # them from the copy and refuses them.
      qn "$db" "create subscription reasonr_upgrade_$db connection '$(old "$db" reasonr_upgrade)' publication reasonr_upgrade with (run_as_owner = true)" >/dev/null
    fi
  done
  for i in $(seq 1 3600); do
    behind=0
    for db in $dbs; do
      pub=$(qo "$db" "select count(*) from pg_publication_tables where pubname = 'reasonr_upgrade'")
      got=$(qn "$db" "select count(*) filter (where srsubstate = 'r') from pg_subscription_rel")
      # The subscription holds to the old leader's slot: a switchover of
      # the old cluster meanwhile loses it.
      if [ "$(qu postgres "select count(*) from pg_replication_slots where slot_name = 'reasonr_upgrade_$db'")" = 0 ]; then
        echo "the slot of reasonr_upgrade_$db is gone on the old cluster (a switchover there): remove the new cluster and its WAL archive to begin again" >&2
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
  if [ "$cut" = 0 ]; then
    for db in $dbs; do
      qo postgres "alter database $db set default_transaction_read_only = on" >/dev/null
    done
    qo postgres "select count(pg_terminate_backend(pid)) from pg_stat_activity
      where backend_type = 'client backend' and pid <> pg_backend_pid() and datname in ($list)" >/dev/null
  fi
  if [ "$(qo postgres "select count(*) from pg_replication_slots where slot_name like 'reasonr_upgrade_%'")" != 0 ]; then
    lsn=$(qo postgres "select pg_current_wal_lsn()")
    for i in $(seq 1 600); do
      [ "$(qo postgres "select coalesce(bool_and(confirmed_flush_lsn >= '$lsn'), false) from pg_replication_slots where slot_name like 'reasonr_upgrade_%'")" = t ] && break
      sleep 0.1
    done
    # Never back: a sequence the new cluster already moved keeps its value.
    for db in $dbs; do
      qo "$db" "select format('select setval(%L, greatest(%s, (select last_value from %s)), true);',
          format('%I.%I', schemaname, sequencename), last_value, format('%I.%I', schemaname, sequencename))
        from pg_sequences where last_value is not null" |
        runuser -u postgres -- psql -d "$db" -v ON_ERROR_STOP=1 -q >/dev/null
    done
    echo "the new cluster at the old one's last change ($lsn)"
    # Before anything writes to it, the new cluster holds every row the old
    # one does; else the old one serves again.
    if [ "$(qn reasonr "select count(*) from pg_db_role_setting s join pg_roles r on r.oid = s.setrole
        join pg_database d on d.oid = s.setdatabase where r.rolname = 'reasonr' and d.datname = 'reasonr'
        and 'default_transaction_read_only=on' = any(s.setconfig)")" = 1 ]; then
      differ=""
      for db in $dbs; do
        d=$( { qu "$db" "$rows" | sed 's/^/old /'; qn "$db" "$rows" | sed 's/^/new /'; } |
          awk -v db="$db" '{n[$1, $2] = $3; t[$2] = 1} END {for (k in t) if (n["old", k] != n["new", k]) printf "%s.%s old %s new %s; ", db, k, n["old", k], n["new", k]}')
        differ="$differ$d"
      done
      if [ -n "$differ" ]; then
        for db in $dbs; do
          qo postgres "alter database $db reset default_transaction_read_only" >/dev/null
        done
        echo "the clusters' rows differ, the old cluster serves again: $differ" >&2
        exit 1
      fi
      echo "every table's rows alike"
    fi
  fi
  for db in $dbs; do
    qn "$db" "alter role reasonr in database $db reset default_transaction_read_only" >/dev/null
  done
  sleep 2
  qo postgres "select count(pg_terminate_backend(pid)) from pg_stat_activity
    where backend_type = 'client backend' and pid <> pg_backend_pid() and datname in ($list)" >/dev/null
  for db in $dbs; do
    [ "$(qn "$db" "select count(*) from pg_subscription where subname = 'reasonr_upgrade_$db'")" = 0 ] ||
      qn "$db" "drop subscription reasonr_upgrade_$db" >/dev/null
  done
  # A table copy stopped halfway leaves its temporary slot, which keeps WAL.
  qu postgres "select count(pg_drop_replication_slot(slot_name)) from pg_replication_slots
    where (slot_name like 'reasonr_upgrade_%' or slot_name like 'pg_%_sync_%') and not active" >/dev/null || true
  echo "the new cluster serves"
  ;;
esac
