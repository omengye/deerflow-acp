package client

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/delivery"
)

// DEERFLOW_TEST_AGY=1 opts into two paid prompts using the locally signed-in
// CLI. Only a fresh temporary fixture is shared with the external service.
func TestLiveAgyTask(t *testing.T) {
	if os.Getenv("DEERFLOW_TEST_AGY") != "1" {
		t.Skip("set DEERFLOW_TEST_AGY=1 to exercise local Antigravity")
	}
	command, err := exec.LookPath("agy")
	if err != nil {
		t.Fatal(err)
	}
	root, cwd := t.TempDir(), t.TempDir()
	marker := "agy-" + rand.Text()
	if err := os.WriteFile(filepath.Join(cwd, "marker.txt"), []byte(marker), 0600); err != nil {
		t.Fatal(err)
	}
	const fixture = "require('node:test')('marker', () => { const fs = require('node:fs'); const marker=fs.readFileSync('marker.txt','utf8'); console.log(marker); fs.writeFileSync('test-ran.txt',marker) })"
	if err := os.WriteFile(filepath.Join(cwd, "fixture.test.cjs"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	config := map[string]harness.ACPAgentConfig{"agy": {
		Command: command, Args: []string{"acp", "--disable-telemetry"}, WorkspaceMode: "session", TimeoutSeconds: 90,
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	binding := TaskBinding{ParentSessionID: "smoke", TaskID: "read-marker"}
	var updates atomic.Int64
	for i, prompt := range []string{
		"Run exactly 'node --test fixture.test.cjs' in your current working directory. The test prints a marker. Reply with that exact marker. Do not access other directories or run other commands.",
		"Repeat the exact marker you reported in the previous turn. Answer from this conversation without using any tools.",
	} {
		binding.RequireExisting = i > 0
		invoke, err := ToolForContext(WithTaskBinding(ctx, binding), root, harness.Session{ID: "smoke", CWD: cwd}, config)
		if err != nil {
			t.Fatal(err)
		}
		taskID := fmt.Sprintf("physical-%d", i+1)
		recorder := delivery.New(root, binding.ParentSessionID, taskID, "agy")
		result, err := invoke.InvokableRun(WithCallbacks(ctx, Callbacks{
			WorkspaceReady: recorder.Begin,
			Update: func(ctx context.Context, raw json.RawMessage) error {
				updates.Add(1)
				return recorder.Update(ctx, raw)
			},
			Permission: func(_ context.Context, req PermissionRequest) (string, error) {
				var call struct{ RawInput map[string]json.RawMessage }
				if err := json.Unmarshal(req.ToolCall, &call); err != nil {
					return "", err
				}
				// Grant only the exact command for the synthetic fixture.
				for _, key := range []string{"command", "commandLine", "CommandLine", "command_line"} {
					var command string
					if json.Unmarshal(call.RawInput[key], &command) == nil && command == "node --test fixture.test.cjs" {
						for _, opt := range req.Options {
							if opt.Kind == "allow_once" {
								return opt.OptionID, nil
							}
						}
					}
				}
				return "", nil
			},
		}), fmt.Sprintf(`{"agent":"agy","prompt":%q}`, prompt))
		if finishErr := recorder.Finish(ctx); finishErr != nil {
			t.Fatal(finishErr)
		}
		if err != nil {
			t.Fatalf("turn %d failed: %v", i+1, err)
		}
		if !strings.Contains(result, marker) {
			data, _ := os.ReadFile(filepath.Join(cwd, "test-ran.txt"))
			t.Fatalf("turn %d did not return the fixture marker (response bytes=%d, command ran=%t)", i+1, len(result), string(data) == marker)
		}
		if i == 0 {
			report, err := delivery.Read(root, binding.ParentSessionID, taskID)
			if err != nil || report == nil || !report.Finished || len(report.Tests) != 1 || report.Tests[0].ExitCode == nil || *report.Tests[0].ExitCode != 0 || report.Tests[0].Command != "node --test fixture.test.cjs" {
				t.Fatalf("missing successful Node test in persisted agy delivery: %v", err)
			}
			found := false
			for _, change := range report.Changes {
				if change.Path == "test-ran.txt" && strings.Contains(change.Diff, marker) {
					found = true
				}
			}
			if !found {
				t.Fatal("the persisted delivery omitted the test-ran.txt diff")
			}
			t.Log("durable delivery contains node --test exit 0 and the created marker file diff")
		}
	}
	if updates.Load() == 0 {
		t.Fatal("no ACP progress observed")
	}
	evidence, err := os.ReadFile(filepath.Join(cwd, "test-ran.txt"))
	if err != nil || string(evidence) != marker {
		t.Fatal("the local fixture did not run in the delegated working directory")
	}
	t.Logf("agy completed both turns, including session/load, with %d updates", updates.Load())
}
