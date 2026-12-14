#!/bin/sh
# A major update of the cluster in /var/lib/postgresql (OLD → NEW, plan 0042
# §6): a new cluster made like the old one, pg_upgrade copying into it, the
# old one kept as it was for a rollback (the environment's version back).
set -eu
od=/var/lib/postgresql/$OLD/docker
nd=/var/lib/postgresql/$NEW/docker
[ -f "$od/PG_VERSION" ] || { echo "no cluster of $OLD in $od"; exit 1; }
# A cluster of NEW left from before is not the old one's: it goes aside.
[ ! -e "$nd" ] || mv "$nd" "$nd.before-$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$nd"
chown postgres:postgres "$nd"
chmod 700 "$nd"
sums=--data-checksums
/usr/lib/postgresql/$OLD/bin/pg_controldata "$od" | grep -q 'Data page checksum version: *0' && sums=--no-data-checksums
cd /tmp
gosu postgres /usr/lib/postgresql/$NEW/bin/initdb -D "$nd" -U "$POSTGRES_USER" $sums >/dev/null
gosu postgres /usr/lib/postgresql/$NEW/bin/pg_upgrade -b /usr/lib/postgresql/$OLD/bin -B /usr/lib/postgresql/$NEW/bin \
  -d "$od" -D "$nd" -U "$POSTGRES_USER"
cp "$od/pg_hba.conf" "$nd/pg_hba.conf"
echo "upgraded $OLD to $NEW; $od kept"
