#!/usr/bin/env bash
# Promotes a part's release (plan 0042 §5): a merge request to the platform
# moving the pin PIN of its Makefile to VERSION. With AUTO_MERGE=true it
# merges itself once its pipeline passes — staging, which the platform's
# main deploys; production's waits for a person.
#
#   PLATFORM_URL   the platform repository (https)
#   PROMOTE_TOKEN  a token that may push to it and open merge requests
#   PIN VERSION    the Makefile's variable and its new value: MODEL v1.2.0
#   AUTO_MERGE     true: merge when the pipeline passes
#   FORGE          github or gitlab (by default the CI's own)
set -euo pipefail
: "${PLATFORM_URL:?}" "${PROMOTE_TOKEN:?}" "${PIN:?}" "${VERSION:?}"
forge=${FORGE:-$([ -n "${GITLAB_CI:-}" ] && echo gitlab || echo github)}
user=x-access-token
[ "$forge" = gitlab ] && user=oauth2
scheme=${PLATFORM_URL%%://*}
rest=${PLATFORM_URL#*://}
dir=$(mktemp -d)
git clone -q --depth 1 "$scheme://$user:$PROMOTE_TOKEN@$rest" "$dir"
cd "$dir"
grep -q "^$PIN ?= " Makefile || { echo "promote: the platform's Makefile has no $PIN" >&2; exit 1; }
PIN="$PIN" VERSION="$VERSION" perl -pi -e 's/^\Q$ENV{PIN}\E \?= .*/$ENV{PIN} ?= $ENV{VERSION}/' Makefile
if git diff --quiet; then
  echo "promote: $PIN is $VERSION already"
  exit 0
fi
branch="promote/$(echo "$PIN" | tr 'A-Z_' 'a-z-')-$VERSION"
title="Promote $PIN to $VERSION"
body="The release $VERSION of $PIN, promoted by reasonr-deploy (plan 0042 §5)."
git checkout -q -b "$branch"
git -c user.name="${GIT_USER_NAME:-reasonr-deploy}" -c user.email="${GIT_USER_EMAIL:-reasonr-deploy@users.noreply.github.com}" \
  commit -qam "$title"
git push -q -f origin "$branch"
case $forge in
github)
  repo=${rest#*/}
  repo=${repo%.git}
  export GH_TOKEN=$PROMOTE_TOKEN
  gh pr view --repo "$repo" "$branch" >/dev/null 2>&1 || gh pr create --repo "$repo" --head "$branch" --title "$title" --body "$body"
  if [ "${AUTO_MERGE:-}" = true ]; then
    gh pr merge --repo "$repo" --auto --squash --delete-branch "$branch"
  fi
  ;;
gitlab)
  host=${rest%%/*}
  project=${rest#*/}
  project=${project%.git}
  api="$scheme://$host/api/v4/projects/$(printf %s "$project" | sed 's#/#%2F#g')"
  auth="PRIVATE-TOKEN: $PROMOTE_TOKEN"
  iid=$(curl -fsS -H "$auth" "$api/merge_requests?state=opened&source_branch=$(printf %s "$branch" | sed 's#/#%2F#g')" |
    perl -MJSON::PP -0ne '$m = decode_json($_)->[0]; print $m->{iid} if $m')
  if [ -z "$iid" ]; then
    iid=$(curl -fsS -H "$auth" -X POST "$api/merge_requests" \
      --data-urlencode "source_branch=$branch" --data-urlencode "target_branch=${TARGET_BRANCH:-main}" \
      --data-urlencode "title=$title" --data-urlencode "description=$body" --data "remove_source_branch=true" |
      perl -MJSON::PP -0ne 'print decode_json($_)->{iid}')
  fi
  echo "promote: merge request !$iid"
  if [ "${AUTO_MERGE:-}" = true ]; then
    # The merge request's pipeline starts a moment after it opens.
    for _ in $(seq 1 30); do
      if curl -fsS -o /dev/null -H "$auth" -X PUT "$api/merge_requests/$iid/merge" --data "auto_merge=true" --data "should_remove_source_branch=true"; then
        echo "promote: !$iid merges when its pipeline passes"
        exit 0
      fi
      sleep 5
    done
    echo "promote: !$iid could not be set to merge itself" >&2
    exit 1
  fi
  ;;
*)
  echo "promote: unknown forge $forge" >&2
  exit 2
  ;;
esac
