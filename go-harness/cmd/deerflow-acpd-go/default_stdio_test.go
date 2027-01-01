package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Each client closes stdin and waits for its command to exit. In direct
// mode the command launches the Bridge, which runs another copy of the Go
// image. Windows can keep that image mapped briefly after Cmd.Wait returns.
// Join all subtests first, then require the copied images to be removable
// before TempDir cleans up the rest of the directory.
func copyStdioFixture(t *testing.T, source, dir, name string) string {
	t.Helper()
	path := copyPortableBinary(t, source, dir, name)
	if runtime.GOOS == "windows" {
		t.Cleanup(func() {
			const (
				accessDenied     = syscall.Errno(5)  // ERROR_ACCESS_DENIED
				sharingViolation = syscall.Errno(32) // ERROR_SHARING_VIOLATION
			)
			deadline := time.Now().Add(10 * time.Second)
			for delay := 10 * time.Millisecond; ; delay = min(2*delay, 200*time.Millisecond) {
				err := os.Remove(path)
				if err == nil {
					return
				}
				locked := errors.Is(err, accessDenied) || errors.Is(err, sharingViolation)
				if !locked || time.Now().After(deadline) {
					t.Errorf("releasing stdio fixture after process exit: %v", err)
					return
				}
				time.Sleep(delay)
			}
		})
	}
	return path
}

func TestExistingRustBridgeRenamedStandaloneGoStdio(t *testing.T) {
	direct := os.Getenv("DEERFLOW_TEST_GO_STDIO")
	if testing.Short() || direct == "" {
		t.Skip("set DEERFLOW_TEST_GO_STDIO to the standalone Go executable")
	}
	dir := t.TempDir()
	program := copyStdioFixture(t, direct, dir, "deerflow-acp"+filepath.Ext(direct))
	t.Setenv("DEER_FLOW_CONFIG_PATH", "")
	t.Setenv("DEER_FLOW_PORTABLE_ROOT", "")
	t.Setenv("DEERFLOW_MODEL_API_KEY", "local-fixture")
	cmd := exec.Command(program, "--model", "stdio-fixture", "--data-dir", t.TempDir())
	cmd.Dir = dir
	client := launchStdioClient(t, cmd)
	raw := client.request(t, "initialize", map[string]any{"protocolVersion": 2})
	var init struct{ ProtocolVersion int }
	if err := json.Unmarshal(raw, &init); err != nil || init.ProtocolVersion != 1 {
		t.Fatalf("standalone negotiation: %s (%v)", raw, err)
	}
	client.close(t)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, program, "--protocol", "v2").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "requires the matching Bridge") {
		t.Fatalf("forced v2 without companion: %s (%v)", out, err)
	}
}

// Exercise the shipped direct command with its sibling Bridge and no daemon.
func TestExistingRustBridgeDirectStdioNegotiatesWithoutProtocolFlag(t *testing.T) {
	bridge, direct := os.Getenv("DEERFLOW_TEST_BRIDGE"), os.Getenv("DEERFLOW_TEST_GO_STDIO")
	if testing.Short() || bridge == "" || direct == "" {
		t.Skip("set DEERFLOW_TEST_BRIDGE and DEERFLOW_TEST_GO_STDIO to matching release binaries")
	}
	dir := t.TempDir()
	copyStdioFixture(t, bridge, dir, "deerflow-acp"+filepath.Ext(bridge))
	program := copyStdioFixture(t, direct, dir, "deerflow-acp-go"+filepath.Ext(direct))
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"id":"stdio","choices":[{"index":0,"delta":{"role":"assistant","content":"stdio test reply"},"finish_reason":null}]}`)
		fmt.Fprint(w, "\n")
		fmt.Fprintln(w, `data: {"id":"stdio","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprint(w, "\ndata: [DONE]\n\n")
	}))
	defer model.Close()
	t.Setenv("DEERFLOW_MODEL_API_KEY", "local-fixture")
	t.Setenv("DEER_FLOW_CONFIG_PATH", "")
	t.Setenv("DEER_FLOW_PORTABLE_ROOT", "")
	for _, version := range []int{2, 1} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			workspace := t.TempDir()
			cmd := exec.Command(program, "--model", "stdio-fixture", "--provider", "openai",
				"--base-url", model.URL+"/v1", "--data-dir", t.TempDir())
			cmd.Dir = workspace
			client := launchStdioClient(t, cmd)
			params := map[string]any{"protocolVersion": version}
			if version == 2 {
				params["info"] = map[string]string{"name": "test", "version": "1"}
				params["capabilities"] = map[string]any{}
			}
			var init struct {
				Version int `json:"protocolVersion"`
			}
			if err := json.Unmarshal(client.request(t, "initialize", params), &init); err != nil || init.Version != version {
				t.Fatalf("initialize: version %d, error %v", init.Version, err)
			}
			var session struct {
				ID string `json:"sessionId"`
			}
			if err := json.Unmarshal(client.request(t, "session/new", map[string]any{"cwd": workspace, "mcpServers": []any{}}), &session); err != nil || session.ID == "" {
				t.Fatalf("session/new: %+v, error %v", session, err)
			}
			result := client.request(t, "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []any{map[string]string{"type": "text", "text": "hello"}}})
			if version == 1 {
				var prompt struct {
					Reason string `json:"stopReason"`
				}
				if json.Unmarshal(result, &prompt) != nil || prompt.Reason != "end_turn" {
					t.Fatalf("unexpected v1 completion: %s", result)
				}
			} else {
				promptMessageID(t, result)
				client.waitState(t, session.ID, "running")
				if idle := client.waitState(t, session.ID, "idle"); idle["stopReason"] != "end_turn" {
					t.Fatalf("unexpected v2 completion: %v", idle)
				}
			}
			frames, err := json.Marshal(client.seen)
			if err != nil || !strings.Contains(string(frames), "stdio test reply") {
				t.Fatalf("missing streamed reply: %s, error %v", frames, err)
			}
			client.close(t)
		})
	}
}
