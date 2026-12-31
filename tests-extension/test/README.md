# cluster-ingress-operator OTE Test Extension — Gateway API, LB Security Groups, Canary Node Placement & Ingress QE Tests

All 64 test cases cover Gateway API CRD lifecycle, AWS NLB security group management, canary node placement tolerations, and ported Ingress QE coverage, including cloud load-balancer, TLS, HAProxy tuning, and Gateway API QE tests, split across nine test files.

**Migration scope:** The Gateway API QE migration adds only the three cases
in `qe/gatewayapicontroller.go` on top of 54 pre-existing tests, bringing the
total to 57. The three `qe/tls.go` cases already existed on `main` before
this migration; their row below documents existing coverage, not new TLS
cases.

## Test Files

| File | Tests | Description |
|------|-------|-------------|
| `gatewayapi.go` | 5 | Gateway API CRD lifecycle tests (installation, deletion protection, update protection) |
| `lb_security_groups.go` | 5 | AWS NLB security group management tests (managed, unmanaged, reconciliation) |
| `canary_node_placement.go` | 7 | Canary node placement tolerations applied, replaced, cleared, and plumbed verbatim on the canary daemonset; empty, invalid, and rejected writes; positive and negative feature-gate coverage, plus HyperShift guest check |
| `qe/ingress_operator.go` | 14 | IngressController lifecycle, router deployment, routing, and certificate tests |
| `qe/ingress.go` | 13 | Ingress-to-Route conversion, subdomain and shard routing, service recovery, capability, destination-CA, and label propagation |
| `qe/cloud_load_balancer.go` | 5 | Default endpoint publishing and AWS/Azure load-balancer configuration tests |
| `qe/tls.go` | 3 | Pre-existing TLS security profiles and post-quantum curve settings |
| `qe/tuning.go` | 9 | HAProxy tuningOptions configuration and validation tests |
| `qe/gatewayapicontroller.go` | 3 | Added by the Gateway API QE migration: RBAC, usage metrics, and HPA coverage |

## Test Suites

Each component has its own suite family, selected positively on the component's
feature-gate tag. The families are disjoint, and together they cover every test:

| Family | Selects on | Tests |
|--------|-----------|-------|
| `gateway-api/*` | `[OCPFeatureGate:GatewayAPI]` | 5 |
| `lb-security-groups/*` | `[OCPFeatureGate:IngressControllerLBSecurityGroupsAWS]` | 5 |
| `ingress-operator/*` | `[OTP]` | 47 |
| `ingress/*` | everything (all component families combined) | 64 |

