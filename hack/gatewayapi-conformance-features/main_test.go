package main

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/gateway-api/pkg/features"
)

func featureSet(names ...features.FeatureName) sets.Set[features.FeatureName] {
	return sets.New(names...)
}

func TestClassify(t *testing.T) {
	all := featureSet("Gateway", "HTTPRoute", "UDPRoute")
	for _, tc := range []struct {
		name           string
		supported      sets.Set[features.FeatureName]
		unsupported    sets.Set[features.FeatureName]
		wantMissing    sets.Set[features.FeatureName]
		wantDuplicated sets.Set[features.FeatureName]
		wantUnknown    []string
	}{
		{
			name:        "all classified",
			supported:   featureSet("Gateway", "HTTPRoute"),
			unsupported: featureSet("UDPRoute"),
		},
		{
			name:        "missing feature",
			supported:   featureSet("Gateway"),
			unsupported: featureSet("UDPRoute"),
			wantMissing: featureSet("HTTPRoute"),
		},
		{
			name:           "duplicated feature",
			supported:      featureSet("Gateway", "HTTPRoute"),
			unsupported:    featureSet("Gateway", "UDPRoute"),
			wantDuplicated: featureSet("Gateway"),
		},
		{
			name:        "unknown feature",
			supported:   featureSet("Gateway", "HTTPRoute", "NotAFeature"),
			unsupported: featureSet("UDPRoute"),
			wantUnknown: []string{"supported:NotAFeature"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			missing, duplicated, unknown := classify(tc.supported, tc.unsupported, all)
			if !missing.Equal(tc.wantMissing) {
				t.Errorf("missing = %v, want %v", sets.List(missing), sets.List(tc.wantMissing))
			}
			if !duplicated.Equal(tc.wantDuplicated) {
				t.Errorf("duplicated = %v, want %v", sets.List(duplicated), sets.List(tc.wantDuplicated))
			}
			if !slices.Equal(unknown, tc.wantUnknown) {
				t.Errorf("unknown = %v, want %v", unknown, tc.wantUnknown)
			}
		})
	}
}
