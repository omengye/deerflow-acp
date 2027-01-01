package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

type taskSendRecorder struct {
	actor harness.TaskActor
	items []harness.BackgroundSteeringRequest
}

func (s *taskSendRecorder) SteerBackgroundTask(_ context.Context, actor harness.TaskActor, req harness.BackgroundSteeringRequest) (harness.BackgroundSteeringRecord, error) {
	s.actor = actor
	s.items = append(s.items, req)
	return harness.BackgroundSteeringRecord{RequestID: req.RequestID, Status: "accepted"}, nil
}

func TestTaskSendControllerAndTargetAuthorization(t *testing.T) {
	withBackgroundToolsRun(t, func(ctx context.Context, req harness.RunRequest, runtime *hr.Service) {
		recorder := &taskSendRecorder{}
		const args = `{"taskId":"child","message":"adjust","expectedVersion":3}`
		build := func(r harness.RunRequest, steering harness.BackgroundSteeringController) *backgroundTool {
			t.Helper()
			list, err := newBackgroundTools(ctx, r, []byte(`{"version":1}`), "policy", &backgroundToolsBackend{}, runtime.AuthorizeTaskAccess, steering)
			if err != nil {
				t.Fatal(err)
			}
			sender, _ := backgroundToolsByName(t, list)["task_send"].(*backgroundTool)
			return sender
		}
		plan, readOnly := req, req
		plan.Session.Mode = "plan"
		readOnly.Session.ApprovalMode = harness.ApprovalReadOnly
		if build(req, nil) != nil || build(plan, recorder) != nil || build(readOnly, recorder) != nil {
			t.Fatal("task_send advertised to a session without steering capability")
		}
		sender := build(req, recorder)
		if sender == nil || sender.externalHost != nil {
			t.Fatal("native steering depends on external agents")
		}
		if _, err := sender.InvokableRun(context.Background(), args); !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatalf("missing actor: %v", err)
		}
		if _, err := sender.InvokableRun(ctx, args); !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatalf("missing call id: %v", err)
		}
		sender.authorizeTarget = func(context.Context, string) error { return harness.ErrNotFound }
		if _, err := invokeBackgroundTool(ctx, sender, "task_send", "call", args); !errors.Is(err, harness.ErrNotFound) || len(recorder.items) != 0 {
			t.Fatalf("unauthorized target reached controller: calls=%d err=%v", len(recorder.items), err)
		}
		sender.authorizeTarget = nil
		next := req
		next.RunID += "-next"
		for _, tool := range []*backgroundTool{sender, sender, build(next, recorder)} {
			if _, err := invokeBackgroundTool(ctx, tool, "task_send", "call", args); err != nil {
				t.Fatal(err)
			}
		}
		calls := recorder.items
		if len(calls) != 3 || recorder.actor.OwnerID != "tool-owner" || recorder.actor.SessionID != req.Session.ID ||
			calls[0].TaskID != "child" || calls[0].Text != "adjust" || calls[0].ExpectedVersion != 3 ||
			calls[0].RequestID == "" || calls[0].RequestID != calls[1].RequestID || calls[0].RequestID == calls[2].RequestID {
			t.Fatalf("steering identity: actor=%+v calls=%+v", recorder.actor, calls)
		}
	})
}

// Both turns use the SDK and model tool factory. Keep the worker's first
// request in flight until the parent's follow-up is durably accepted.
func TestSDKTaskSendReachesRunningNativeChild(t *testing.T) {
	runTaskSend(t, EngineEino)
}

func TestBuiltinEngineTaskSend(t *testing.T) {
	runTaskSend(t, EngineADK)
}

