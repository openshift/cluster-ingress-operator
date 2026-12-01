// Command gatewayapi-conformance-features checks that every Gateway API
// feature is classified as either supported or unsupported.  This makes a
// Gateway API upgrade fail when it adds a feature that neither list mentions,
// instead of silently skipping that feature's conformance tests.
//
// The conformance script runs it from the root of the gateway-api checkout
// whose version matches the installed CRDs, using the absolute path to this
// file in the operator checkout.  It is also part of the operator module so
// "go test ./hack/gatewayapi-conformance-features" can unit test it.
//
//	go run /path/to/cluster-ingress-operator/hack/gatewayapi-conformance-features/main.go \
//	    --supported=Gateway,HTTPRoute,ReferenceGrant \
//	    --unsupported=UDPRoute
package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/gateway-api/pkg/features"
)

func main() {
	var supportedFlag, unsupportedFlag string
	flag.StringVar(&supportedFlag, "supported", "", "comma-separated list of supported feature names")
	flag.StringVar(&unsupportedFlag, "unsupported", "", "comma-separated list of unsupported feature names")
	flag.Parse()

	supported := parseList(supportedFlag)
	unsupported := parseList(unsupportedFlag)
	all := features.SetsToNamesSet(features.AllFeatures)

	missing, duplicated, unknown := classify(supported, unsupported, all)

	failed := false
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "features not classified as supported or unsupported:\n\t%s\n", strings.Join(sortedStrings(missing), "\n\t"))
		failed = true
	}
	if len(duplicated) > 0 {
		fmt.Fprintf(os.Stderr, "features classified as both supported and unsupported:\n\t%s\n", strings.Join(sortedStrings(duplicated), "\n\t"))
		failed = true
	}
	if len(unknown) > 0 {
		fmt.Fprintf(os.Stderr, "feature names not known to this gateway-api version:\n\t%s\n", strings.Join(unknown, "\n\t"))
		failed = true
	}
	if failed {
		os.Exit(1)
	}

	fmt.Printf("All %d Gateway API features are classified.\n", all.Len())
}

// classify returns the features that are unclassified, classified as both
// supported and unsupported, or named but unknown to this gateway-api version.
func classify(supported, unsupported, all sets.Set[features.FeatureName]) (missing, duplicated sets.Set[features.FeatureName], unknown []string) {
	missing = all.Difference(supported).Difference(unsupported)
	duplicated = supported.Intersection(unsupported)
	for _, name := range sets.List(supported.Difference(all)) {
		unknown = append(unknown, "supported:"+string(name))
	}
	for _, name := range sets.List(unsupported.Difference(all)) {
		unknown = append(unknown, "unsupported:"+string(name))
	}
	sort.Strings(unknown)
	return missing, duplicated, unknown
}

func parseList(csv string) sets.Set[features.FeatureName] {
	result := sets.New[features.FeatureName]()
	for _, name := range strings.Split(csv, ",") {
		if name = strings.TrimSpace(name); name != "" {
			result.Insert(features.FeatureName(name))
		}
	}
	return result
}

func sortedStrings(names sets.Set[features.FeatureName]) []string {
	sorted := sets.List(names)
	result := make([]string, len(sorted))
	for i := range sorted {
		result[i] = string(sorted[i])
	}
	return result
}
