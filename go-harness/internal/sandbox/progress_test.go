package sandbox

import (
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

func TestProgressPrefersLiveBuildAndKeepsLatestOutput(t *testing.T) {
	now := time.Now()
	build := &task{snapshot: harness.CommandSnapshot{Provider: harness.SandboxPowerShell, State: harness.CommandRunning, StartedAt: now}, stdout: newCapture(32), stderr: newCapture(32)}
	build.stderr.progressMask = secrets.NewStream()
	_, _ = build.stderr.Write([]byte("#< CLIXML\r\ncompiling"))
	b := &Backend{tasks: map[string]*task{"build": build}, lastProgress: &harness.TaskCommandProgress{State: harness.CommandCompleted, StartedAt: now.Add(time.Second)}}
	if p := b.Progress(); p.State != harness.CommandRunning || p.Tail != "compiling" || p.LastOutputAt == nil {
		t.Fatalf("background output: %+v", p)
	}
	_, _ = build.stderr.Write([]byte(strings.Repeat("x", 2048) + "\nlinking"))
	if p := b.Progress(); !strings.HasSuffix(p.Tail, "linking") || len(p.Tail) > 768 {
		t.Fatalf("bounded output tail: %+v", p)
	}
	build.snapshot.State = harness.CommandCompleted
	build.snapshot.FinishedAt = now.Add(2 * time.Second)
	build.stderr.finishProgress()
	if p := build.progress(); p.FinishedAt == nil || !p.FinishedAt.Equal(build.snapshot.FinishedAt) {
		t.Fatalf("completed command duration: %+v", p)
	}
}
