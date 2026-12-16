// Package delivery records bounded, public ACP tool activity and observed file
// changes for a physical background task. It never stores agent reasoning.
package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const maxReport = 512 << 10

// On Windows an open reader can prevent replacement, and opening a file
// during replacement can fail with a sharing violation. Readers do not
// have a Recorder, so coordinate file handles with the final rename here.
var reportFiles sync.RWMutex

type Recorder struct {
	// Changed runs after both the report and its compact activity have been published.
	Changed           func()
	mu                sync.Mutex
	root, owner, task string
	report            harness.ExternalDelivery
	baseline          *worktreeSnapshot
	tests             map[string]int
	titles            map[string]string
	begun             bool
}

func New(root, owner, task, agent string) *Recorder {
	return &Recorder{root: root, owner: owner, task: task, report: harness.ExternalDelivery{Agent: agent}, tests: make(map[string]int), titles: make(map[string]string)}
}

func reportPath(root, owner, task string) string {
	return filepath.Join(root, "acp-agent-sessions", fmt.Sprintf("%x", sha256.Sum256([]byte(owner))), "deliveries", fmt.Sprintf("%x.json", sha256.Sum256([]byte(task))))
}

func Read(root, owner, task string) (*harness.ExternalDelivery, error) {
	return readReport(root, owner, task, false)
}

func Summary(root, owner, task string) (*harness.ExternalDelivery, error) {
	return readReport(root, owner, task, true)
}

func readReport(root, owner, task string, summary bool) (*harness.ExternalDelivery, error) {
	if root == "" || owner == "" || task == "" {
		return nil, nil
	}
	path := reportPath(root, owner, task)
	if summary {
		path += ".activity"
	}
	raw, err := readReportFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > maxReport {
		return nil, errors.New("external delivery exceeds size limit")
	}
	var report harness.ExternalDelivery
	err = json.Unmarshal(raw, &report)
	return &report, err
}

func readReportFile(path string) ([]byte, error) {
	if runtime.GOOS == "windows" {
		reportFiles.RLock()
		defer reportFiles.RUnlock()
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxReport+1))
}

func (r *Recorder) persist() error {
	if r.root == "" || r.owner == "" || r.task == "" {
		return errors.New("missing external task binding")
	}
	path := reportPath(r.root, r.owner, r.task)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := writeReport(path, r.report); err != nil {
		return err
	}
	if err := writeReport(path+".activity", harness.ExternalDelivery{Agent: r.report.Agent, Workspace: r.report.Workspace, LastActivity: r.report.LastActivity, Finished: r.report.Finished, ChangeCount: r.report.ChangeCount, TestOutcome: r.report.TestOutcome}); err != nil {
		return err
	}
	if r.Changed != nil {
		r.Changed()
	}
	return nil
}

func writeReport(path string, report harness.ExternalDelivery) error {
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	if len(data) > maxReport {
		return errors.New("external delivery exceeds size limit")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".delivery-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err = errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		reportFiles.Lock()
		defer reportFiles.Unlock()
	}
	return os.Rename(f.Name(), path)
}

