package runtime

import "testing"

func TestContinuationPoliciesKeepHashesSupersededByModelReloads(t *testing.T) {
	s := &Service{}
	s.SetContinuationPolicies("startup", map[int]string{1: "legacy-startup", 3: "startup"})
	s.SetContinuationPolicies("reload-1", map[int]string{1: "legacy-reload-1", 3: "reload-1"})
	s.SetContinuationPolicies("reload-2", map[int]string{1: "legacy-reload-2", 3: "reload-2"})

	for _, tc := range []struct {
		version int
		policy  string
		want    bool
	}{
		{3, "reload-2", true},
		{3, "reload-1", true},
		{3, "startup", true},
		{1, "legacy-startup", true},
		{1, "legacy-reload-2", true},
		// A hash superseded for one version is not valid for another.
		{1, "startup", false},
		{3, "legacy-startup", false},
		{3, "never-current", false},
		{3, "", false},
	} {
		spec := BackgroundExecutionSpec{Version: tc.version, HostPolicy: tc.policy}
		if got := s.continuationPolicyMatches(spec); got != tc.want {
			t.Errorf("version %d policy %q: got %v want %v", tc.version, tc.policy, got, tc.want)
		}
	}
}
