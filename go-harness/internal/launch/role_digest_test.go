package launch

import "testing"

func TestF02RoleModelHostPublicationDomains(t *testing.T) {
	makeSource := func(model, role string, enabled bool) ConfigSource {
		var v ConfigSource
		if err := v.computeDigests(map[string]any{"models": model, "subagents": map[string]any{"enabled": enabled, "custom_agents": role}}); err != nil {
			t.Fatal(err)
		}
		return v
	}
	base := makeSource("m", "r", true)
	for i, v := range []ConfigSource{makeSource("n", "r", true), makeSource("m", "x", true), makeSource("m", "r", false)} {
		for j, changed := range []bool{v.ModelDigest != base.ModelDigest, v.RoleCatalogDigest != base.RoleCatalogDigest, v.HostRestartDigest != base.HostRestartDigest} {
			if changed != (i == j) {
				t.Fatal(i, j)
			}
		}
	}
}
