package delivery

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestReadWhilePublishingDelivery(t *testing.T) {
	root := t.TempDir()
	r := New(root, "owner", "task", "agent")
	if err := r.persist(); err != nil {
		t.Fatal(err)
	}
	// BackgroundTask and TaskTree poll the same files the recorder replaces.
	done := make(chan struct{})
	var readers sync.WaitGroup
	for _, summary := range []bool{false, true} {
		readers.Go(func() {
			for {
				report, err := readReport(root, "owner", "task", summary)
				if err != nil || report == nil || report.Agent != "agent" {
					t.Errorf("incomplete delivery during publication: report=%+v err=%v", report, err)
					return
				}
				select {
				case <-done:
					return
				default:
				}
			}
		})
	}
	defer readers.Wait()
	defer close(done)
	for i := range 32 {
		r.report.LastActivity = strings.Repeat("x", i+1)
		if err := r.persist(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDeliveryUsesActualStartingFilesAndScope(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	cwd, state := t.TempDir(), t.TempDir()
	sub := filepath.Join(cwd, "工作 区")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(dir, name, s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitRun("init", "-q")
	write(sub, "tracked.txt", "original\n")
	write(sub, "untouched.txt", "original\n")
	write(cwd, "outside.txt", "outside\n")
	gitRun("add", ".")
	gitRun("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "baseline")
	write(sub, "tracked.txt", "before delegation\n")
	write(sub, "untouched.txt", "pre-existing dirty\n")
	write(sub, "delete.txt", "untracked before task\n")
	rec := New(state, "owner", "task", "agy")
	if err := rec.Begin(t.Context(), sub); err != nil {
		t.Fatal(err)
	}
	write(sub, "tracked.txt", "after delegation\n")
	write(sub, "new.txt", "new file\n")
	write(cwd, "outside.txt", "unrelated\n")
	if err := os.Remove(filepath.Join(sub, "delete.txt")); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{
		`{"sessionUpdate":"tool_call","toolCallId":"cmd","kind":"execute","title":"Run tests","status":"in_progress","rawInput":{"CommandLine":"go test ./..."}}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"cmd","status":"completed","rawOutput":{"exitCode":1}}`,
		`{"sessionUpdate":"agent_thought_chunk","content":{"text":"private thought"}}`,
		`{"sessionUpdate":"tool_call","toolCallId":"list","kind":"read","rawInput":["allowed variant"]}`,
	} {
		if err := rec.Update(t.Context(), json.RawMessage(event)); err != nil {
			t.Fatal(err)
		}
	}
	live, err := Summary(state, "owner", "task")
	if err != nil || live == nil || !strings.Contains(live.LastActivity, "Run tests") || live.Workspace != sub {
		t.Fatalf("live %#v: %v", live, err)
	}
	if err = rec.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	report, err := Read(state, "owner", "task")
	if err != nil || report == nil || len(report.Changes) != 3 || len(report.Tests) != 1 || report.Tests[0].ExitCode == nil || *report.Tests[0].ExitCode != 1 {
		t.Fatalf("report %#v, %v", report, err)
	}
	summary, err := Summary(state, "owner", "task")
	if err != nil || summary == nil || summary.ChangeCount == nil || *summary.ChangeCount != 3 || summary.TestOutcome == nil || *summary.TestOutcome != "failed" || len(summary.Changes)+len(summary.Tests) != 0 {
		t.Fatalf("compact task result %#v, %v", summary, err)
	}
	for _, f := range report.Changes {
		switch f.Path {
		case "tracked.txt":
			if !strings.Contains(f.Diff, "-before delegation") || !strings.Contains(f.Diff, "+after delegation") {
				t.Error(f)
			}
		case "new.txt":
			if f.Kind != "added" {
				t.Error(f)
			}
		case "delete.txt":
			if f.Kind != "deleted" {
				t.Error(f)
			}
		default:
			t.Fatalf("unexpected file %q", f.Path)
		}
	}
	other, err := Read(state, "another owner", "task")
	if err != nil || other != nil {
		t.Fatal("cross-owner delivery")
	}
	t.Run("selected ignored directory", func(t *testing.T) {
		write(cwd, ".gitignore", "/scratch/\n")
		scratch := filepath.Join(cwd, "scratch")
		if err := os.Mkdir(scratch, 0700); err != nil {
			t.Fatal(err)
		}
		r := New(state, "owner", "scratch-task", "agy")
		if err := r.Begin(t.Context(), scratch); err != nil {
			t.Fatal(err)
		}
		write(scratch, "result.txt", "written in scratch\n")
		if err := r.Finish(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(r.report.Changes) != 1 || r.report.Changes[0].Path != "result.txt" {
			t.Fatalf("missing change in selected directory: %+v", r.report)
		}
	})
}

func TestTestOutcomeRequiresSuccessfulExit(t *testing.T) {
	zero, nonzero := 0, 1
	pass := harness.ExternalTest{Status: "completed", ExitCode: &zero}
	for _, tc := range []struct {
		tests []harness.ExternalTest
		want  string
	}{
		{nil, ""},
		{[]harness.ExternalTest{pass, pass}, "passed"},
		{[]harness.ExternalTest{pass, {Status: "completed"}}, "unconfirmed"},
		{[]harness.ExternalTest{pass, {Status: "in_progress", ExitCode: &zero}}, "unconfirmed"},
		{[]harness.ExternalTest{{Status: "in_progress"}, {Status: "completed", ExitCode: &nonzero}}, "failed"},
		{[]harness.ExternalTest{{Status: "failed"}}, "failed"},
	} {
		if got := testOutcome(tc.tests); got != tc.want {
			t.Errorf("outcome(%v) = %q, want %q", tc.tests, got, tc.want)
		}
	}
}

func TestPlainFolderDeliveryAndTestClassification(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	rec := New(state, "owner", "task", "agy")
	if err := rec.Begin(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte("hello\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := rec.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(rec.report.Changes) != 1 || rec.report.Changes[0].Kind != "added" {
		t.Fatal(rec.report)
	}
	for _, command := range []string{"echo pytest", "git commit -m test", "cat go.test"} {
		if testCommand(command) {
			t.Fatalf("not a test invocation: %s", command)
		}
	}
	if testCommand("python -m unittest") == false {
		t.Fatal("missing unittest")
	}
}
