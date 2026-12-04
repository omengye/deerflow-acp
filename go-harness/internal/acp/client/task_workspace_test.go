package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

func TestACPTaskSnapshotRemainsReadableAcrossReceipt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "task.json")
	if err := writeSessionState(path, []byte("prior")); err != nil {
		t.Fatal(err)
	}
	var readers sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				state, err := readSessionState(path)
				if err != nil || (string(state) != "prior" && string(state) != "terminal") {
					t.Errorf("invalid snapshot %q, err %v", state, err)
					return
				}
			}
		})
	}
	for range 10 {
		if err := writeSessionState(path, []byte("terminal")); err != nil {
			t.Error(err)
			break
		}
	}
	close(stop)
	readers.Wait()
	current, err := readSessionState(path)
	if err != nil || string(current) != "terminal" {
		t.Fatalf("current snapshot %q, err %v", current, err)
	}
}

func TestACPSharedBindingGateReleasesUnusedTaskKeys(t *testing.T) {
	key := filepath.Join(t.TempDir(), "binding")
	var inside atomic.Int32
	var workers sync.WaitGroup
	for range 16 {
		workers.Go(func() {
			for range 40 {
				unlock, err := lockInvocation(context.Background(), key)
				if err != nil {
					t.Error(err)
					return
				}
				if inside.Add(1) != 1 {
					t.Error("two owners entered one task binding")
				}
				inside.Add(-1)
				unlock()
			}
		})
	}
	workers.Wait()
	invocationLocks.Lock()
	defer invocationLocks.Unlock()
	if invocationLocks.entries[key] != nil {
		t.Fatal("ended ACP task kept an idle process-wide gate")
	}
}

func TestACPQueuedFollowupCanStopWhileConversationIsBusy(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	binding := TaskBinding{ParentSessionID: "owner", TaskID: "first"}
	stateFile, err := binding.statePath(root, "", "agy")
	if err != nil {
		t.Fatal(err)
	}
	release, err := lockInvocation(ctx, stateFile)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	delegate, err := ToolForContext(WithTaskBinding(ctx, binding), root, harness.Session{ID: "child"}, map[string]harness.ACPAgentConfig{"agy": {Command: program}})
	if err != nil {
		t.Fatal(err)
	}
	waiting, cancel := context.WithTimeout(ctx, time.Millisecond*100)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := delegate.InvokableRun(waiting, `{"agent":"agy","prompt":"queued"}`); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued follow-up could not stop independently")
	}
	if _, err := PendingTaskPrompt(root, binding, "agy"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestACPWorkspaceUsesActualSessionAndTaskBindings(t *testing.T) {
	if os.Getenv("DEERFLOW_ACP_HELPER") != "" {
		helperAgent()
		return
	}
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(t.TempDir(), "分支 project")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := session.NormalizeWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "calls")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := map[string]harness.ACPAgentConfig{"agy": {
		Command: exe, WorkspaceMode: "session", Args: []string{"-test.run=^TestACPWorkspaceUsesActualSessionAndTaskBindings$"},
		Env: map[string]string{"DEERFLOW_ACP_HELPER": "1", "DEERFLOW_ACP_CWD_LOG": log}, TimeoutSeconds: 10,
	}}
	call := func(task string, follow bool) error {
		binding := TaskBinding{ParentSessionID: "parent", TaskID: task, RequireExisting: follow}
		tool, err := ToolForContext(WithTaskBinding(ctx, binding), root, harness.Session{ID: "child-" + task, CWD: dir}, config)
		if err != nil {
			return err
		}
		ctx := WithCallbacks(ctx, Callbacks{WorkspaceReady: func(_ context.Context, cwd string) error {
			if !session.SameWorkspace(dir, cwd) {
				return fmt.Errorf("wrong workspace %q", cwd)
			}
			return nil
		}})
		_, err = tool.InvokableRun(ctx, `{"agent":"agy","prompt":"read the marker"}`)
		return err
	}
	for _, tc := range []struct {
		id     string
		follow bool
	}{{"one", false}, {"two", false}, {"one", true}} {
		if err := call(tc.id, tc.follow); err != nil {
			t.Fatal(err)
		}
	}
	if err := call("missing", true); err == nil {
		t.Fatal("follow-up silently created another remote conversation")
	}
	lines, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(strings.TrimSpace(string(lines)), "\n") {
		var observed struct{ Method, CWD string }
		if err := json.Unmarshal([]byte(line), &observed); err != nil {
			t.Fatal(err)
		}
		expected := []string{"session/new", "session/new", "session/load"}
		if i >= len(expected) || observed.Method != expected[i] || !session.SameWorkspace(dir, observed.CWD) {
			t.Fatalf("wrong ACP calls: %s", lines)
		}
	}
	if strings.Count(string(lines), "\n") != 3 {
		t.Fatalf("missing calls: %s", lines)
	}
	if err := CleanupSession(root, "parent"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatalf("user workspace was removed during session cleanup: %v", err)
	}
	if err := call("fresh", false); err == nil || !strings.Contains(err.Error(), filepath.Base(dir)) {
		t.Fatalf("disappeared session workspace: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing workspace silently recreated")
	}
}

