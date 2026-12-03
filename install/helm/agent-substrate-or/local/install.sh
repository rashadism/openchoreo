#!/usr/bin/env bash
set -euo pipefail

# Local setup: a k3d cluster with Agent Substrate, OpenChoreo and this chart.

# Agent Substrate's charts and images, built from agent-substrate/substrate#4149.
SUBSTRATE_REGISTRY="${SUBSTRATE_REGISTRY:-ghcr.io/rashadism/substrate}"
SUBSTRATE_COMMIT="439b8f003dc794c0dacee7c531c4fc0fa8dd34c5"
SUBSTRATE_TAG="pr4149-${SUBSTRATE_COMMIT:0:9}"
SUBSTRATE_CHART_VERSION="0.1.0-pr4149.${SUBSTRATE_COMMIT:0:9}"
SUBSTRATE_RAW="https://raw.githubusercontent.com/agent-substrate/substrate/${SUBSTRATE_COMMIT}"
KUBECTL_ATE_VERSION="v1.0.1"

CLUSTER_NAME="${CLUSTER_NAME:-openchoreo}"
SYSTEM_NS="ate-system"
PODCERT_NS="podcertificate-controller-system"
ATEOR_NS="openchoreo-agent-substrate"
CONTROL_PLANE_NS="openchoreo-control-plane"
DATA_PLANE_NS="openchoreo-data-plane"
IMAGE_PREFIX="cr.openchoreo.dev/openchoreo"
IMAGE_TAG="latest-dev"
# OpenChoreo's workflow plane registry, as the host and the cluster see it.
REGISTRY_IN_CLUSTER="host.k3d.internal:10082"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
K3D_INSTALL="${ROOT}/install/k3d/k3d-install.sh"
K3D_CONFIG="${ROOT}/install/k3d/single-cluster/config.yaml"
CHART="${ROOT}/install/helm/agent-substrate-or"
CACHE="${XDG_CACHE_HOME:-$HOME/.cache}/openchoreo/agent-substrate"

usage() {
    cat <<EOF
Usage: install.sh [OPTIONS]

Creates the k3d cluster, installs Agent Substrate and OpenChoreo, then builds
and installs this chart from the checkout. Every option is passed on to
install/k3d/k3d-install.sh; --with-build is needed to run agents from locally
built images.

  --cluster-name NAME     k3d cluster name (default: openchoreo)
  -h, --help              Show this help

Environment:
  SUBSTRATE_REGISTRY      Registry holding the Agent Substrate images and charts
                          (default: ${SUBSTRATE_REGISTRY})
EOF
}

