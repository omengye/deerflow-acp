package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/sandbox"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

type commandBackendFixture struct {
	starts, releases int
	snapshot         harness.CommandSnapshot
	wait             func(context.Context, string) (harness.CommandSnapshot, error)
	cancel           func(context.Context, string) (harness.CommandSnapshot, error)
	releaseError     error
}

func (b *commandBackendFixture) Start(context.Context, harness.CommandRequest) (harness.CommandSnapshot, error) {
	b.starts++
	return harness.CommandSnapshot{ID: "owned-command"}, nil
}
func (b *commandBackendFixture) Poll(context.Context, string) (harness.CommandSnapshot, error) {
	return b.snapshot, nil
}
func (b *commandBackendFixture) Wait(ctx context.Context, id string) (harness.CommandSnapshot, error) {
	if b.wait != nil {
		return b.wait(ctx, id)
	}
	return b.snapshot, nil
}
func (b *commandBackendFixture) Cancel(ctx context.Context, id string) (harness.CommandSnapshot, error) {
	if b.cancel != nil {
		return b.cancel(ctx, id)
	}
	return b.snapshot, nil
}
func (b *commandBackendFixture) Release(context.Context, string) error {
	b.releases++
	return b.releaseError
}
func (*commandBackendFixture) Close() error { return nil }

func TestCommandTerminalResultsAndUncertainRetention(t *testing.T) {
	for _, test := range []struct {
		name                     string
		state                    harness.CommandState
		exit                     int
		confirmed, fail, release bool
	}{
		{"success", harness.CommandCompleted, 0, true, false, true},
		{"nonzero", harness.CommandFailed, 7, true, true, true},
		{"inconsistent exit", harness.CommandCompleted, 9, true, true, true},
		{"timeout", harness.CommandTimedOut, 0, true, true, true},
		{"cancelled", harness.CommandCancelled, 0, true, true, true},
		{"uncertain", harness.CommandUncertain, 0, false, true, false},
		{"inconsistent uncertain", harness.CommandUncertain, 0, true, true, false},
		{"not joined", harness.CommandRunning, 0, true, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := &commandBackendFixture{snapshot: harness.CommandSnapshot{ID: "owned-command", State: test.state, ExitCode: &test.exit, TerminationConfirmed: test.confirmed, Stdout: harness.CommandOutput{Text: "partial output"}}}
			command, err := CommandTool(backend, harness.SandboxLocal)
			if err != nil {
				t.Fatal(err)
			}
			output, err := command.InvokableRun(context.Background(), `{"executable":"/allowed"}`)
			if (err != nil) != test.fail {
				t.Fatalf("error=%v", err)
			}
			var failed *harness.ToolExecutionFailedError
			wantFailed := test.name == "nonzero" || test.name == "inconsistent exit" || test.name == "timeout"
			if errors.As(err, &failed) != wantFailed {
				t.Fatalf("terminal failure certificate=%v want=%v: %v", failed, wantFailed, err)
			}
			if !test.release && !errors.Is(err, harness.ErrCommandUncertain) {
				t.Fatalf("missing uncertain error: %v", err)
			}
			if err != nil {
				var receipt interface{ ToolResult() string }
				if !errors.As(err, &receipt) || receipt.ToolResult() != output {
					t.Fatal("error did not carry the process receipt through Eino")
				}
			}
			var got harness.CommandSnapshot
			if err := json.Unmarshal([]byte(output), &got); err != nil {
				t.Fatal(err)
			}
			if got.State != test.state || got.ExitCode == nil || *got.ExitCode != test.exit || got.Stdout.Text != "partial output" {
				t.Fatalf("lost command result: %+v", got)
			}
			if (backend.releases == 1) != test.release {
				t.Fatalf("releases=%d", backend.releases)
			}
		})
	}
}

