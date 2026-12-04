package main

import (
	"fmt"

	et "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
)

const (
	// clusterConfigAPIGroup serves dnses.config.openshift.io and
	// ingresscontrollers, the resources these tests build on.
	clusterConfigAPIGroup = "config.openshift.io"

	// hyperShiftTopology is the --topology value a HyperShift hosted cluster
	// reports, its control plane being external to the cluster under test.
	hyperShiftTopology = "External"
)

// hyperShiftUnsupported lists the specs that cannot run against a HyperShift
// guest cluster. Most carried the NonHyperShiftHOST token in
// openshift-tests-private and read the ingress operator or the router
// deployment, which on HyperShift live on the management cluster in the hosted
// control plane namespace. A conformance run holds a guest kubeconfig only, so
// those objects are unreachable; 75909 reported this as "no ingress-operator
// pod found". 75908 is excluded for the same reason: once it confirms HTTP/2 is
// enabled it reads the ingress-operator pod to collect its logs, and that pod
// lives on the management cluster. 51429, 51437, and 57370 carried the
// NonHyperShiftHOST token in openshift-tests-private for the same reason: they
// read the router pods and their HAProxy configurations. The TLS and
// destination-CA cases added later inspect custom or default router
// deployments and pods, so they require the same exclusion.
var hyperShiftUnsupported = []string{
	"OCP-22633",
	"OCP-25702",
	"OCP-43284",
	"OCP-50842",
	"OCP-51429",
	"OCP-51437",
	"OCP-51980",
	"OCP-57370",
	"OCP-63832",
	"OCP-40747",
	"OCP-41110",
	"OCP-43105",
	"OCP-43113",
	"OCP-50662",
	"OCP-50926",
	"OCP-52837",
	"OCP-53605",
	"OCP-55367",
	"OCP-64611",
	"OCP-72126",
	"OCP-75440",
	"OCP-75499",
	"OCP-75907",
	"OCP-75908",
	"OCP-75909",
	"OCP-86153",
	"OCP-88875",
	"OCP-81976",
	"OCP-86110",
	"OCP-88574",
}

// privateLBUnverified lists the specs whose internal LoadBalancerService does
// not converge on bare metal or vSphere.
//
// 75907 also creates a private LoadBalancer and is deliberately absent:
// OCPBUGS-132070 measured it at 100% on those platforms over 14 days, while
// 75909 timed out at ingress_operator.go:980 in all 24 runs. Excluding a spec
// that demonstrably passes would cost real coverage, so this list follows the
// measurements rather than the shared use of WithPrivateLB.
var privateLBUnverified = []string{
	"OCP-75909",
}

// internalRegistryRequired lists the specs that stand up the test web server,
// which is served from the integrated registry.
var internalRegistryRequired = []string{
	"OCP-22636",
	"OCP-22637",
	"OCP-33960",
	"OCP-41109",
	"OCP-51148",
	"OCP-51429",
	"OCP-51437",
	"OCP-57089",
	"OCP-60012",
	"OCP-60013",
	"OCP-85280",
	"OCP-85950",
	"OCP-50842",
	"OCP-51980",
	"OCP-81976",
}

// azureOnly lists the specs that exercise Azure load balancer behaviour.
// Selecting them on any other platform is a clean skip rather than a failure.
var azureOnly = []string{
	"OCP-57089",
	"OCP-72126",
}

// awsOnly lists the specs that exercise AWS load balancer behaviour.
// Selecting them on any other platform is a clean skip rather than a failure.
var awsOnly = []string{
	"OCP-52837",
	"OCP-75440",
	"OCP-75499",
}