args=("$@")
while [[ $# -gt 0 ]]; do
    case $1 in
        --cluster-name) [[ $# -ge 2 ]] || { echo "ERROR: $1 requires an argument" >&2; exit 1; }
                        CLUSTER_NAME="$2"; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        *) shift ;;
    esac
done

KUBECTL="kubectl --context k3d-${CLUSTER_NAME}"
HELM="helm --kube-context k3d-${CLUSTER_NAME}"
NODE="k3d-${CLUSTER_NAME}-server-0"
ATE="${CACHE}/kubectl-ate-${KUBECTL_ATE_VERSION}"

step() { echo ""; echo "==> $1"; }
info() { echo "    $1"; }
fail() { echo "ERROR: $1" >&2; exit 1; }
ate() { "$ATE" --context "k3d-${CLUSTER_NAME}" "$@"; }

require_tools() {
    local missing=()
    for t in k3d kubectl helm docker curl jq openssl make go; do
        command -v "$t" >/dev/null 2>&1 || missing+=("$t")
    done
    [[ ${#missing[@]} -eq 0 ]] || fail "missing required tools: ${missing[*]}"
    docker info >/dev/null 2>&1 || fail "docker daemon is not reachable"
    [[ -f "$K3D_INSTALL" && -f "$K3D_CONFIG" ]] || fail "run this from an OpenChoreo checkout"
}

create_cluster() {
    if k3d cluster list 2>/dev/null | grep -q "^${CLUSTER_NAME} "; then
        info "cluster '${CLUSTER_NAME}' already exists, skipping creation"
        docker exec "$NODE" sh -c 'grep -q " /var/lib/ate " /proc/mounts' ||
            fail "cluster '${CLUSTER_NAME}' has no volume at /var/lib/ate; delete it and run this script again"
    else
        step "Creating k3d cluster '${CLUSTER_NAME}'"
        if docker info --format '{{.Name}}' 2>/dev/null | grep -qi colima; then
            info "Colima detected — disabling k3d DNS fix (K3D_FIX_DNS=0)"
            export K3D_FIX_DNS=0
        fi
        # /var/lib/ate cannot sit on the node's overlay root, and OpenChoreo installs its own Gateway API CRDs.
        k3d cluster create "$CLUSTER_NAME" --config "$K3D_CONFIG" \
            --volume "/var/lib/ate@server:*" \
            --k3s-arg "--disable=gateway-api-crd@server:*"
    fi
    # Agent Substrate's sandbox networking needs proxy ARP on the node.
    docker exec "$NODE" sysctl -q -w net.ipv4.conf.all.proxy_arp=1
}

fetch_kubectl_ate() {
    [[ -x "$ATE" ]] && return 0
    step "Fetching kubectl-ate ${KUBECTL_ATE_VERSION}"
    local os arch asset url
    os="$(uname -s | tr '[:upper:]' '[:lower:]')"
    case "$(uname -m)" in
        arm64|aarch64) arch=arm64 ;;
        x86_64|amd64) arch=amd64 ;;
        *) fail "unsupported architecture: $(uname -m)" ;;
    esac
    asset="kubectl-ate-${os}-${arch}"
    url="https://github.com/agent-substrate/substrate/releases/download/${KUBECTL_ATE_VERSION}/${asset}"
    mkdir -p "$CACHE"
    curl -fsSL -o "${ATE}.tmp" "$url"
    local want got
    want="$(curl -fsSL "${url}.sha256" | awk '{print $1}')"
    got="$(openssl dgst -sha256 "${ATE}.tmp" | awk '{print $NF}')"
    [[ "$want" == "$got" ]] || { rm -f "${ATE}.tmp"; fail "checksum mismatch for ${asset}"; }
    chmod +x "${ATE}.tmp"
    mv "${ATE}.tmp" "$ATE"
}

ca_pool() {
    local namespace="$1" name="$2" key_type="$3"
    $KUBECTL get secret "$name" -n "$namespace" >/dev/null 2>&1 ||
        ate admin make-ca-pool --ca-id=1 --name="$name" --secret-namespace="$namespace" --key-type="$key_type"
}

substrate_chart() {
    local name="$1" namespace="$2"
    shift 2
    $HELM upgrade --install "$name" "oci://${SUBSTRATE_REGISTRY}/charts/${name}" \
        --version "$SUBSTRATE_CHART_VERSION" --namespace "$namespace" \
        --set "image.registry=${SUBSTRATE_REGISTRY%%/*}" \
        --set "image.repository=${SUBSTRATE_REGISTRY#*/}" \
        --set "image.tag=${SUBSTRATE_TAG}" "$@"
}

install_postgres() {
    step "Installing PostgreSQL for Agent Substrate"
    local dir
    dir="$(mktemp -d)"
    cat >"${dir}/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ${SUBSTRATE_RAW}/manifests/ate-install/postgres/postgres.yaml
patches:
  - patch: |-
      apiVersion: apps/v1
      kind: StatefulSet
      metadata:
        name: postgres
        namespace: ${SYSTEM_NS}
      spec:
        template:
          spec:
            containers:
            - name: postgres
              resources:
                requests:
                  cpu: 250m
                limits:
                  cpu: "2"
  - target:
      kind: StatefulSet
      name: postgres
      namespace: ${SYSTEM_NS}
    patch: |-
      - op: replace
        path: /spec/volumeClaimTemplates/0/spec/resources/requests/storage
        value: 1Gi
EOF
    $KUBECTL kustomize "$dir" | $KUBECTL apply -f -
    rm -rf "$dir"
    $KUBECTL -n "$SYSTEM_NS" rollout status statefulset/postgres --timeout=5m
    curl -fsSL "${SUBSTRATE_RAW}/pkg/postgressetup/setup.sql" |
        $KUBECTL -n "$SYSTEM_NS" exec -i postgres-0 -c postgres -- \
        psql --no-psqlrc --set=ON_ERROR_STOP=1 --single-transaction --username=postgres --dbname=atepg \
        --set=substrate_schema=substrate \
        --set=substrate_owner_role=substrate_owner --set=substrate_owner_user=substrate_owner_user \
        --set=substrate_owner_password= \
        --set=substrate_readwrite_role=substrate_readwrite --set=substrate_readwrite_user=substrate_readwrite_user \
        --set=substrate_readwrite_password= >/dev/null

    local tls="sslmode=verify-full&sslrootcert=/run/servicedns.podcert.ate.dev/trust-bundle.pem" user key cert
    for user in readwrite owner; do
        cert="/run/postgres.podcert.ate.dev/substrate_${user}_user.pem"
        [[ "$user" == owner ]] && key=ownerConnectionString || key=readWriteConnectionString
        $KUBECTL create secret generic "substrate-postgres-${user}" -n "$SYSTEM_NS" \
            --from-literal="${key}=postgresql://substrate_${user}_user@postgres.${SYSTEM_NS}.svc:5432/atepg?${tls}&sslcert=${cert}&sslkey=${cert}" \
            --dry-run=client -o yaml | $KUBECTL apply -f -
    done
}

install_snapshot_storage() {
    step "Installing snapshot storage (RustFS)"
    $KUBECTL create secret generic rustfs-credentials -n "$SYSTEM_NS" \
        --from-literal=AWS_ACCESS_KEY_ID=rustfsadmin --from-literal=AWS_SECRET_ACCESS_KEY=rustfsadmin \
        --dry-run=client -o yaml | $KUBECTL apply -f -
    $KUBECTL apply -f "${SUBSTRATE_RAW}/manifests/ate-install/kind/rustfs.yaml"
    $KUBECTL -n "$SYSTEM_NS" rollout status deployment/rustfs --timeout=5m
    $KUBECTL -n "$SYSTEM_NS" wait job/rustfs-bucket-init --for=condition=Complete --timeout=5m
}

install_substrate() {
    if $HELM status substrate -n "$SYSTEM_NS" >/dev/null 2>&1; then
        info "Agent Substrate is already installed, skipping"
        return 0
    fi
    fetch_kubectl_ate

    step "Installing Agent Substrate (${SUBSTRATE_TAG})"
    local ns
    for ns in "$SYSTEM_NS" "$PODCERT_NS"; do
        $KUBECTL create namespace "$ns" --dry-run=client -o yaml | $KUBECTL apply -f -
    done
    substrate_chart substrate-crds "$SYSTEM_NS"

    local pool
    for pool in service-dns-ca-pool pod-identity-ca-pool postgres-ca-pool; do
        ca_pool "$PODCERT_NS" "$pool" ED25519
    done
    substrate_chart substrate-podcert "$PODCERT_NS" --wait --timeout 10m

    install_postgres
    install_snapshot_storage

    local storage=(
        --set objectStorePlugin.credentialsSecret=rustfs-credentials
        --set "objectStorePlugin.extraEnv[0].name=ATE_STORAGE_BACKEND" --set "objectStorePlugin.extraEnv[0].value=s3"
        --set "objectStorePlugin.extraEnv[1].name=AWS_REGION" --set "objectStorePlugin.extraEnv[1].value=us-east-1"
        --set "objectStorePlugin.extraEnv[2].name=AWS_ENDPOINT_URL" --set "objectStorePlugin.extraEnv[2].value=http://rustfs.${SYSTEM_NS}.svc:9000"
        --set "objectStorePlugin.extraEnv[3].name=AWS_S3_USE_PATH_STYLE" --set-string "objectStorePlugin.extraEnv[3].value=true"
    )
    # atelet pulls agent images itself, so the registry is named as the cluster sees it.
    substrate_chart substrate-atelet "$SYSTEM_NS" "${storage[@]}" \
        --set "atelet.extraArgs={--localhost-registry-replacement=${REGISTRY_IN_CLUSTER}}"

    $KUBECTL get secret actor-id-jwt-pool -n "$SYSTEM_NS" >/dev/null 2>&1 ||
        ate admin make-jwt-pool --name=actor-id-jwt-pool --secret-namespace="$SYSTEM_NS"
    ca_pool "$SYSTEM_NS" actor-id-ca-pool ECDSAP256
    ca_pool "$SYSTEM_NS" egress-mitm-ca-pool ECDSAP256
    local roots
    roots="$($KUBECTL get secret actor-id-ca-pool -n "$SYSTEM_NS" -o jsonpath='{.data.pool}' | openssl base64 -d -A |
        jq -r '.CAs[].RootCertificateDER' | while read -r der; do
            printf '%s' "$der" | openssl base64 -d -A | openssl x509 -inform DER -outform PEM
        done)"
    $KUBECTL create secret generic actor-id-ca-certs -n "$SYSTEM_NS" --from-literal=ca.crt="$roots" \
        --dry-run=client -o yaml | $KUBECTL apply -f -
    local issuer
    issuer="$($KUBECTL get --raw /.well-known/openid-configuration | jq -r .issuer)"
    $KUBECTL create configmap ate-api-authentication -n "$SYSTEM_NS" --from-literal=authentication.yaml="$(cat <<EOF
jwtProviders:
- name: kubernetes
  issuer: ${issuer}
  audiences: [api.${SYSTEM_NS}.svc]
  certificateAuthorityFile: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt
  discoveryTokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
EOF
)" --dry-run=client -o yaml | $KUBECTL apply -f -

    substrate_chart substrate "$SYSTEM_NS" "${storage[@]}" \
        --set atenetDataPlane=envoy \
        --set postgres.clientCertificates.enabled=true \
        --set postgres.readWriteConnectionStringSecretRef.name=substrate-postgres-readwrite \
        --set postgres.ownerConnectionStringSecretRef.name=substrate-postgres-owner \
        --set ateApi.snapshotLocation=gs://ate-snapshots/ \
        --set "atenetRouter.ingressAllowedSPIFFEIDs={spiffe://cluster.local/ns/${SYSTEM_NS}/sa/atenet-client,spiffe://cluster.local/ns/${ATEOR_NS}/sa/ateor-gateway}" \
        --set "ateApi.authorization.bootstrapOwners={system:serviceaccount:${SYSTEM_NS}:ate-client,spiffe://cluster.local/ns/${ATEOR_NS}/sa/ateor-controller}"
    $KUBECTL -n "$SYSTEM_NS" rollout status daemonset/atelet --timeout=5m
    $KUBECTL -n "$SYSTEM_NS" wait deployment --all --for=condition=Available --timeout=10m
}

