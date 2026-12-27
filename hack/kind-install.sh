#!/usr/bin/env bash
# Installs comet's bundle in a kind cluster, with the reference provider and one
# fake network element, and checks that the element's deployment stages in
# shadow mode with no change. Then it uninstalls in the documented order. The
# kind-install job in .github/workflows/ci.yaml runs it. See docs/install.md.
#
#   hack/kind-install.sh cni        # a network plugin that enforces NetworkPolicy
#   hack/kind-install.sh install    # cert-manager, the bundle, the element
#   hack/kind-install.sh verify     # pods Ready, session verified, shadow staged
#   hack/kind-install.sh fleet-sync # the central Fleet sync, and its element
#   hack/kind-install.sh uninstall  # the documented order, then the namespace
#   hack/kind-install.sh diagnose   # pod statuses and logs, for a failed run
#
# It expects a kind cluster in the current kubectl context, with the images
# ghcr.io/datum-cloud/comet-{controller,agent,inventory-fleet,provider-reference}:ci and
# comet-gnmitest:ci loaded into it (hack/kind-install.sh load does that for the
# cluster named in KIND_CLUSTER).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ns=comet-system
central_ns=comet-fleet-sync
calico_version="${CALICO_VERSION:-v3.33.1}"
cert_manager_version="${CERT_MANAGER_VERSION:-v1.22.0}"
# The username behind the deployment-repo writer label (see config/base).
writer=system:serviceaccount:flux-system:kustomize-controller
export PROVIDER_NAME=reference
work="${RUNNER_TEMP:-/tmp}/comet-kind"
mkdir -p "$work"

log() { echo "::group::$*"; }
endlog() { echo "::endgroup::"; }

# as_writer runs kubectl as the deployment repo. Admission refuses a comet
# object from any other identity.
as_writer() { kubectl --as="$writer" --as-group=system:masters "$@"; }

# cni installs a network plugin that enforces NetworkPolicy. The cluster is
# created without one (hack/kind/kind-config.yaml).
cni() {
  log "Install Calico ${calico_version}"
  kubectl apply -f "https://raw.githubusercontent.com/projectcalico/calico/${calico_version}/manifests/calico.yaml"
  kubectl -n kube-system rollout status daemonset/calico-node --timeout=300s
  kubectl -n kube-system rollout status deployment/calico-kube-controllers --timeout=300s
  kubectl wait --for=condition=Ready node --all --timeout=300s
  kubectl -n kube-system rollout status deployment/coredns --timeout=300s
  endlog
}

load() {
  for image in comet-controller comet-agent comet-inventory-fleet comet-provider-reference; do
    kind load docker-image --name "${KIND_CLUSTER:?set KIND_CLUSTER}" "ghcr.io/datum-cloud/${image}:ci"
  done
  kind load docker-image --name "${KIND_CLUSTER}" comet-gnmitest:ci
}

# netpol_enforced fails unless the cluster's CNI enforces NetworkPolicy: a pod
# that a deny-all egress policy selects must not reach another pod.
netpol_enforced() {
  log "Check that the cluster enforces NetworkPolicy"
  local agnhost=registry.k8s.io/e2e-test-images/agnhost:2.53
  kubectl create namespace netpol-check
  kubectl -n netpol-check run server --image="$agnhost" --port=8080 -- netexec --http-port=8080
  kubectl -n netpol-check wait --for=condition=Ready pod/server --timeout=120s
  local ip
  ip="$(kubectl -n netpol-check get pod server -o jsonpath='{.status.podIP}')"
  # connect runs a pod with the role label $1 that tries to reach the server,
  # and succeeds when it does. kubectl run does not report the pod's exit
  # code reliably, so read the pod's phase.
  local attempt=0
  connect() {
    attempt=$((attempt + 1))
    local pod="$1-${attempt}" phase=""
    kubectl -n netpol-check run "$pod" --restart=Never --image="$agnhost" --labels="role=$1" -- \
      connect --timeout=5s "${ip}:8080" >/dev/null
    for _ in $(seq 1 60); do
      phase="$(kubectl -n netpol-check get pod "$pod" -o jsonpath='{.status.phase}')"
      [[ "$phase" == Succeeded || "$phase" == Failed ]] && break
      sleep 2
    done
    kubectl -n netpol-check delete pod "$pod" --wait=false >/dev/null
    [[ "$phase" == Succeeded ]]
  }
  connect open || { echo "::error::the check pod cannot reach the server even without a policy"; exit 1; }
  kubectl -n netpol-check apply -f - <<POLICY
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: deny-egress
spec:
  podSelector:
    matchLabels:
      role: closed
  policyTypes: [Egress]
POLICY
  # The CNI programs a new policy a moment after the API accepts it.
  local enforced=false
  for _ in $(seq 1 10); do
    if ! connect closed; then
      enforced=true
      break
    fi
    sleep 3
  done
  if [[ "$enforced" != true ]]; then
    kubectl -n kube-system get daemonsets,pods -o wide
    echo "::error::the cluster does not enforce NetworkPolicy, so the bundle's isolation is not tested"
    exit 1
  fi
  echo "NetworkPolicy is enforced"
  kubectl delete namespace netpol-check --wait=false
  endlog
}