func TestCommandRejectsAmbiguousFieldsBeforeApprovalAndDispatch(t *testing.T) {
	backend := &commandBackendFixture{}
	bash, err := BashTool(backend, harness.SandboxPowerShell)
	if err != nil {
		t.Fatal(err)
	}
	execute, err := CommandTool(backend, harness.SandboxPowerShell)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		command tool.InvokableTool
		raw     string
	}{
		{bash, `{"command":"first","Command":"private-second"}`},
		{bash, `{"Command":"private-second"}`},
		{bash, `{"command":"first","command":"private-second"}`},
		{bash, `{"command":"first","\u0063ommand":"private-second"}`},
		{bash, `{"command":"first","\u0043ommand":"private-second"}`},
		{execute, `{"script":"first","SCRIPT":"private-second"}`},
		{execute, `{"script":"first","\u017fcript":"private-second"}`},
		{execute, `{"script":"first","script":"private-second"}`},
	} {
		var invalid *harness.ToolArgumentError
		if prepared, err := tc.command.(harness.ToolArgumentPreparer).PrepareToolArguments(t.Context(), tc.raw); prepared != "" || !errors.As(err, &invalid) || strings.Contains(err.Error(), "private-second") {
			t.Errorf("unexpected preparation: %q %v", prepared, err)
		}
		if _, err := tc.command.InvokableRun(t.Context(), tc.raw); !errors.As(err, &invalid) || strings.Contains(err.Error(), "private-second") {
			t.Errorf("unexpected dispatch: %v", err)
		}
	}
	if backend.starts != 0 {
		t.Fatalf("started %d commands", backend.starts)
	}
}

func TestCommandCancellationJoinsBeforeReturning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting, cancelling, joined := make(chan struct{}), make(chan struct{}), make(chan struct{})
	backend := &commandBackendFixture{}
	backend.wait = func(ctx context.Context, id string) (harness.CommandSnapshot, error) {
		close(waiting)
		<-ctx.Done()
		return harness.CommandSnapshot{ID: id}, ctx.Err()
	}
	backend.cancel = func(ctx context.Context, id string) (harness.CommandSnapshot, error) {
		if err := ctx.Err(); err != nil {
			t.Error("cleanup inherited cancelled context")
		}
		close(cancelling)
		<-joined
		return harness.CommandSnapshot{ID: id, State: harness.CommandCancelled, TerminationConfirmed: true}, nil
	}
	command, err := CommandTool(backend, harness.SandboxLocal)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := command.InvokableRun(ctx, `{"executable":"/allowed"}`); done <- err }()
	select {
	case <-waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("command did not wait")
	}
	cancel()
	select {
	case <-cancelling:
	case <-time.After(3 * time.Second):
		t.Fatal("command did not cancel")
	}
	select {
	case <-done:
		t.Fatal("returned before joining owned command")
	default:
	}
	close(joined)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error=%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("command did not finish cleanup")
	}
	if backend.releases != 1 {
		t.Fatal("confirmed command was not released")
	}
}