func TestACPRepositoryLocalWorktreeSeparatesHostProfiles(t *testing.T) {
	parent, name := "owner", "task"
	common := t.TempDir()
	first, second := t.TempDir(), t.TempDir()
	key := func(state string) string {
		base := filepath.Join(state, gitTaskTrees, parent, name)
		anchor, checkout := gitCheckoutPath(state, base, gitBinding{RepoLocal: true, CommonDir: common})
		if anchor != common || filepath.Dir(checkout) != common {
			t.Fatalf("unexpected checkout anchor %q, path %q", anchor, checkout)
		}
		return checkout
	}
	if key(first) == key(second) || key(first) != key(first) {
		t.Fatal("repository-local checkout identity must be stable and unique to its host")
	}
}

func TestACPTaskGitWorktreeIsolationAndCleanup(t *testing.T) {
	ctx := context.Background()
	root, repo := t.TempDir(), t.TempDir()
	// A portable install plus its bound state directory can easily occupy
	// most of the legacy Windows path limit before adding any checkout ID.
	for len(root) < 216 {
		root = filepath.Join(root, "long-state-directory")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Git creates read-only objects. The Windows test sandbox needs their
		// write bit restored before testing.T removes its temporary repository.
		_ = filepath.WalkDir(repo, func(path string, entry os.DirEntry, err error) error {
			if err == nil && !entry.IsDir() {
				_ = os.Chmod(path, 0600)
			}
			return nil
		})
	})
	repo, err := session.NormalizeWorkspace(repo)
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		if _, err := runGit(ctx, repo, args...); err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
	}
	git("init", "--quiet")
	folder := filepath.Join(repo, "子目录")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(folder, "sample.txt")
	if err := os.WriteFile(file, []byte("baseline"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("-c", "user.name=ACP test", "-c", "user.email=acp@example.test", "commit", "--quiet", "-m", "base")
	if err := os.WriteFile(file, []byte("parent dirty bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	task := func(id string, resume bool) string {
		t.Helper()
		binding := TaskBinding{ParentSessionID: "owner", TaskID: id, Worktree: true}
		path, err := binding.workspace(ctx, root, harness.Session{ID: "child", CWD: folder}, "agy", "session", resume)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	read := func(path string) string {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	first, second := task("first", false), task("second", false)
	if first == second || filepath.Base(first) != filepath.Base(folder) || read(filepath.Join(first, "sample.txt")) != "baseline" {
		t.Fatal("independent detached checkouts did not use committed project subdirectory")
	}
	if err := os.WriteFile(filepath.Join(first, "sample.txt"), []byte("agent edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if path := task("first", true); !session.SameWorkspace(first, path) || read(filepath.Join(path, "sample.txt")) != "agent edit" {
		t.Fatal("follow-up lost worktree changes")
	}
	if err := CleanupSession(root, "owner"); err != nil {
		t.Fatal(err)
	}
	if read(filepath.Join(first, "sample.txt")) != "agent edit" || read(file) != "parent dirty bytes" {
		t.Fatal("cleanup removed edits")
	}
	if _, err := os.Stat(second); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("idle clean checkout survived cleanup: %v", err)
	}
	if _, err := (TaskBinding{ParentSessionID: "owner", TaskID: "other", Worktree: true}).gitWorkspace(ctx, root, t.TempDir(), "agy", false); err == nil {
		t.Fatal("created worktree outside a Git repository")
	}
}