# k3d-install.sh cannot be run over a finished install, so it is skipped then.
install_openchoreo() {
    if $HELM status openchoreo-data-plane -n openchoreo-data-plane >/dev/null 2>&1; then
        info "OpenChoreo is already installed, skipping"
        return 0
    fi
    "$K3D_INSTALL" --cluster-name "$CLUSTER_NAME" ${args[@]+"${args[@]}"}
}

# The ate workload type and the session endpoints come from the checkout.
update_openchoreo() {
    step "Updating OpenChoreo from the checkout"
    local crd deployment
    for crd in components componenttypes clustercomponenttypes componentreleases; do
        $KUBECTL apply --server-side --force-conflicts \
            -f "${ROOT}/install/helm/openchoreo-control-plane/crds/openchoreo.dev_${crd}.yaml" >/dev/null
    done
    build_images controller openchoreo-api cluster-gateway cluster-agent

    # The session endpoints are off by default.
    $KUBECTL -n "$CONTROL_PLANE_NS" set env deployment/openchoreo-api OC_API__AGENT_SUBSTRATE__ENABLED=true >/dev/null
    for deployment in controller-manager openchoreo-api cluster-gateway; do
        $KUBECTL -n "$CONTROL_PLANE_NS" rollout restart "deployment/${deployment}"
    done
    for deployment in controller-manager openchoreo-api cluster-gateway; do
        $KUBECTL -n "$CONTROL_PLANE_NS" rollout status "deployment/${deployment}" --timeout=5m
    done

    $HELM upgrade openchoreo-data-plane "${ROOT}/install/helm/openchoreo-data-plane" \
        --namespace "$DATA_PLANE_NS" --reset-then-reuse-values \
        --set "clusterAgent.agentSubstrate.gatewayURL=http://ateor-gateway-admin.${ATEOR_NS}.svc.cluster.local"
    $KUBECTL -n "$DATA_PLANE_NS" rollout restart deployment/cluster-agent-dataplane
    $KUBECTL -n "$DATA_PLANE_NS" rollout status deployment/cluster-agent-dataplane --timeout=5m
}