func TestCommandRejectsMalformedInputBeforeStarting(t *testing.T) {
	backend := &commandBackendFixture{}
	command, err := CommandTool(backend, harness.SandboxLocal)
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{`null`, `[]`, `{"unknown":true}`, `{"executable":"/allowed"} {}`, `{"executable":"/allowed"} trailing`, `{"timeout_seconds":-1}`, `{"timeout_seconds":9223372036854775807}`} {
		_, err := command.InvokableRun(context.Background(), input)
		var rejected *harness.ToolNotExecutedError
		if !errors.As(err, &rejected) {
			t.Fatalf("missing pre-execution evidence for %q: %v", input, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := command.InvokableRun(ctx, `{"executable":"/allowed"}`); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled call=%v", err)
	}
	if backend.starts != 0 {
		t.Fatalf("started %d malformed calls", backend.starts)
	}
}

func TestCommandPreflightRejectsBeforeCredentialUse(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	backend, err := sandbox.New(t.Context(), harness.SandboxConfig{Enabled: true, Provider: harness.SandboxLocal, AllowedExecutables: []string{exe}, Limits: harness.CommandLimits{Timeout: 5 * time.Second}}, testutil.CanonicalTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := backend.Close(); err != nil {
			t.Error(err)
		}
	})
	vault := toolTestVault(t)
	for _, tc := range []struct {
		name    string
		build   func(harness.CommandBackend, harness.SandboxProvider, ...CommandOption) (tool.InvokableTool, error)
		args    string
		message string
	}{
		{"unknown execute field", CommandTool, `{"script":"fixture","description":"private-input"}`, "description"},
		{"unknown bash field", BashTool, `{"command":"fixture","private-input":true}`, "fields and types"},
		{"malformed origin", CommandTool, `{"script":"fixture","credential":{"key_env":"TEST_AUTH","service":"private-input"}}`, "service origin"},
		{"execute timeout", CommandTool, `{"script":"fixture","timeout_seconds":6,"credential":{"key_env":"TEST_AUTH","service":"ssh://host.test"}}`, "timeout exceeds"},
		{"bash timeout", BashTool, `{"command":"fixture","timeout":6,"credential":{"key_env":"TEST_AUTH","service":"ssh://host.test"}}`, "timeout exceeds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command, err := tc.build(backend, harness.SandboxLocal, WithSecretVault(vault))
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := command.(harness.ToolArgumentPreparer).PrepareToolArguments(t.Context(), tc.args)
			var invalid *harness.ToolArgumentError
			if prepared != "" || !errors.As(err, &invalid) || !strings.Contains(invalid.Message, tc.message) || strings.Contains(invalid.Message, "private-input") {
				t.Fatalf("preflight = %q, %v", prepared, err)
			}
		})
	}
	command, err := CommandTool(backend, harness.SandboxLocal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := command.InvokableRun(t.Context(), `{"script":"fixture"}`); !errors.Is(err, harness.ErrPermissionDenied) {
		t.Fatalf("direct invocation lost the host policy denial: %v", err)
	}
}

func TestPowerShellCommandSchemaRequiresScript(t *testing.T) {
	command, err := CommandTool(&commandBackendFixture{}, harness.SandboxPowerShell)
	if err != nil {
		t.Fatal(err)
	}
	info, err := command.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	schema, err := info.ParamsOneOf.ToJSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"script"`) || strings.Contains(string(encoded), `"executable"`) || strings.Contains(string(encoded), `"args"`) || !strings.Contains(info.Desc, "PowerShell script") {
		t.Fatalf("misleading PowerShell contract: %s %s", info.Desc, encoded)
	}
}

func TestCommandCleanupFailureRemainsVisible(t *testing.T) {
	failure := errors.New("release failed")
	backend := &commandBackendFixture{snapshot: harness.CommandSnapshot{ID: "owned-command", State: harness.CommandCompleted, TerminationConfirmed: true}, releaseError: failure}
	command, err := CommandTool(backend, harness.SandboxLocal)
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.InvokableRun(context.Background(), `{"executable":"/allowed"}`)
	if !errors.Is(err, failure) || !strings.Contains(output, "owned-command") {
		t.Fatalf("output=%q error=%v", output, err)
	}
}

func TestCommandFailedExitDoesNotHideCleanupFailure(t *testing.T) {
	exit := 7
	failure := errors.New("release failed")
	backend := &commandBackendFixture{snapshot: harness.CommandSnapshot{ID: "owned-command", State: harness.CommandFailed, ExitCode: &exit, TerminationConfirmed: true}, releaseError: failure}
	command, err := CommandTool(backend, harness.SandboxLocal)
	if err != nil {
		t.Fatal(err)
	}
	_, err = command.InvokableRun(context.Background(), `{"executable":"/allowed"}`)
	var failed *harness.ToolExecutionFailedError
	if !errors.Is(err, failure) || errors.As(err, &failed) {
		t.Fatalf("cleanup error incorrectly classified as command failure: %v", err)
	}
}

func TestCommandSpawnCertificateDoesNotHideWaitOrCleanupFailure(t *testing.T) {
	for _, kind := range []string{"spawn", "wait", "release", "unknown_nil_exit"} {
		t.Run(kind, func(t *testing.T) {
			backend := &commandBackendFixture{snapshot: harness.CommandSnapshot{ID: "owned-command", State: harness.CommandFailed, TerminationConfirmed: true, NotExecuted: kind != "unknown_nil_exit", Error: "spawn rejected"}}
			failure := errors.New("transport or cleanup failed")
			if kind == "wait" {
				backend.wait = func(context.Context, string) (harness.CommandSnapshot, error) { return backend.snapshot, failure }
			}
			if kind == "release" {
				backend.releaseError = failure
			}
			command, err := CommandTool(backend, harness.SandboxLocal)
			if err != nil {
				t.Fatal(err)
			}
			_, err = command.InvokableRun(context.Background(), `{"executable":"/allowed"}`)
			var rejected *harness.ToolNotExecutedError
			if err == nil || errors.As(err, &rejected) != (kind == "spawn") {
				t.Fatalf("unsafe pre-execution classification: %v", err)
			}
			if (kind == "wait" || kind == "release") && !errors.Is(err, failure) {
				t.Fatalf("lost failure: %v", err)
			}
		})
	}
}
