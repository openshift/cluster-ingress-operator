all: generate build

PACKAGE=github.com/openshift/cluster-ingress-operator
MAIN_PACKAGE=$(PACKAGE)/cmd/ingress-operator

BIN=$(lastword $(subst /, ,$(MAIN_PACKAGE)))

ifneq ($(DELVE),)
GO_GCFLAGS ?= -gcflags=all="-N -l"
endif

GO=GO111MODULE=on GOFLAGS=-mod=vendor go
GO_LDFLAGS=-ldflags "-X github.com/istio-ecosystem/sail-operator/pkg/istioversion.versionsFilename=versions.ossm.yaml"
GO_BUILD_RECIPE=CGO_ENABLED=1 $(GO) build -o $(BIN) $(GO_GCFLAGS) $(GO_LDFLAGS) $(MAIN_PACKAGE)

ifdef TEST
TEST_UNIT ?= $(TEST)
TEST_E2E ?= $(TEST)
else
TEST_UNIT ?= ^.*$
TEST_E2E ?= ^TestAll$
endif

.PHONY: build
build: generate
	$(GO_BUILD_RECIPE)

.PHONY: buildconfig
buildconfig:
	hack/create-buildconfig.sh

.PHONY: cluster-build
cluster-build:
	hack/start-build.sh

# TODO: Add deepcopy generation script/target
.PHONY: generate
generate: manifests

.PHONY: update
update: crd sail-rbac

.PHONY: sail-rbac
sail-rbac:
	hack/update-sail-rbac.sh

# Generate profile-specific manifests.  The ingresses, ingresscontrollers and
# DNSRecord CRDs are delivered in the release payload by openshift/api.
.PHONY: crd
crd:
	hack/update-profile-manifests.sh

.PHONY: manifests
manifests:
	go generate ./pkg/manifests

.PHONY: test
test: generate
	CGO_ENABLED=1 $(GO) test -run "$(TEST_UNIT)" ./...

.PHONY: release-local
release-local:
	MANIFESTS=$(shell mktemp -d) hack/release-local.sh

.PHONY: test-e2e
test-e2e: generate
	CGO_ENABLED=1 $(GO) test -timeout 1.5h -count 1 -v -tags e2e -run "$(TEST_E2E)" ./test/e2e

.PHONY: test-e2e-list
test-e2e-list: generate
	@(cd ./test/e2e; E2E_TEST_MAIN_SKIP_SETUP=1 $(GO) test -list . -tags e2e | grep ^Test | sort)

.PHONY: gatewayapi-conformance
gatewayapi-conformance:
	hack/gatewayapi-conformance.sh

# Provision a leave-behind HTTPS Gateway for the CI TLS scanner.
# GATEWAY_NAME defaults to tls-scanner-gatewayapi (must match COMPONENT_FILTER).
.PHONY: gatewayapi-tls-scanner-setup
gatewayapi-tls-scanner-setup:
	GATEWAYAPI_TLS_SCANNER_SETUP=1 $(GO) test -timeout 30m -count 1 -v -tags e2e -run '^TestGatewayAPITLSScannerSetup$$' ./test/e2e

# Run a phase of the Gateway API Unmanaged upgrade test: setup before a cluster
# upgrade, and verify after it.  Setup leaves Gateway API in Unmanaged mode and
# records state in GATEWAYAPI_UNMANAGED_UPGRADE_STATE_FILE for verify.  Both
# phases expect the upgrade to reach
# GATEWAYAPI_UNMANAGED_UPGRADE_TARGET_RELEASE_IMAGE.  In CI, these default to a
# file in SHARED_DIR and to OPENSHIFT_UPGRADE_RELEASE_IMAGE_OVERRIDE, the target
# of the upgrade step.  The test discovery check makes a phase fail instead of
# passing without running anything if the test is renamed.
GATEWAYAPI_UNMANAGED_UPGRADE_TEST := TestGatewayAPIUnmanagedUpgrade
GATEWAYAPI_UNMANAGED_UPGRADE_STATE_FILE ?= $(if $(SHARED_DIR),$(SHARED_DIR)/gatewayapi-unmanaged-upgrade-state.json)
GATEWAYAPI_UNMANAGED_UPGRADE_TARGET_RELEASE_IMAGE ?= $(OPENSHIFT_UPGRADE_RELEASE_IMAGE_OVERRIDE)

.PHONY: gatewayapi-unmanaged-upgrade-setup gatewayapi-unmanaged-upgrade-verify
gatewayapi-unmanaged-upgrade-setup gatewayapi-unmanaged-upgrade-verify: gatewayapi-unmanaged-upgrade-%: generate
	@test -n '$(GATEWAYAPI_UNMANAGED_UPGRADE_STATE_FILE)' || { echo 'error: set GATEWAYAPI_UNMANAGED_UPGRADE_STATE_FILE or SHARED_DIR' >&2; exit 1; }
	@test -n '$(GATEWAYAPI_UNMANAGED_UPGRADE_TARGET_RELEASE_IMAGE)' || { echo 'error: set GATEWAYAPI_UNMANAGED_UPGRADE_TARGET_RELEASE_IMAGE or OPENSHIFT_UPGRADE_RELEASE_IMAGE_OVERRIDE' >&2; exit 1; }
	(cd ./test/e2e; E2E_TEST_MAIN_SKIP_SETUP=1 $(GO) test -list '^$(GATEWAYAPI_UNMANAGED_UPGRADE_TEST)$$' -tags e2e) | grep -qx '$(GATEWAYAPI_UNMANAGED_UPGRADE_TEST)'
	GATEWAYAPI_UNMANAGED_UPGRADE_PHASE=$* \
	GATEWAYAPI_UNMANAGED_UPGRADE_STATE_FILE='$(GATEWAYAPI_UNMANAGED_UPGRADE_STATE_FILE)' \
	GATEWAYAPI_UNMANAGED_UPGRADE_TARGET_RELEASE_IMAGE='$(GATEWAYAPI_UNMANAGED_UPGRADE_TARGET_RELEASE_IMAGE)' \
	CGO_ENABLED=1 $(GO) test -timeout 30m -count 1 -v -tags e2e -run '^$(GATEWAYAPI_UNMANAGED_UPGRADE_TEST)$$' ./test/e2e

.PHONY: test-pre-release-ossm
test-pre-release-ossm:
	hack/test-pre-release-ossm-images.sh

.PHONY: clean
clean:
	$(GO) clean
	rm -f $(BIN)
	rm -rf pkg/manifests/manifests

.PHONY: verify
verify: generate
	hack/verify-gofmt.sh
	hack/verify-generated-crd.sh
	hack/verify-profile-manifests.sh
	hack/verify-deps.sh
	hack/verify-e2e-test-all-presence.sh
	hack/verify-sail-rbac.sh
	$(MAKE) -C tests-extension verify

.PHONY: uninstall
uninstall:
	hack/uninstall.sh

.PHONY: run-local
run-local: build
	hack/run-local.sh