build_images() {
    local name images=()
    for name in "$@"; do
        make -C "$ROOT" --no-print-directory "docker.build.${name}" TAG="$IMAGE_TAG" IMAGE_REPO_PREFIX="$IMAGE_PREFIX"
        images+=("${IMAGE_PREFIX}/${name}:${IMAGE_TAG}")
    done
    k3d image import "${images[@]}" --cluster "$CLUSTER_NAME"
}

# A throwaway database: its data does not survive the pod.
install_ateor_postgres() {
    if ! $KUBECTL -n "$ATEOR_NS" get secret ateor-postgres >/dev/null 2>&1; then
        local password
        password="$(openssl rand -hex 16)"
        $KUBECTL -n "$ATEOR_NS" create secret generic ateor-postgres \
            --from-literal=password="$password" \
            --from-literal=connection-string="postgres://ateor:${password}@ateor-postgres.${ATEOR_NS}.svc:5432/ateor?sslmode=disable"
    fi
    $KUBECTL -n "$ATEOR_NS" apply -f "${CHART}/local/postgres.yaml"
    $KUBECTL -n "$ATEOR_NS" rollout status deployment/ateor-postgres --timeout=5m
}

install_chart() {
    step "Installing agent-substrate-or from the checkout"
    $KUBECTL create namespace "$ATEOR_NS" --dry-run=client -o yaml | $KUBECTL apply -f -
    # Agent Substrate's API admits only namespaces that carry this label.
    $KUBECTL label namespace "$ATEOR_NS" ate.dev/api-access=true --overwrite
    install_ateor_postgres
    build_images ateor-controller ateor-gateway
    # Helm installs a chart's CRDs once and never updates them.
    $KUBECTL apply --server-side --force-conflicts -f "${CHART}/crds/" >/dev/null
    $HELM upgrade --install agent-substrate-or "$CHART" --namespace "$ATEOR_NS" \
        --set postgres.connectionStringSecretRef.name=ateor-postgres --wait --timeout 5m
    $KUBECTL -n "$ATEOR_NS" rollout restart deployment/ateor-controller deployment/ateor-gateway
    $KUBECTL -n "$ATEOR_NS" rollout status deployment/ateor-controller --timeout=5m
    $KUBECTL -n "$ATEOR_NS" rollout status deployment/ateor-gateway --timeout=5m
    $KUBECTL apply -f "${CHART}/samples/platform/"
}

main() {
    require_tools
    create_cluster
    install_substrate
    install_openchoreo
    update_openchoreo
    install_chart
    echo ""
    info "Agent Substrate: ${SUBSTRATE_TAG} in namespace ${SYSTEM_NS}"
    info "This chart:      namespace ${ATEOR_NS}"
    info "kubectl-ate:     ${ATE}"
}

main