func (r *Recorder) Begin(ctx context.Context, workspace string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.report.Workspace = workspace
	r.baseline = captureBaseline(ctx, workspace)
	r.begun = true
	return r.persist()
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func testCommand(command string) bool {
	for _, s := range strings.FieldsFunc(strings.ToLower(command), func(c rune) bool { return c == '&' || c == '|' || c == ';' || c == '\n' }) {
		args := strings.Fields(s)
		for i, a := range args {
			exe := strings.TrimSuffix(filepath.Base(strings.Trim(a, "\"'")), ".exe")
			switch exe {
			case "pytest", "jest", "vitest", "ctest":
				return true
			case "go", "cargo", "dotnet", "mvn", "gradle", "gradlew", "npm", "pnpm", "yarn", "bun":
				if i+1 < len(args) && (args[i+1] == "test" || strings.HasPrefix(args[i+1], "test:")) {
					return true
				}
				if i+2 < len(args) && args[i+1] == "run" && (args[i+2] == "test" || strings.HasPrefix(args[i+2], "test:")) {
					return true
				}
			case "python", "python3":
				if i+2 < len(args) && args[i+1] == "-m" && (args[i+2] == "pytest" || args[i+2] == "unittest") {
					return true
				}
			case "node":
				if i+1 < len(args) && args[i+1] == "--test" {
					return true
				}
			}
			// Shell wrappers may prefix a command; do not classify text quoted
			// as arguments to echo, git commit etc. as test execution.
			if a != "&" && a != "env" && !strings.Contains(a, "=") {
				break
			}
		}
	}
	return false
}

func (r *Recorder) Update(_ context.Context, raw json.RawMessage) error {
	var u struct {
		Type                string `json:"sessionUpdate"`
		ID                  string `json:"toolCallId"`
		Title, Kind, Status string
		RawInput            json.RawMessage
		RawOutput           json.RawMessage
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		return err
	}
	if u.Type != "tool_call" && u.Type != "tool_call_update" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.begun || u.ID == "" {
		return nil
	}
	title := clip(strings.Join(strings.Fields(u.Title), " "), 300)
	if title != "" && len(r.titles) < 256 {
		r.titles[u.ID] = title
	}
	if title == "" {
		title = r.titles[u.ID]
	}
	changed := false
	if title != "" {
		activity := strings.TrimSpace(title + " " + clip(u.Status, 40))
		changed = r.report.LastActivity != activity
		r.report.LastActivity = activity
	}
	index, exists := r.tests[u.ID]
	if !exists && len(r.tests) < 32 && (u.Kind == "execute" || u.Kind == "") {
		var command string
		var input map[string]json.RawMessage
		_ = json.Unmarshal(u.RawInput, &input)
		for _, k := range []string{"command", "CommandLine", "commandLine", "command_line", "cmd"} {
			if json.Unmarshal(input[k], &command) == nil && command != "" {
				break
			}
		}
		if command == "" {
			command = title
		}
		if testCommand(command) {
			index = len(r.report.Tests)
			r.tests[u.ID] = index
			r.report.Tests = append(r.report.Tests, harness.ExternalTest{Command: clip(command, 1024)})
			exists, changed = true, true
		}
	}
	if exists {
		entry := &r.report.Tests[index]
		if u.Status != "" && entry.Status != u.Status {
			entry.Status = clip(u.Status, 48)
			changed = true
		}
		var output struct {
			ExitCode *int `json:"exitCode"`
			UnixCode *int `json:"exit_code"`
		}
		if json.Unmarshal(u.RawOutput, &output) == nil {
			if output.ExitCode == nil {
				output.ExitCode = output.UnixCode
			}
			if output.ExitCode != nil {
				entry.ExitCode = output.ExitCode
				changed = true
			}
		}
	}
	if !changed {
		return nil
	}
	return r.persist()
}

func (r *Recorder) Finish(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.begun {
		return nil
	}
	r.report.Changes, r.report.Note = changesSince(ctx, r.report.Workspace, r.baseline)
	r.report.Finished = true
	if r.report.Note == "" {
		count := len(r.report.Changes)
		r.report.ChangeCount = &count
	}
	outcome := testOutcome(r.report.Tests)
	r.report.TestOutcome = &outcome
	return r.persist()
}

func testOutcome(tests []harness.ExternalTest) string {
	if len(tests) == 0 {
		return ""
	}
	outcome := "passed"
	for _, test := range tests {
		if test.Status == "failed" || test.ExitCode != nil && *test.ExitCode != 0 {
			return "failed"
		}
		if test.Status != "completed" || test.ExitCode == nil {
			outcome = "unconfirmed"
		}
	}
	return outcome
}
