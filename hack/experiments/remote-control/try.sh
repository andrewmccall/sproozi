#!/usr/bin/env bash
# Try `sproozi remote` for Claude Code with your own sign-in, on a throwaway
# Kind cluster or on local Docker. README.md has the steps.
#
#   try.sh up docker    set up a throwaway local installation
#   try.sh up cluster   set up a throwaway Kind cluster
#   try.sh down         delete everything that up made, sign-ins included
#
# Everything lives in ~/sproozi-remote-try. It never uses ~/.sproozi, your
# installed service, your kubectl contexts or Docker's sign-in helper.
#
# The offline proof (lab/prove.py) sets SPROOZI_TRY_DIR and SPROOZI_TRY_NAME (so
# that it can run beside yours), SPROOZI_TRY_LAB=1 (a fake vendor in the
# cluster, with an invented sign-in), SPROOZI_TRY_OFFER=0
# (the cluster doesn't offer remote control), and SPROOZI_TRY_PROVIDER_URL and
# SPROOZI_TRY_PROVIDER_CA (a fake vendor for the local installation).
set -euo pipefail
umask 077
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$here/../../.." && pwd)"
cd "$root"
work="${SPROOZI_TRY_DIR:-$HOME/sproozi-remote-try}"
# images.py loads only into clusters named for the mobility fixtures.
name="${SPROOZI_TRY_NAME:-remote-try}"
cluster="sproozi-mobility-$name"
sessions=sproozi-claude-sessions
prefix="sproozi-$name"
# images.py loads images of this name.
loaded=docker.io/sproozi-session
marker="$work/.made-by-try-sh"
export KUBECONFIG="$work/admin.kubeconfig"
export GOTOOLCHAIN="${GOTOOLCHAIN:-$(awk '$1 == "toolchain" {print $2}' go.mod)}"

step() { echo "== $*"; }
fail() { echo "$*" >&2; exit 1; }

# own_docker points Docker at the engine in use, with an empty configuration:
# Docker Desktop's sign-in helper can hang, and only public images are pulled.
own_docker() {
  local plugins="${DOCKER_CONFIG:-$HOME/.docker}/cli-plugins"
  DOCKER_HOST="${DOCKER_HOST:-$(docker context inspect --format '{{.Endpoints.docker.Host}}')}"
  export DOCKER_HOST DOCKER_CONFIG="$work/docker"
  mkdir -p "$DOCKER_CONFIG"
  [[ -s "$DOCKER_CONFIG/config.json" ]] || echo '{}' >"$DOCKER_CONFIG/config.json"
  if [[ -d "$plugins" && ! -e "$DOCKER_CONFIG/cli-plugins" ]]; then ln -s "$plugins" "$DOCKER_CONFIG/cli-plugins"; fi
  docker version >/dev/null || fail 'Docker does not answer: start Docker Desktop'
}

# The renderer needs PyYAML, which the default python3 may lack.
yaml_python() {
  local candidate
  for candidate in python3 python3.14 python3.13 python3.12 /usr/bin/python3; do
    if "$candidate" -c 'import yaml' 2>/dev/null; then echo "$candidate"; return; fi
  done
  fail "Install Python's PyYAML package"
}