func runTaskSend(t *testing.T, engine string) {
	const correction = "New instruction: only inspect, never write"
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	started, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	var childCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream   bool
			Messages []struct{ Role, Content string }
			Tools    []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad fixture", 400)
			return
		}
		var child, canSend bool
		var lastUser, output string
		var adjustments int
		for _, m := range req.Messages {
			switch m.Role {
			case "user":
				lastUser, output = m.Content, ""
				child = child || strings.Contains(lastUser, "NATIVE_CHILD")
				if lastUser == correction {
					adjustments++
				}
			case "tool":
				output = m.Content
			}
		}
		for _, tool := range req.Tools {
			canSend = canSend || tool.Function.Name == "task_send"
		}
		if child {
			if canSend {
				t.Error("worker was given a foreground steering tool")
			}
			if childCalls.Add(1) == 1 {
				close(started)
				select {
				case <-resume:
				case <-r.Context().Done():
					return
				case <-ctx.Done():
					return
				}
				skillToolResponse(w, req.Stream, "write_file", `{"path":"obsolete.txt","content":"obsolete"}`, "")
				return
			}
			if adjustments != 1 {
				t.Errorf("child received %d copies of the correction", adjustments)
			}
			skillToolResponse(w, req.Stream, "", "", "adjusted result")
			return
		}
		switch {
		case output != "":
			if strings.HasPrefix(lastUser, "ADJUST ") {
				var rec harness.BackgroundSteeringRecord
				if json.Unmarshal([]byte(output), &rec) != nil || rec.Status != "accepted" || rec.Text != correction {
					t.Errorf("unexpected task_send receipt: %s", output)
				}
			}
			skillToolResponse(w, req.Stream, "", "", "parent done")
		case lastUser == "START":
			skillToolResponse(w, req.Stream, "background_agent", `{"instruction":"NATIVE_CHILD: work on a file"}`, "")
		case strings.HasPrefix(lastUser, "ADJUST "):
			if !canSend {
				t.Error("missing task_send without external agents")
			}
			args := fmt.Sprintf(`{"taskId":%q,"message":%q}`, strings.TrimPrefix(lastUser, "ADJUST "), correction)
			skillToolResponse(w, req.Stream, "task_send", args, "")
		default:
			t.Errorf("unexpected input: %s", lastUser)
			http.Error(w, "unexpected input", 400)
		}
	}))
	defer provider.Close()
	c, err := Open(ctx, Config{NewSessionEngine: engine, DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", BackgroundWorkers: 1, PermissionMode: harness.PermissionModeFullAccess})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	defer release()
	ws := t.TempDir()
	session, err := c.NewSession(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	run := func(input string) {
		t.Helper()
		result, err := c.Run(ctx, session.ID, []harness.Content{{Type: "text", Text: input}}, nil, nil)
		if err != nil || result.Execution == nil || result.Execution.Status != harness.ExecutionCompleted {
			t.Fatalf("%s: %+v err=%v", input, result, err)
		}
	}
	run("START")
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("child did not start")
	}
	tasks, err := c.BackgroundTasks(ctx, session.ID, "", 10)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks=%+v err=%v", tasks, err)
	}
	task := tasks[0]
	run("ADJUST " + task.ID)
	check := func(want string) {
		t.Helper()
		var n int
		err := c.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM harness_background_steering WHERE root_session_id=? AND task_id=? AND status=? AND text=?`, session.ID, task.ID, want, correction).Scan(&n)
		if err != nil || n != 1 {
			t.Fatalf("%s steering rows=%d err=%v", want, n, err)
		}
	}
	check("accepted")
	release()
	for task.Status == "pending" || task.Status == "running" {
		task, err = c.WaitBackgroundTask(ctx, session.ID, task.ID, task.Version)
		if err != nil {
			t.Fatal(err)
		}
	}
	if task.Status != "completed" || childCalls.Load() != 2 || !strings.Contains(string(task.Result), "adjusted result") {
		t.Fatalf("child calls=%d task=%+v", childCalls.Load(), task)
	}
	check("applied")
	if _, err := os.Stat(filepath.Join(ws, "obsolete.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("superseded write was not fenced: %v", err)
	}
}
