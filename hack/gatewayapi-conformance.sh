#!/bin/bash

set -euo pipefail

# Absolute path to this script's directory, used to locate carried gateway-api
# patches after the script cds into the clone directory.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Get Gateway API CRD bundle-version
BUNDLE_VERSION=$(oc get crds gateways.gateway.networking.k8s.io -ojson | jq -r '.metadata.annotations."gateway.networking.k8s.io/bundle-version"')

if [[ "${BUNDLE_VERSION}" == "null" ]]; then
    echo "Cannot find bundle-version annotation from Gateway API CRD"
    exit 1
fi
echo "Gateway API CRD bundle-version: ${BUNDLE_VERSION}"

GATEWAYCLASS_NAME=redhat

echo "Create GatewayClass \"${GATEWAYCLASS_NAME}\""
oc apply -f -<<EOF
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: ${GATEWAYCLASS_NAME}
spec:
  controllerName: openshift.io/gateway-controller/v1
EOF

oc wait --for=condition=Accepted=true "gatewayclass/$GATEWAYCLASS_NAME" --timeout=300s

echo "All gatewayclass status:"
oc get gatewayclass -A

CLONE_DIR=$(mktemp -d)
cd "${CLONE_DIR}"

# find the branch of gateway-api repo
RELEASE_VERSION=$(\grep -oP "^\d+\.\d+" <<<"${BUNDLE_VERSION#v}")
BRANCH="release-${RELEASE_VERSION}"
echo "gateway-api repo branch \"${BRANCH}\" into ${CLONE_DIR}..."

# clone the branch that matched the installed CRDs version
# branch release-1.0 -> bundle-version v1.0.0
# branch release-1.1 -> bundle-version v1.1.1
# branch release-1.2 -> bundle-version v1.2.1
git clone --branch "${BRANCH}" https://github.com/kubernetes-sigs/gateway-api
cd gateway-api

if [[ "$BUNDLE_VERSION" = "v1.3.0" ]]; then
    echo "Cherry-picking fix for CoreDNS deployment image tag shortname issue in v1.3.0"
    git fetch origin 7f612b97fec9edd3aa32d193a4e9b4c3161ed09a
    git cherry-pick 7f612b97fec9edd3aa32d193a4e9b4c3161ed09a
fi

# Patch conformance helper MakeTLSRequestAndExpectFailureResponse locally: it
# is one-shot and mistakes a not-yet-ready DNS/ELB connection error for the
# expected TLS rejection; the patch retries until the handshake reaches the
# client-cert stage or times out.  Convert to a cherry-pick once the fix lands in main.
git apply "${SCRIPT_DIR}/gateway-api-conformance-tls-failure-retry.patch"
echo "Applied gateway-api TLS failure-retry patch"

# Apply a patch to resolve DNS hostname to IP address before trying connections due to 
# AWS DNS propagation delays.
git apply "${SCRIPT_DIR}/gatewayapi-conformance-tcp-retry.patch"
echo "Applied the gatewayapi TCPRoute conformance patch"

echo "Go version: $(go version)"
if [[ -f go.work ]]; then
    go work vendor
else
    GOWORK=off go mod vendor
fi

# Override conformance suite timeouts at run time with
# --timeout-config-overrides, which gateway-api supports as of release-1.6.
# - MaxTimeToConsistency (upstream default 30s) bounds how long a test retries
#   requests until they succeed consistently.  The AWS ELB needs an extra ~60s
#   for DNS propagation.  See
#   <https://docs.aws.amazon.com/Route53/latest/DeveloperGuide/best-practices-dns.html#DNS_change_propagation>.
#   Also, GRPCRouteListenerHostnameMatching tests are taking longer than 150s
#   to converge to passing.
# - LatestObservedGenerationSet (upstream default 60s) bounds how long a test
#   waits for a resource's status to report its latest observedGeneration.
TIMEOUT_CONFIG_OVERRIDES="LatestObservedGenerationSet:120;MaxTimeToConsistency:600"