build() {
  step 'Building sproozi and its images (the first time takes several minutes)'
  mkdir -p "$work/bin" "$work/home" "$work/logs"
  go build -o "$work/bin/sproozi" ./cmd/sproozi
  {
    docker build -f hack/demo/codex.Dockerfile -t "$prefix/clients:codex" . &&
      docker build -f internal/runtime/docker/image/clients.Dockerfile \
        --build-arg CODEX_CLIENTS_IMAGE="$prefix/clients:codex" -t "$prefix/clients:all" . &&
      docker build -f internal/runtime/docker/image/Dockerfile \
        --build-arg CLIENTS_IMAGE="$prefix/clients:all" -t "$loaded/native:$prefix" . &&
      { [[ "$1" != cluster ]] || docker build -t "$loaded/control:$prefix" .; }
  } >"$work/logs/images.log" 2>&1 || fail "The image build failed; see $work/logs/images.log"
  # The sproozi command of this test: its own home, installation and cluster.
  cat >"$work/sproozi" <<WRAPPER
#!/bin/sh
export HOME='$work/home' SPROOZI_ROOT='$work/root' KUBECONFIG='$work/sproozi.kubeconfig'
export DOCKER_HOST='$DOCKER_HOST' DOCKER_CONFIG='$DOCKER_CONFIG'
cd '$work/demo' && exec '$work/bin/sproozi' "\$@"
WRAPPER
  chmod 700 "$work/sproozi"
  if [[ ! -d "$work/demo/.git" ]]; then
    git init -q "$work/demo"
    echo 'A small repository for trying remote control.' >"$work/demo/README.md"
    git -C "$work/demo" add README.md
    git -C "$work/demo" -c user.name=try -c user.email=try@example.invalid -c commit.gpgsign=false commit -qm 'Start'
  fi
}

up_docker() {
  local python args=()
  [[ ! -e "$work/root" ]] || fail 'The local installation exists already: try.sh down first'
  python="$(yaml_python)"
  build docker
  # The cluster's approved instructions, so that a session can move there.
  "$python" "$here/render.py" --instructions >"$work/instructions.txt"
  [[ -z "${SPROOZI_TRY_PROVIDER_URL:-}" ]] || args=(--provider-url "$SPROOZI_TRY_PROVIDER_URL" --provider-ca-file "$SPROOZI_TRY_PROVIDER_CA")
  step 'Setting up the local installation'
  "$work/sproozi" init --harness claude-code --model claude-sonnet-5-5 --sign-in \
    --image "$(docker image inspect --format '{{.Id}}' "$loaded/native:$prefix")" \
    --instructions-file "$work/instructions.txt" ${args[@]+"${args[@]}"}
  cat <<NEXT

Ready. In this terminal:

  alias sproozi='$work/sproozi'
  sproozi run --harness claude-code --remote
NEXT
}

certificates() {
  local tls="$work/tls"
  mkdir -p "$tls"
  openssl req -x509 -newkey rsa:2048 -nodes -days 3 -subj '/CN=Remote control try CA' \
    -addext basicConstraints=critical,CA:TRUE -keyout "$tls/ca.key" -out "$tls/ca.pem" >/dev/null 2>&1
  openssl req -newkey rsa:2048 -nodes -subj '/CN=sproozi-gateway.sproozi-system.svc' \
    -keyout "$tls/leaf.key" -out "$tls/leaf.csr" >/dev/null 2>&1
  cat >"$tls/leaf.ext" <<EXT
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=DNS:sproozi-gateway.sproozi-system.svc,DNS:sproozi-gateway.sproozi-system.svc.cluster.local,DNS:api.anthropic.com,DNS:api.openai.com,DNS:sproozi-work.$sessions.svc,DNS:claude-fixture.sproozi-fixture.svc,DNS:platform.claude.com,DNS:chatgpt.com,DNS:auth.openai.com,DNS:api.individual.githubcopilot.com,DNS:api.business.githubcopilot.com,DNS:api.enterprise.githubcopilot.com,DNS:github.com,DNS:api.github.com
EXT
  openssl x509 -req -sha256 -days 3 -in "$tls/leaf.csr" -CA "$tls/ca.pem" -CAkey "$tls/ca.key" \
    -CAcreateserial -CAserial "$tls/ca.srl" -extfile "$tls/leaf.ext" -out "$tls/leaf.crt" >/dev/null 2>&1
  openssl rand -hex 32 >"$tls/work-token"
}

image() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))[sys.argv[2]]["image"])' "$work/images/images.json" "$1"; }

