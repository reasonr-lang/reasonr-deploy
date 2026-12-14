#!/usr/bin/env bash
# Deploys the platform's environment ENVIRONMENT (plan 0042 §5), from the
# platform's directory after make tools deps; reasonr-deploy is the
# checkout REASONR_DEPLOY_DIR.
#
# Kubernetes: the engine's image with the model (reasonr-deploy image),
# pushed (PUSH=true) to REGISTRY or loaded into the kind cluster KIND (the
# artifact's image is there already: BUILD makes it); the environment
# rendered with that image into the GitOps repository GITOPS_URL (https,
# pushed with GITOPS_TOKEN; Argo CD reads GITOPS_REPO, by default the same)
# at the path ENVIRONMENT, committed and pushed: Argo CD applies it. With
# kubectl at hand (KUBECONFIG) the root Application is applied too.
#   PREVIEW=pr-12   a merge request's preview environment instead: its own
#                   namespace, its secrets applied, at previews/pr-12;
#                   STOP=true removes it.
#   IMAGE_TAG       the image's build suffix (default: the commit)
# Its parts on hosts (C2), when it has them: the collection's playbook run
# beside (.deploy/ENVIRONMENT-hosts), then their EndpointSlices applied
# (Argo CD leaves EndpointSlices out).
# Compose and Linux services: the environment rendered for Ansible and the
# collection's playbook run (the hosts reachable by SSH).
set -euo pipefail
: "${ENVIRONMENT:?}" "${REASONR_DEPLOY_DIR:?}"
platform=$PWD
deploy() { go run -C "$REASONR_DEPLOY_DIR" ./cmd/reasonr-deploy -C "$platform" "$@"; }
kube() { [ -n "${KUBECONFIG:-}${KIND:-}" ] && command -v kubectl >/dev/null; }
path=$ENVIRONMENT
name=$ENVIRONMENT
if [ -n "${PREVIEW:-}" ]; then
  path=previews/$PREVIEW
  name=$ENVIRONMENT-$PREVIEW
fi
gitops=
# publish commits the GitOps tree and pushes it; another deploy may push
# first (an environment and a preview at once): rebased, pushed again.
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
if [ -n "${GITOPS_URL:-}" ]; then
  gitops=$(mktemp -d)
  scheme=${GITOPS_URL%%://*}
  rest=${GITOPS_URL#*://}
  user=x-access-token
  [ -n "${GITLAB_CI:-}" ] && user=oauth2
  git clone -q "$scheme://${GITOPS_TOKEN:+$user:$GITOPS_TOKEN@}$rest" "$gitops"
fi

# A preview's end needs no checkout of the platform: its branch may be gone.
if [ "${STOP:-}" = true ]; then
  : "${PREVIEW:?a preview to stop}" "${GITOPS_URL:?}"
  # The root's finalizer deletes the Applications, theirs the resources.
  if kube; then
    kubectl -n argocd delete application "$name-root" --ignore-not-found --wait=true --timeout=5m
    kubectl delete namespace "reasonr-$name" --ignore-not-found --wait=false
  fi
  rm -rf "${gitops:?}/$path"
  publish "Remove $name"
  echo "deploy: $name removed"
  exit 0
fi

way=$(sed -n 's/^deploy: *//p' "deploy/environments/$ENVIRONMENT/environment.yaml")
if [ "$way" != kubernetes ]; then
  deploy render "$ENVIRONMENT"
  ANSIBLE_COLLECTIONS_PATH="$REASONR_DEPLOY_DIR/ansible" ANSIBLE_HOST_KEY_CHECKING=False \
    ansible-playbook -i ".deploy/$ENVIRONMENT/inventory.yml" ".deploy/$ENVIRONMENT/site.yml" </dev/null
  exit 0
fi
: "${GITOPS_URL:?the GitOps repository}"

if [ -n "${BUILD:-}" ]; then
  sh -c "$BUILD"
fi
image=$(deploy image --tag "${IMAGE_TAG:-$(git rev-parse --short HEAD)}" ${REGISTRY:+--registry "$REGISTRY"} \
  ${PUSH:+--push} "$ENVIRONMENT" | tail -1)
if [ -n "${KIND:-}" ]; then
  kind load docker-image "$image" --name "$KIND" >/dev/null
fi
if [ -n "${PREVIEW:-}" ] && kube; then
  deploy secrets --kubernetes --preview "$PREVIEW" "$ENVIRONMENT" | kubectl apply -f - >/dev/null
fi
rm -rf "${gitops:?}/$path"
deploy render -o "$gitops/$path" --repo "${GITOPS_REPO:-$GITOPS_URL}" --path "$path" --image "$image" \
  ${PREVIEW:+--preview "$PREVIEW"} "$ENVIRONMENT" >/dev/null
hosts=.deploy/$ENVIRONMENT-hosts
if [ -z "${PREVIEW:-}" ] && [ -f "$hosts/site.yml" ]; then
  ANSIBLE_COLLECTIONS_PATH="$REASONR_DEPLOY_DIR/ansible" ANSIBLE_HOST_KEY_CHECKING=False \
    ansible-playbook -i "$hosts/inventory.yml" "$hosts/site.yml" </dev/null
  if kube; then
    kubectl create namespace "reasonr-$name" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
    kubectl apply -f "$hosts/endpoints.yaml" >/dev/null
  fi
fi
publish "Deploy $name: $image"
if kube; then
  kubectl apply -f "$gitops/$path/argocd/root.yaml" >/dev/null
  # Argo CD reads the repository now rather than at its next poll.
  for a in root environment; do
    kubectl -n argocd annotate application "$name-$a" argocd.argoproj.io/refresh=normal --overwrite >/dev/null 2>&1 || true
  done
fi
echo "deploy: $name runs $image"