element_certs() {
  # One CA signs the fake element's serving certificate and the agent's client
  # certificate, as an operator's CA would.
  cd "$work"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
    -subj /CN=fake-element-ca -keyout ca.key -out ca.crt 2>/dev/null
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -subj /CN=fake-element -keyout server.key -out server.csr 2>/dev/null
  printf 'subjectAltName=DNS:fake-element\nextendedKeyUsage=serverAuth\n' > server.ext
  openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 1 \
    -extfile server.ext -out server.crt 2>/dev/null
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -subj /CN=comet-agent -keyout client.key -out client.csr 2>/dev/null
  printf 'extendedKeyUsage=clientAuth\n' > client.ext
  openssl x509 -req -in client.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 1 \
    -extfile client.ext -out client.crt 2>/dev/null
}

install() {
  log "Install cert-manager ${cert_manager_version}"
  kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/${cert_manager_version}/cert-manager.yaml"
  for d in cert-manager cert-manager-cainjector cert-manager-webhook; do
    kubectl -n cert-manager rollout status "deployment/${d}" --timeout=180s
  done
  endlog

  netpol_enforced

  log "Start the fake element"
  element_certs
  kubectl apply -f - <<< "apiVersion: v1
kind: Namespace
metadata:
  name: fake-element"
  kubectl -n fake-element create secret generic fake-element-tls \
    --from-file=tls.crt="$work/server.crt" --from-file=tls.key="$work/server.key" --from-file=ca.crt="$work/ca.crt"
  kubectl apply -f "$root/hack/kind/fake-element.yaml"
  kubectl -n fake-element rollout status deployment/fake-element --timeout=120s
  element_ip="$(kubectl -n fake-element get pod -l app=fake-element -o jsonpath='{.items[0].status.podIP}')"
  echo "The fake element is at ${element_ip}"
  echo "$element_ip" > "$work/element-ip"
  endlog

  log "Install the core and the reference provider"
  # Only the nodes that reach the management network run the agent.
  kubectl label node --all comet.datumapis.com/management-reach=true --overwrite
  # The agent and the controller reach the API server at its node address, and
  # the agent reaches the element's management address (see docs/install.md).
  export API_SERVER_IP ELEMENT_CIDR
  API_SERVER_IP="$(kubectl get endpointslices -l kubernetes.io/service-name=kubernetes -o jsonpath='{.items[0].endpoints[0].addresses[0]}')"
  ELEMENT_CIDR="$(cat "$work/element-ip")/32"
  echo "API server ${API_SERVER_IP}:6443, element ${ELEMENT_CIDR}"
  # The element's credentials are not part of the bundle.
  kubectl create namespace "$ns" --dry-run=client -o yaml | kubectl apply -f -
  kubectl -n "$ns" create secret generic fake-element \
    --from-file=ca.crt="$work/ca.crt" --from-file=tls.crt="$work/client.crt" --from-file=tls.key="$work/client.key"
  kustomize build --load-restrictor LoadRestrictionsNone "$root/hack/kind/overlay" \
    | envsubst '${PROVIDER_NAME} ${API_SERVER_IP} ${ELEMENT_CIDR}' | kubectl apply -f -
  endlog

  log "Install the webhook configuration once a controller replica is ready"
  kubectl -n "$ns" rollout status deployment/comet-controller --timeout=300s
  kustomize build --load-restrictor LoadRestrictionsNone "$root/config/webhook-install" | kubectl apply -f -
  endlog

  log "Create the fake element's objects"
  # Right after the webhook configuration, the Service may not route to the
  # ready replica yet, and every webhook fails closed. A deployment repo's
  # reconciler retries; so does this loop, for a minute.
  ELEMENT_IP="$(cat "$work/element-ip")" envsubst '${ELEMENT_IP}' < "$root/hack/kind/element.yaml" > "$work/element.yaml"
  local deadline=$((SECONDS + 60))
  until as_writer apply -f "$work/element.yaml"; do
    if ((SECONDS >= deadline)); then
      echo "::error::the element's objects were refused for a minute after the webhook configuration"
      return 1
    fi
    sleep 3
  done
  endlog
}