The three Gateway API QE cases in `qe/gatewayapicontroller.go` belong to
`ingress-operator/*`, not the CRD-only `gateway-api/*` family. OCP-81976
(RBAC) and OCP-88574 (HPA) run in the parallel conformance subset;
OCP-86110 (usage metrics) runs in the serial conformance subset. Their
platform and capability restrictions are documented in
[`qe/README.md`](qe/README.md#support-matrix). All three cases are enabled on
HyperShift cloud clusters and private clusters; OCP-81976 still requires the
`ImageRegistry` capability.

The five gate-enabled canary specs are `[Serial]` and run in
`ingress/serial` (and `openshift/conformance/serial` through its parent);
the gate-disabled spec has no `[Serial]` tag and runs in
`ingress/parallel` (`openshift/conformance/parallel`); the HyperShift
guest spec also runs in `ingress/parallel` and only on
`topology=External` clusters. They mutate the singleton
`spec.canary.nodePlacement.tolerations` on
`ingresses.operator.openshift.io/cluster` — the Serial guard prevents
parallel `MergeFrom` clobber and dirty `DeferCleanup` restore — and all
are `Informing` until they build a reliability record. Five run only on
gate-enabled clusters (e.g. TechPreview jobs), one only on gate-disabled
clusters (Default jobs), and one only on HyperShift hosted guests, so
together they cover the feature-gated behavior every way. All skip where
the CRD or daemonset is absent or unreachable (e.g. on HyperShift hosted
clusters the CRD and operator live on the management cluster and are not
exposed to the guest kubeconfig, while routers still run on guest nodes).

### gateway-api/parallel
Gateway API CRD tests (5) — non-Serial, non-Disruptive, non-Slow. Read-only/DryRun, fully independent.

### gateway-api/serial
Serial or Disruptive Gateway API tests (none currently)

### gateway-api/slow
Slow Gateway API tests (none currently)

### lb-security-groups/all
All 5 LB Security Groups tests (AWS-only, feature-gated). Runs with `Parallelism: 1`,
because each test provisions its own IngressController and NLB.

### lb-security-groups/parallel
The same 5 tests, contributed to `openshift/conformance/parallel`.

### lb-security-groups/serial
Serial or Disruptive LB Security Groups tests (none currently)

### lb-security-groups/slow
Slow LB Security Groups tests (none currently)

The 4 managed LB Security Groups tests use a `g.Ordered` Ginkgo container. Each test's `BeforeAll` creates its own IngressController, so tests work independently when OTE re-execs them as separate processes (via `run-test` or `run-suite`). No `[Serial]` tag is needed.

## How to Run

```bash
# Run these commands from the repository root
cd tests-extension

export KUBECONFIG=/path/to/kubeconfig

# Build the binary
make build

# List all available suites
./bin/cluster-ingress-operator-tests-ext list suites

# List all tests
./bin/cluster-ingress-operator-tests-ext list tests
```

### Run All Gateway API & LB Security Groups Tests

```bash
# Run the 5 Gateway API tests via suite
./bin/cluster-ingress-operator-tests-ext run-suite gateway-api/parallel

# Run the 5 LB Security Groups tests via suite (AWS-only, one IC/NLB at a time)
./bin/cluster-ingress-operator-tests-ext run-suite lb-security-groups/all

# Same tests, without pinning concurrency (provisions up to 5 ICs and NLBs at once)
./bin/cluster-ingress-operator-tests-ext run-suite lb-security-groups/parallel
```

### Run by Test File

```bash
# Run only Gateway API CRD tests (parallel-safe, no ordering constraints)
./bin/cluster-ingress-operator-tests-ext list -o names | grep -F '[OCPFeatureGate:GatewayAPI]' | ./bin/cluster-ingress-operator-tests-ext run-test

# Run the 3 Gateway API QE cases one at a time, including the serial metric case
./bin/cluster-ingress-operator-tests-ext list -o names | grep -F 'Component_GatewayAPI' | ./bin/cluster-ingress-operator-tests-ext run-test --max-concurrency=1

# Run only LB Security Groups tests (AWS-only, skipped on non-AWS)
# Each test runs in its own process with its own BeforeAll, so they work independently
./bin/cluster-ingress-operator-tests-ext list -o names | grep IngressControllerLBSecurityGroupsAWS | ./bin/cluster-ingress-operator-tests-ext run-test
```

For the three explicit Gateway API QE test names, see
[Run only `gatewayapicontroller.go` cases](qe/README.md#run-only-gatewayapicontrollergo-cases).

### Run Only gatewayapi.go Tests

```bash
# Run all 5 Gateway API CRD tests by name filter (parallel-safe)
./bin/cluster-ingress-operator-tests-ext run-test \
  -n "[sig-network][OCPFeatureGate:GatewayAPI][Feature:Router][apigroup:gateway.networking.k8s.io] Verify Gateway API CRDs and ensure required CRDs should already be installed [Suite:openshift/conformance/parallel]" \
  -n "[sig-network][OCPFeatureGate:GatewayAPI][Feature:Router][apigroup:gateway.networking.k8s.io] Verify Gateway API CRDs and ensure existing CRDs can not be deleted [Suite:openshift/conformance/parallel]" \
  -n "[sig-network][OCPFeatureGate:GatewayAPI][Feature:Router][apigroup:gateway.networking.k8s.io] Verify Gateway API CRDs and ensure existing CRDs can not be updated [Suite:openshift/conformance/parallel]" \
  -n "[sig-network][OCPFeatureGate:GatewayAPI][Feature:Router][apigroup:gateway.networking.k8s.io] Verify Gateway API CRDs and ensure CRD of standard group can not be created [Suite:openshift/conformance/parallel]" \
  -n "[sig-network][OCPFeatureGate:GatewayAPI][Feature:Router][apigroup:gateway.networking.k8s.io] Verify Gateway API CRDs and ensure CRD of experimental group is not installed [Suite:openshift/conformance/parallel]"
```

### Run Only lb_security_groups.go Tests

```bash
# Run all 5 LB Security Groups tests by name filter
# OTE re-execs each test as a separate process; each gets its own BeforeAll and IC
./bin/cluster-ingress-operator-tests-ext run-test \
  -n "[sig-network-edge][OCPFeatureGate:IngressControllerLBSecurityGroupsAWS][Feature:Router][apigroup:operator.openshift.io] AWS NLB security groups managed through the IngressController spec provisions a LoadBalancer service with the specified security group [Suite:openshift/conformance/parallel]" \
  -n "[sig-network-edge][OCPFeatureGate:IngressControllerLBSecurityGroupsAWS][Feature:Router][apigroup:operator.openshift.io] AWS NLB security groups managed through the IngressController spec effectuates an update to the security groups [Suite:openshift/conformance/parallel]" \
  -n "[sig-network-edge][OCPFeatureGate:IngressControllerLBSecurityGroupsAWS][Feature:Router][apigroup:operator.openshift.io] AWS NLB security groups managed through the IngressController spec removes the security groups using the auto-delete-load-balancer annotation [Suite:openshift/conformance/parallel]" \
  -n "[sig-network-edge][OCPFeatureGate:IngressControllerLBSecurityGroupsAWS][Feature:Router][apigroup:operator.openshift.io] AWS NLB security groups managed through the IngressController spec reflects the effective security groups in the IngressController status [Suite:openshift/conformance/parallel]" \
  -n "[sig-network-edge][OCPFeatureGate:IngressControllerLBSecurityGroupsAWS][Feature:Router][apigroup:operator.openshift.io] AWS NLB security groups set directly on the LoadBalancer service (unmanaged) preserves a security groups annotation and reconciles once the spec matches [Suite:openshift/conformance/parallel]"
```

### Run Only the Unmanaged LB Security Groups Test

```bash
# This test is self-contained (has its own BeforeEach) and can run independently
./bin/cluster-ingress-operator-tests-ext run-test "[sig-network-edge][OCPFeatureGate:IngressControllerLBSecurityGroupsAWS][Feature:Router][apigroup:operator.openshift.io] AWS NLB security groups set directly on the LoadBalancer service (unmanaged) preserves a security groups annotation and reconciles once the spec matches [Suite:openshift/conformance/parallel]"
```

### Run Only canary_node_placement.go Tests

The six specs gate themselves at runtime, so all can be listed on any cluster;
each skips unless the feature gate matches its half of the coverage:

```bash
./bin/cluster-ingress-operator-tests-ext run-test --max-concurrency=1 \
  -n "[sig-network-edge][Feature:Router][apigroup:operator.openshift.io] Canary node placement tolerations on clusters with the IngressCanaryNodePlacement feature gate enabled are applied to the canary daemonset, replaced when the list changes, and removed when spec.canary is cleared [Serial] [OCPFeatureGate:IngressCanaryNodePlacement] [Suite:openshift/conformance/serial]" \
  -n "[sig-network-edge][Feature:Router][apigroup:operator.openshift.io] Canary node placement tolerations on clusters with the IngressCanaryNodePlacement feature gate enabled are plumbed to the canary daemonset unmodified for boundary-case values [Serial] [OCPFeatureGate:IngressCanaryNodePlacement] [Suite:openshift/conformance/serial]" \
  -n "[sig-network-edge][Feature:Router][apigroup:operator.openshift.io] Canary node placement tolerations on clusters with the IngressCanaryNodePlacement feature gate enabled with empty or omitted key, operator, value, or effect are rejected by the API [Serial] [OCPFeatureGate:IngressCanaryNodePlacement] [Suite:openshift/conformance/serial]" \
  -n "[sig-network-edge][Feature:Router][apigroup:operator.openshift.io] Canary node placement tolerations on clusters with the IngressCanaryNodePlacement feature gate enabled with invalid values or malformed containers are rejected by the API [Serial] [OCPFeatureGate:IngressCanaryNodePlacement] [Suite:openshift/conformance/serial]" \
  -n "[sig-network-edge][Feature:Router][apigroup:operator.openshift.io] Canary node placement tolerations on clusters with the IngressCanaryNodePlacement feature gate enabled leave the ingress operator available and reconciling when the API rejects a write [Serial] [OCPFeatureGate:IngressCanaryNodePlacement] [Suite:openshift/conformance/serial]" \
  -n "[sig-network-edge][Feature:Router][apigroup:operator.openshift.io] Canary node placement tolerations on clusters with the IngressCanaryNodePlacement feature gate disabled leave the canary daemonset unchanged [Suite:openshift/conformance/parallel]"
```

### Run a Single Test

```bash
# Run a single test by its full name
./bin/cluster-ingress-operator-tests-ext run-test "[sig-network][OCPFeatureGate:GatewayAPI][Feature:Router][apigroup:gateway.networking.k8s.io] Verify Gateway API CRDs and ensure required CRDs should already be installed [Suite:openshift/conformance/parallel]"
```

### Running All Tests (Gateway API + Ingress Operator + LB Security Groups)

```bash
# Run all non-slow tests, including disruptive ones
./bin/cluster-ingress-operator-tests-ext run-suite ingress/all --max-concurrency=1

# Run all parallel tests (Gateway API + Ingress Operator + LB Security Groups)
./bin/cluster-ingress-operator-tests-ext run-suite ingress/parallel

# Run non-disruptive serial tests (Gateway API + Ingress Operator + LB Security Groups)
./bin/cluster-ingress-operator-tests-ext run-suite ingress/serial --max-concurrency=1

# Run disruptive Ingress Operator tests separately on a suitable cluster
./bin/cluster-ingress-operator-tests-ext run-suite ingress-operator/disruptive --max-concurrency=1

# Run all [Slow]-tagged tests (none currently)
./bin/cluster-ingress-operator-tests-ext run-suite ingress/slow
```

These combined suites are prefixed with `ingress/` because suite names must be
unique across every test extension in the payload, and `openshift-tests` already
declares internal suites such as `all`.

**Important**: The 4 managed LB Security Groups tests use a `g.Ordered` Ginkgo container. OTE re-execs each matched spec as a separate child process (see `pkg/ginkgo/parallel.go`), so each test runs its own `BeforeAll` and creates an independent IngressController. The tests are designed to work independently — each test waits for its LB to be provisioned before operating on it. Running all 5 tests concurrently creates 5 separate ICs and security groups (more resources than a single-process run), but each test is self-contained.

The Gateway API CRD tests are fully parallel-safe (all mutations use DryRun). The unmanaged LB Security Groups test creates its own IC via `BeforeEach` and is also parallel-safe.

The LB Security Groups tests carry the `[OCPFeatureGate:IngressControllerLBSecurityGroupsAWS]` tag and are automatically skipped on non-AWS platforms.

The Gateway API CRD tests carry the `[OCPFeatureGate:GatewayAPI]` tag and only run when the feature gate is enabled.

## Test Execution Time

- Single test: 1-5 minutes
- Gateway API suite: 2-5 minutes
- LB Security Groups suite: 10-15 minutes (NLB provisioning)
- QE ingress suite (`ingress-operator/all`, `--max-concurrency=1`): 40-70 minutes
- All 63 tests: 70-110 minutes

## Files

```text
tests-extension/
├── cmd/
│   ├── main.go                             # OTE entry point, suite definitions
│   └── environment_selectors.go            # Platform, topology, and capability gates
├── test/
│   ├── util.go                             # Shared fixtures, cleanup, and certificate helpers
│   ├── aws_util.go                         # AWS EC2 helper functions
│   ├── gatewayapi.go                       # 5 Gateway API CRD test implementations
│   ├── lb_security_groups.go               # 5 LB security groups test implementations
│   ├── canary_node_placement.go            # 6 canary node placement tolerations test implementations
│   ├── README.md                           # This file
│   └── qe/
│       ├── ingress_operator.go             # 14 ingress operator test implementations
│       ├── ingress.go                      # 13 Ingress-to-Route test implementations
│       ├── cloud_load_balancer.go          # 5 cloud load-balancer test implementations
│       ├── tls.go                          # 3 TLS security-profile test implementations
│       ├── tuning.go                       # 9 HAProxy tuningOptions test implementations
│       ├── gatewayapicontroller.go         # 3 Gateway API QE test implementations
│       └── README.md                       # Ingress QE test documentation
├── Makefile                                # Build targets
├── go.mod                                  # Dependencies
├── go.sum                                  # Dependency checksums
└── vendor/                                 # Vendored dependencies
```