up_cluster() {
  local tls="$work/tls" python ns target token server args=()
  [[ ! -e "$KUBECONFIG" ]] || fail 'The cluster exists already: try.sh down first'
  python="$(yaml_python)"
  for target in kind kubectl openssl; do command -v "$target" >/dev/null || fail "Install $target"; done
  source hack/kind-up.sh
  source hack/verify/claude-remote-kind/service-account.sh
  KIND_NODE_IMAGE="${KIND_NODE_IMAGE:-$(sed -n 's/^KIND_NODE_IMAGE ?= //p' Makefile)}"
  export KIND_NODE_IMAGE
  build cluster
  make kustomize >/dev/null
  step "Creating the Kind cluster $cluster"
  bash hack/verify/fetch-calico.sh "$work/calico.yaml"
  SPROOZI_CNI_MANIFEST="$work/calico.yaml" SPROOZI_CNI_SELECTOR=k8s-app=calico-node SPROOZI_CNI_TIMEOUT=600s \
    kind_up "$cluster" "$KUBECONFIG"
  step 'Loading the images'
  python3 hack/verify/session-mobility/images.py --cluster "$cluster" --output-directory "$work/images" --tag "$prefix" >/dev/null
  step 'Installing Sproozi in it'
  certificates
  kubectl apply --server-side -f config/crd/bases >/dev/null
  kubectl wait --for=condition=Established --timeout=120s crd/agentpolicies.sproozi.com crd/agentruns.sproozi.com \
    crd/agentruntimes.sproozi.com crd/agenttemplates.sproozi.com >/dev/null
  for ns in sproozi-system sproozi-agents "$sessions" sproozi-fixture; do
    kubectl create namespace "$ns" >/dev/null
    wait_for_default_service_account "$ns"
  done
  kubectl -n sproozi-system create secret tls sproozi-gateway-tls --cert="$tls/leaf.crt" --key="$tls/leaf.key" >/dev/null
  kubectl -n sproozi-fixture create secret tls claude-fixture-tls --cert="$tls/leaf.crt" --key="$tls/leaf.key" >/dev/null
  kubectl -n "$sessions" create secret generic sproozi-work-credentials --from-file=tls.crt="$tls/leaf.crt" \
    --from-file=tls.key="$tls/leaf.key" --from-file=work-token="$tls/work-token" >/dev/null
  rm -f "${tls:?}/ca.key" "${tls:?}/leaf.key"
  [[ "${SPROOZI_TRY_LAB:-0}" != 1 ]] || args+=(--lab)
  [[ "${SPROOZI_TRY_OFFER:-1}" != 1 ]] || args+=(--offer)
  "$python" "$here/render.py" --control-image "$(image control)" --native-image "$(image native)" \
    --ca-file "$tls/ca.pem" ${args[@]+"${args[@]}"} >"$work/cluster.yaml"
  kubectl apply --server-side -f "$work/cluster.yaml" >/dev/null
  for target in sproozi-system/sproozi-controller-manager sproozi-system/sproozi-gateway "$sessions/sproozi-work"; do
    kubectl -n "${target%%/*}" rollout status "deployment/${target#*/}" --timeout=600s
  done
  if [[ "${SPROOZI_TRY_LAB:-0}" == 1 ]]; then
    kubectl -n sproozi-fixture rollout status deployment/claude-fixture --timeout=300s
    kubectl -n sproozi-agents wait pod/claude-login-seed --for=jsonpath='{.status.phase}'=Succeeded --timeout=300s
    kubectl -n sproozi-agents delete pod claude-login-seed --wait=true >/dev/null
  fi
  # The context that sproozi uses; it can reach the executor and nothing else.
  kubectl -n "$sessions" wait --for=jsonpath='{.data.token}' secret/sproozi-cli-token --timeout=120s >/dev/null
  token="$(kubectl -n "$sessions" get secret sproozi-cli-token -o jsonpath='{.data.token}' | base64 -d)"
  server="$(kubectl config view --minify --raw -o jsonpath='{.clusters[0].cluster.server}')"
  kubectl config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d >"$tls/cluster-ca.crt"
  kubectl --kubeconfig "$work/sproozi.kubeconfig" config set-cluster try --server="$server" \
    --certificate-authority="$tls/cluster-ca.crt" --embed-certs >/dev/null
  kubectl --kubeconfig "$work/sproozi.kubeconfig" config set-credentials sproozi-cli --token="$token" >/dev/null
  kubectl --kubeconfig "$work/sproozi.kubeconfig" config set-context sproozi --cluster=try --user=sproozi-cli \
    --namespace="$sessions" >/dev/null
  kubectl --kubeconfig "$work/sproozi.kubeconfig" config use-context sproozi >/dev/null
  cat <<NEXT

Ready. In this terminal:

  alias sproozi='$work/sproozi'
  sproozi run --cluster --repository sproozi --harness claude-code --remote
NEXT
}