// addEnvironmentSelectors restricts the environments in which the ported specs
// run. openshift-tests evaluates these CEL expressions when it lists the
// extension's tests, so an excluded spec is never scheduled and is reported as
// a clean skip rather than failing in setup.
//
// openshift-tests-private honoured tokens in the test name — NonHyperShiftHOST,
// ConnectedOnly — as skips. OTE does not parse test names, so those tokens were
// inert once the specs moved here and every spec ran on every lane
// (OCPBUGS-132070). The constraints are declared here instead, keyed on the
// OCP-<id> Ginkgo label so that rewording a title cannot drop one.
func addEnvironmentSelectors(specs et.ExtensionTestSpecs) {
	// Every ported spec reads dns.config/cluster, drives an IngressController,
	// or creates Ingresses. MicroShift serves none of those APIs, so without
	// this gate every ported spec fails during setup on the MicroShift job.
	//
	// Gate on the API group, not the platform. Excluding PlatformEquals("none")
	// looks like the obvious way to skip MicroShift and is wrong: origin derives
	// the platform from ClusterConfiguration.ProviderName, which it sets only
	// for vSphere, AWS, GCP, Azure and IBM Cloud, defaulting otherwise to
	// "skeleton" and reporting that as "none". Assisted bare metal and Azure
	// Stack therefore report "none" too, and excluding it would silently
	// disable these specs on supported platforms.
	//
	// openshift-tests passes --api-group only when it can discover cluster
	// state, which it cannot on MicroShift, so the group is absent there and
	// present on every real cluster.
	selectPorted(specs, "[OTP]").Include(et.APIGroupEnabled(clusterConfigAPIGroup))

	mustSelectLabels(specs, hyperShiftUnsupported, "hyperShiftUnsupported").
		Exclude(et.TopologyEquals(hyperShiftTopology)).
		AddLabel("[Skipped:HyperShift]")

	// 63832 swaps an application router between public and private and checks
	// the health checks that follow, which needs the load balancer to be
	// reachable from outside. This spec carried the ConnectedOnly token.
	mustSelectLabels(specs, []string{"OCP-63832"}, "disconnectedUnsupported").
		Exclude(et.ExternalConnectivityEquals("Disconnected")).
		AddLabel("[Skipped:Disconnected]")

	// The web server image is served by the integrated registry, so these
	// specs require the ImageRegistry capability specifically. It is not enough
	// to skip only clusters that advertise no optional capabilities at all: a
	// cluster can enable other capabilities without a registry, and these specs
	// would still be selected and try to pull the tools image from it. The
	// requirement is expressed as an exclusion rather than an inclusion because
	// Include ORs with the API-group gate above and would let these specs run
	// on a cluster that has a registry but not the config.openshift.io API
	// group.
	mustSelectLabels(specs, internalRegistryRequired, "internalRegistryRequired").
		Exclude("!" + et.OptionalCapabilityExists("ImageRegistry")).
		AddLabel("[Skipped:NoImageRegistry]")

	for _, platform := range []string{"baremetal", "vsphere"} {
		mustSelectLabels(specs, privateLBUnverified, "privateLBUnverified").
			Exclude(et.PlatformEquals(platform)).
			AddLabel(fmt.Sprintf("[Skipped:%s]", platform))
	}

	mustSelectLabels(specs, azureOnly, "azureOnly").
		Exclude("!(" + et.PlatformEquals("azure") + ")").
		AddLabel("[Skipped:NonAzurePlatform]")

	// OCP-72126 exercises Azure's IPv4 source-address limit using IPv4 /32
	// ranges. The limit is not expressed in IPv6 terms, so exclude IPv6 lanes.
	mustSelectLabels(specs, []string{"OCP-72126"}, "azureIPv4Only").
		Exclude(et.NetworkStackEquals("ipv6")).
		AddLabel("[Skipped:IPv6]")

	mustSelectLabels(specs, awsOnly, "awsOnly").
		Exclude("!(" + et.PlatformEquals("aws") + ")").
		AddLabel("[Skipped:NonAWSPlatform]")
}

// selectPorted returns the specs ported from openshift-tests-private.
func selectPorted(specs et.ExtensionTestSpecs, tag string) et.ExtensionTestSpecs {
	selected := specs.Select(et.NameContains(tag))
	if len(selected) == 0 {
		panic(fmt.Sprintf("no specs carry %s; the ported tests are not being selected", tag))
	}
	return selected
}

// mustSelectLabels selects specs by case label and fails the build-time
// registration if the list has drifted from the test file. Without this a
// renamed or deleted case silently loses its environment constraint and starts
// running where it cannot pass, which is the failure mode this whole file
// exists to prevent.
func mustSelectLabels(specs et.ExtensionTestSpecs, caseIDs []string, name string) et.ExtensionTestSpecs {
	selectFns := make([]et.SelectFunction, 0, len(caseIDs))
	for _, caseID := range caseIDs {
		selectFns = append(selectFns, et.HasLabel(caseID))
	}
	selected := specs.SelectAny(selectFns)
	if len(selected) != len(caseIDs) {
		panic(fmt.Sprintf("%s lists %d cases but matched %d specs; "+
			"it is out of sync with the tests in test/qe",
			name, len(caseIDs), len(selected)))
	}
	return selected
}
