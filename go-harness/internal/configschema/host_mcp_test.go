package configschema

import (
	"fmt"
	"testing"
)

func TestHostMCPRecipeServerCount(t *testing.T) {
	var servers []any
	for i := range 12 {
		servers = append(servers, map[string]any{
			"name": fmt.Sprintf("service-%d", i), "transport": "http", "url": "https://example.invalid/mcp",
		})
	}
	recipe := map[string]any{"id": "tools", "workspace": t.TempDir(), "servers": servers}
	doc := map[string]any{"mcp": map[string]any{"host_recipes": []any{recipe}}}
	got, err := HostMCPRecipes(doc)
	if err != nil || len(got) != 1 || len(got[0].Servers) != len(servers) {
		t.Fatalf("expected all servers in the recipe: %v", err)
	}
	recipe["servers"] = append(servers, servers[0])
	if _, err := HostMCPRecipes(doc); err == nil {
		t.Fatal("accepted duplicate server names")
	}
	recipe["servers"] = []any{}
	if _, err := HostMCPRecipes(doc); err == nil {
		t.Fatal("accepted an empty recipe")
	}
}