up() {
  [[ "$1" == docker || "$1" == cluster ]] || fail 'Say where: try.sh up docker, or try.sh up cluster'
  # Only a folder that this script made is ever deleted.
  [[ ! -e "$work" || -e "$marker" ]] || fail "$work exists and this script did not make it"
  # The service's socket path must fit in 103 bytes.
  (( ${#work} <= 80 )) || fail "$work is too long a path"
  mkdir -p "$work"
  : >"$marker"
  own_docker
  "up_$1"
}

# down_docker removes what the local installation made, by its own network
# and volume names.
down_docker() {
  local installation id
  [[ -s "$work/root/installation.json" ]] || return 0
  installation="$(python3 - "$work/root" <<'PY'
import json, re, sys
found = re.search(r'sproozi-([0-9a-f]{8})\b', open(sys.argv[1] + "/installation.json").read())
print(found[1] if found else "")
PY
)"
  step 'Ending local sessions and the test service'
  for id in $("$work/sproozi" ls --json 2>/dev/null | python3 -c '
import json, sys
try: print(*[s["id"] for s in json.load(sys.stdin)["sessions"] if s["executor"] == "local"])
except (ValueError, KeyError): pass'); do
    "$work/sproozi" cancel "$id" >/dev/null 2>&1 || true
  done
  "$work/sproozi" service stop --leave-running >/dev/null 2>&1 || true
  [[ -n "$installation" ]] || return 0
  for id in $(docker ps -aq --filter "network=sproozi-$installation"); do docker rm -f "$id" >/dev/null; done
  for id in $(docker volume ls -q --filter "name=sproozi-$installation"); do docker volume rm "$id" >/dev/null; done
  for id in $(docker network ls -q --filter "name=sproozi-$installation"); do docker network rm "$id" >/dev/null; done
}

down() {
  local image left
  [[ -e "$work" ]] || { echo "Nothing to delete: $work does not exist."; return; }
  [[ -e "$marker" ]] || fail "$work was not made by this script; nothing was deleted"
  own_docker
  down_docker
  if kind get clusters 2>/dev/null | grep -Fxq "$cluster"; then kind delete cluster --name "$cluster"; fi
  for image in "$prefix/clients:codex" "$prefix/clients:all" "$loaded/native:$prefix" "$loaded/control:$prefix"; do
    docker image rm "$image" >/dev/null 2>&1 || true
  done
  left="$(kind get clusters 2>/dev/null | grep -Fx "$cluster" || true)"
  left+="$(docker image ls -q "$loaded/*:$prefix")$(docker image ls -q "$prefix/*")"
  [[ -z "$left" ]] || fail "Not everything could be deleted ($left); run try.sh down again"
  # Go and Docker make some folders read-only.
  chmod -R u+w "${work:?}"
  rm -rf "${work:?}"
  cat <<'DONE'
Deleted: the containers, the cluster, the images, the files and the sign-ins
stored in them. Docker keeps its shared build cache.

Your Claude account may still list a sign-in. Open
https://claude.ai/settings/account and look under "Where you're logged in".
Log out any entry from today that you don't know.
DONE
}

case "${1:-}" in
  up) up "${2:-}" ;;
  down) down ;;
  *) sed -n '2,11p' "${BASH_SOURCE[0]}"; exit 2 ;;
esac