# wait_for polls a kubectl jsonpath until it prints the wanted value.
wait_for() {
  local what=$1 want=$2 timeout=$3
  shift 3
  local deadline=$((SECONDS + timeout)) got=""
  while ((SECONDS < deadline)); do
    got="$("$@" 2>/dev/null || true)"
    if [[ "$got" == "$want" ]]; then
      echo "ok: ${what} (${got})"
      return 0
    fi
    sleep 3
  done
  echo "::error::timed out after ${timeout}s waiting for ${what}: got '${got}', want '${want}'"
  return 1
}

verify() {
  log "Wait for every pod to be Ready"
  kubectl -n "$ns" rollout status deployment/comet-controller deployment/comet-agent --timeout=300s
  kubectl -n "$ns" rollout status deployment/comet-provider-reference --timeout=300s
  kubectl -n "$ns" wait --for=condition=Ready pod --all --timeout=300s
  kubectl -n fake-element wait --for=condition=Ready pod --all --timeout=60s
  kubectl get pods -A -o wide
  endlog

  log "Wait for the element's session to be verified"
  local ne=networkelement/fake-element cond='{.status.conditions[?(@.type=="%s")].status}'
  wait_for "the platform is Ready" True 240 \
    kubectl -n "$ns" get platform/reference -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}'
  for c in Reachable IdentityVerified OutOfBandManagement PlatformSupported Ready; do
    # shellcheck disable=SC2059
    wait_for "the element is ${c}" True 240 kubectl -n "$ns" get "$ne" -o jsonpath="$(printf "$cond" "$c")"
  done
  endlog

  log "Wait for the deployment to stage in shadow mode with no change"
  wait_for "the deployment's source" Shadow 240 \
    kubectl -n "$ns" get configdeployment/fake-element -o jsonpath='{.spec.source}'
  wait_for "the staged class" NoChange 240 \
    kubectl -n "$ns" get configdeployment/fake-element -o jsonpath='{.status.staged.class}'
  wait_for "the status is current" true 60 \
    kubectl -n "$ns" get configdeployment/fake-element \
      -o 'go-template={{eq .status.observedGeneration .metadata.generation}}'
  kubectl -n "$ns" get networkelement/fake-element configdeployment/fake-element -o yaml
  endlog
}

kubeconfig_for() {
  local token
  token="$(kubectl -n "$1" create token "$2" --duration=1h)"
  cat <<KUBECONFIG
apiVersion: v1
kind: Config
clusters:
- name: kind
  cluster:
    server: https://${API_SERVER_IP}:6443
    certificate-authority-data: ${ca_data}
users:
- name: sync
  user:
    token: ${token}
contexts:
- name: kind
  context: {cluster: kind, user: sync}
current-context: kind
KUBECONFIG
}

