package provider

import (
	"crypto/sha256"
	"testing"

	"google.golang.org/genai"
)

func TestProviderMatchesOnlyBoundSecretSealing(t *testing.T) {
	const raw = `{"action":"set","name":"KEY","value":"fixture"}`
	const sealed = `{"action":"set","name":"KEY","value_sealed":"opaque"}`
	call := &genai.FunctionCall{ID: "id", Name: "secret_manage", Args: map[string]any{"name": "KEY", "action": "set", "value_sealed": "opaque"}}
	a := &attempt{}
	if a.matches(call, call.ID, call.Name, raw) {
		t.Fatal("accepted unbound transformation")
	}
	a.sealed = func(id string, before, after [32]byte) bool {
		return id == "id" && before == sha256.Sum256([]byte(raw)) && after == sha256.Sum256([]byte(sealed))
	}
	if !a.matches(call, call.ID, call.Name, raw) {
		t.Fatal("rejected validated sealing")
	}
	for _, changed := range []string{
		`{"action":"set","name":"KEY","value":"different"}`,
		`{"action":"set","name":"KEY","value":"other","value":"fixture"}`,
		`{"action":"set","name":"OTHER","value":"fixture"}`,
	} {
		if a.matches(call, call.ID, call.Name, changed) {
			t.Fatal("unverified provider input admitted")
		}
	}
	call.Args["value_sealed"] = "different"
	if a.matches(call, call.ID, call.Name, raw) {
		t.Fatal("sealed event changed")
	}
	call.Args["value_sealed"] = "opaque"
	call.Name = "write_file"
	if a.matches(call, call.ID, call.Name, raw) {
		t.Fatal("secret exception applied to another tool")
	}
}