# SUPPORTED_FEATURES selects which conformance tests run.  A feature in this
# list does not mean that OpenShift supports it.
SUPPORTED_FEATURES=(
    BackendTLSPolicy
    BackendTLSPolicySANValidation
    Gateway
    GatewayAddressEmpty
    GatewayFrontendClientCertificateValidation
    GatewayFrontendClientCertificateValidationInsecureFallback
    GatewayHTTPListenerIsolation
    GatewayInfrastructure
    GatewayPort8080
    GRPCRoute
    HTTPRoute
    HTTPRoute303RedirectStatusCode
    HTTPRoute307RedirectStatusCode
    HTTPRoute308RedirectStatusCode
    HTTPRouteBackendProtocolH2C
    HTTPRouteBackendProtocolWebSocket
    HTTPRouteBackendRequestHeaderModification
    HTTPRouteBackendTimeout
    HTTPRouteCORS
    HTTPRouteDestinationPortMatching
    HTTPRouteHostRewrite
    HTTPRouteMethodMatching
    HTTPRouteNamedRouteRule
    HTTPRouteParentRefPort
    HTTPRoutePathRedirect
    HTTPRoutePathRewrite
    HTTPRoutePortRedirect
    HTTPRouteQueryParamMatching
    HTTPRouteRequestMirror
    HTTPRouteRequestMultipleMirrors
    HTTPRouteRequestPercentageMirror
    HTTPRouteRequestTimeout
    HTTPRouteResponseHeaderModification
    HTTPRouteSchemeRedirect
    ReferenceGrant
    TLSRoute
    TLSRouteModeMixed
    TLSRouteModeTerminate
    ListenerSet
    TCPRoute
)
SUPPORTED_FEATURES_CSV=$(IFS=,; echo "${SUPPORTED_FEATURES[*]}")

# UNSUPPORTED_FEATURES selects which conformance tests are skipped.  The
# conformance run does not claim to support these features.
UNSUPPORTED_FEATURES=(
    # We don't support specific address pool configuration
    # (https://redhat.atlassian.net/browse/NE-2416).
    GatewayStaticAddresses
    # Not supported by Istio 1.31.1 (https://github.com/istio/istio/blob/1.31.1/pilot/pkg/config/kube/gateway/supported_features.go#L22).
    GatewayBackendClientCertificate
    GatewayHTTPSListenerDetectMisdirectedRequests
    # Not currently claimed by the OpenShift conformance run.
    GRPCRouteNamedRouteRule
    # Retry is not part of the Gateway API v1.6.x standard-channel HTTPRoute
    # schema installed here; it exists only in the experimental channel.  With
    # strict validation the API server rejects spec.rules[N].retry as an
    # unknown field; otherwise the field may be pruned.  Retry is in the
    # standard channel by Gateway API v1.7.0.
    HTTPRouteRetry
    HTTPRouteRetryBackendTimeout
    HTTPRouteRetryConnectionError
    # The OpenShift Gateway API implementation does not support UDPRoute; the
    # operator configures Istio to ignore udproutes (see PILOT_IGNORE_RESOURCES
    # in pkg/operator/controller/gatewayclass/istio_olm.go).
    UDPRoute
    # OpenShift does not run the mesh conformance profiles.
    Mesh
    MeshClusterIPMatching
    MeshConsumerRoute
    MeshHTTPRouteBackendRequestHeaderModification
    MeshHTTPRouteNamedRouteRule
    MeshHTTPRouteQueryParamMatching
    MeshHTTPRouteRedirectPath
    MeshHTTPRouteRedirectPort
    MeshHTTPRouteRewritePath
    MeshHTTPRouteSchemeRedirect
)
UNSUPPORTED_FEATURES_CSV=$(IFS=,; echo "${UNSUPPORTED_FEATURES[*]}")

# OSSM version reported in the conformance report.
OSSM_VERSION="3.5.1"

# Conformance tests to skip.
SKIPPED_TESTS=()
SKIPPED_TESTS_CSV=$(IFS=,; echo "${SKIPPED_TESTS[*]}")

# Fail if this gateway-api version knows a feature used by a conformance test
# that is in neither list, or if a listed feature is unknown to it, instead of
# silently skipping tests.
go run "${SCRIPT_DIR}/gatewayapi-conformance-features/main.go" \
    --supported="${SUPPORTED_FEATURES_CSV}" \
    --unsupported="${UNSUPPORTED_FEATURES_CSV}"

echo "Start Gateway API Conformance Testing"
go test ./conformance -v -timeout 60m -run TestConformance -args "--gateway-class=${GATEWAYCLASS_NAME}" "--report-output=openshift.yaml" "--skip-tests=${SKIPPED_TESTS_CSV}" "--organization=Red Hat" "--project=Openshift Service Mesh" "--version=${OSSM_VERSION}" "--url=https://www.redhat.com/en/technologies/cloud-computing/openshift/container-platform" "--contact=https://github.com/openshift/cluster-ingress-operator" "--conformance-profiles=GATEWAY-HTTP,GATEWAY-GRPC,GATEWAY-TLS,GATEWAY-TCP" "--supported-features=${SUPPORTED_FEATURES_CSV}" "--timeout-config-overrides=${TIMEOUT_CONFIG_OVERRIDES}"
cat conformance/openshift.yaml