fleet_sync() {
  log "Create Fleet's API and one device"
  local ca_data
  export API_SERVER_IP
  API_SERVER_IP="$(kubectl get endpointslices -l kubernetes.io/service-name=kubernetes -o jsonpath='{.items[0].endpoints[0].addresses[0]}')"
  ca_data="$(kubectl config view --raw --minify -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')"
  kubectl create -f "$root/internal/inventoryfleet/testdata/fleet.datumapis.com.yaml"
  kubectl wait --for=condition=Established --timeout=60s -f "$root/internal/inventoryfleet/testdata/fleet.datumapis.com.yaml"
  kubectl create namespace fleet-inventory
  kubectl apply -f "$root/hack/kind/fleet-sync/inventory.yaml"
  endlog

  log "Install the central Fleet sync"
  kubectl create namespace "$central_ns"
  (umask 077
    kubeconfig_for fleet-inventory fleet-reader > "$work/fleet.kubeconfig"
    kubeconfig_for "$ns" comet-inventory-fleet > "$work/example-site.kubeconfig")
  kubectl -n "$central_ns" create secret generic comet-inventory-fleet-credentials \
    --from-file="$work/fleet.kubeconfig" --from-file="$work/example-site.kubeconfig"
  rm -f "$work/fleet.kubeconfig" "$work/example-site.kubeconfig"
  kustomize build --load-restrictor LoadRestrictionsNone "$root/hack/kind/fleet-sync" \
    | envsubst '${API_SERVER_IP}' | kubectl apply -f -
  kubectl -n "$central_ns" rollout status deployment/comet-inventory-fleet --timeout=180s
  endlog

  log "Check the lease, the site and the agent's access"
  local lease=lease/comet-inventory-fleet.comet.datumapis.com agent="system:serviceaccount:${ns}:comet-agent"
  wait_for "a sync pod holds the lease in ${central_ns}" true 120 \
    kubectl -n "$central_ns" get "$lease" -o 'go-template={{if .spec.holderIdentity}}true{{end}}'
  wait_for "${ns} holds no lease of the sync" "" 5 kubectl -n "$ns" get "$lease" --ignore-not-found -o name
  wait_for "the device's element is synced through the site API" True 120 \
    kubectl -n "$ns" get networkelement/fleet-switch -o jsonpath='{.status.conditions[?(@.type=="InventorySynced")].status}'
  wait_for "the agent reads Secrets in ${ns}" yes 30 kubectl auth can-i list secrets -n "$ns" --as="$agent"
  wait_for "the agent reads no Secret in ${central_ns}" no 30 kubectl auth can-i list secrets -n "$central_ns" --as="$agent"
  endlog
}

uninstall() {
  log "Uninstall in the documented order"
  # 1. The central Fleet sync and its credentials.
  kubectl delete namespace "$central_ns" --timeout=180s
  # 2. The webhook configuration, so nothing waits on the controller.
  kustomize build --load-restrictor LoadRestrictionsNone "$root/config/webhook-install" | kubectl delete -f - --timeout=60s
  # 3. The controller, the agent and the providers.
  kubectl -n "$ns" delete deployment comet-controller comet-agent "comet-provider-${PROVIDER_NAME}" --timeout=180s
  # 4. The namespace.
  kubectl delete namespace "$ns" --wait=false
  endlog
  log "Wait for the namespace to be gone"
  if ! kubectl wait --for=delete "namespace/${ns}" --timeout=240s; then
    kubectl get namespace "$ns" -o yaml || true
    echo "::error::namespace ${ns} did not finish deleting"
    return 1
  fi
  echo "namespace ${ns} is gone"
  endlog
}

diagnose() {
  set +e
  echo "::group::Pods"
  kubectl get pods -A -o wide
  echo "::endgroup::"
  echo "::group::Pods that are not Ready"
  for pod in $(kubectl get pods -A --no-headers | awk '{split($3, r, "/"); if (($4 != "Running" && $4 != "Completed") || r[1] != r[2]) print $1 "/" $2}'); do
    kubectl -n "${pod%%/*}" describe pod "${pod##*/}"
  done
  echo "::endgroup::"
  # A selector reads every replica, and the leader may be either.
  for target in "$ns app.kubernetes.io/component=controller" "$ns app.kubernetes.io/component=agent" \
    "$ns app.kubernetes.io/component=provider" "$central_ns app.kubernetes.io/component=inventory-fleet" "fake-element app=fake-element"; do
    read -r target_ns selector <<< "$target"
    echo "::group::Logs of ${selector} in ${target_ns}"
    kubectl -n "$target_ns" logs --selector "$selector" --all-containers --tail=500 --prefix
    echo "::endgroup::"
  done
  echo "::group::Logs of every comet-system pod, previous containers"
  kubectl -n "$ns" logs --selector app.kubernetes.io/part-of=comet --all-containers --previous --tail=200 --prefix
  echo "::endgroup::"
  echo "::group::Events in ${ns}"
  kubectl -n "$ns" get events --sort-by=.lastTimestamp
  echo "::endgroup::"
  echo "::group::comet objects"
  kubectl -n "$ns" get platform,networkelement,networkelementbinding,interface,enrollment,rolloutpolicy,configrevision,configdeployment -o yaml
  kubectl -n "$ns" get certificate,issuer
  echo "::endgroup::"
}

case "${1:-}" in
  cni) cni ;;
  load) load ;;
  install) install ;;
  verify) verify ;;
  fleet-sync) fleet_sync ;;
  uninstall) uninstall ;;
  diagnose) diagnose ;;
  *) echo "usage: $0 cni|load|install|verify|fleet-sync|uninstall|diagnose" >&2; exit 2 ;;
esac
