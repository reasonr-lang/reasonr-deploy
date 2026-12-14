"""The newest finished base backup at or before TO (RFC 3339; "" — the
newest), from barman-cloud-backup-list --format json on stdin."""
import json
import os
import sys
from datetime import datetime, timezone


def end(b):
    # end_time is the server's local time; end_time_iso carries its offset.
    if b.get("end_time_iso"):
        return datetime.fromisoformat(b["end_time_iso"])
    return datetime.strptime(b["end_time"], "%a %b %d %H:%M:%S %Y").replace(tzinfo=timezone.utc)


to = os.environ.get("TO") or None
if to:
    to = datetime.fromisoformat(to.replace("Z", "+00:00"))
done = [b for b in json.load(sys.stdin)["backups_list"] if b["status"] == "DONE"]
done = [b for b in done if to is None or end(b) <= to]
print(done[-1]["backup_id"] if done else "")
