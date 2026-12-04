package client

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/network"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
)

var agentName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type callbackKey struct{}

// WithCallbacks scopes external updates and reverse permission decisions to
// the active Eino tool call. No callback or decision is retained by the tool.
func WithCallbacks(ctx context.Context, callbacks Callbacks) context.Context {
	return context.WithValue(ctx, callbackKey{}, callbacks)
}

func CallbacksFromContext(ctx context.Context) (Callbacks, bool) {
	callbacks, ok := ctx.Value(callbackKey{}).(Callbacks)
	return callbacks, ok
}

type invokeInput struct {
	Agent  string `json:"agent" jsonschema:"description=Name of a configured external ACP agent"`
	Prompt string `json:"prompt" jsonschema:"description=Task to delegate to the selected agent"`
}

type invokeTool struct {
	toolidentity.Native
	info    *schema.ToolInfo
	root    string
	parent  harness.Session
	agents  map[string]harness.ACPAgentConfig
	binding TaskBinding
	network harness.NetworkConfig
}

type invocationGate struct {
	held  chan struct{}
	users int // owners plus waiters, guarded by invocationLocks
}

var invocationLocks = struct {
	sync.Mutex
	entries map[string]*invocationGate
}{entries: make(map[string]*invocationGate)}

func lockInvocation(ctx context.Context, path string) (func(), error) {
	invocationLocks.Lock()
	gate := invocationLocks.entries[path]
	if gate == nil {
		gate = &invocationGate{held: make(chan struct{}, 1)}
		invocationLocks.entries[path] = gate
	}
	gate.users++
	invocationLocks.Unlock()
	drop := func() {
		invocationLocks.Lock()
		gate.users--
		if gate.users == 0 {
			delete(invocationLocks.entries, path)
		}
		invocationLocks.Unlock()
	}
	select {
	case gate.held <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-gate.held
			drop()
			return nil, err
		}
		return func() { <-gate.held; drop() }, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}

// Tool exposes only host configured agent names. A nonempty map is an explicit
// opt-in; the caller omits this tool entirely in read-only/plan sessions.
func Tool(root string, parent harness.Session, agents map[string]harness.ACPAgentConfig) (tool.InvokableTool, error) {
	return ToolForContext(context.Background(), root, parent, agents)
}

// ToolForContext retains the binding selected by the trusted task host even
// when the model invokes the tool in a fresh execution context.
func ToolForContext(ctx context.Context, root string, parent harness.Session, agents map[string]harness.ACPAgentConfig, policies ...harness.NetworkConfig) (tool.InvokableTool, error) {
	if !filepath.IsAbs(root) || parent.ID == "" || len(agents) == 0 || len(agents) > 16 {
		return nil, errors.New("external ACP tool requires an absolute state root, parent session and 1..16 agents")
	}
	copyAgents := make(map[string]harness.ACPAgentConfig, len(agents))
	for name, config := range agents {
		switch config.WorkspaceMode {
		case "", "isolated", "session":
		default:
			return nil, fmt.Errorf("invalid workspace_mode %q for external ACP agent %q", config.WorkspaceMode, name)
		}
		if !agentName.MatchString(name) || config.Timeout < 0 || config.TimeoutSeconds < 0 || config.TimeoutSeconds > harness.MaxExecutionTimeoutSeconds || len(config.Description) > 512 {
			return nil, fmt.Errorf("invalid external ACP agent %q", name)
		}
		if !filepath.IsAbs(config.Command) {
			return nil, fmt.Errorf("external ACP agent %q command must be absolute", name)
		}
		info, err := os.Stat(config.Command)
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("external ACP agent %q command is unavailable", name)
		}
		for key, value := range config.Env {
			if !environmentName.MatchString(key) || strings.ContainsRune(value, 0) {
				return nil, fmt.Errorf("external ACP agent %q has invalid environment", name)
			}
		}
		config.Args = append([]string(nil), config.Args...)
		config.Env = cloneEnv(config.Env)
		copyAgents[name] = config
	}
	names := make([]string, 0, len(copyAgents))
	for name := range copyAgents {
		names = append(names, name)
	}
	sort.Strings(names)
	description := "Delegate a task to an explicitly configured external ACP agent. Available agents: "
	for i, name := range names {
		if i > 0 {
			description += "; "
		}
		description += name
		if note := strings.TrimSpace(copyAgents[name].Description); note != "" {
			description += " (" + strings.ReplaceAll(note, "\n", " ") + ")"
		}
	}
	description += ". The host selects its working directory. The agent may request additional permission."
	info, err := utils.GoStruct2ToolInfo[invokeInput]("invoke_acp_agent", description)
	if err != nil {
		return nil, err
	}
	binding, _ := taskBindingFrom(ctx)
	var policy harness.NetworkConfig
	if len(policies) > 0 {
		policy = network.Clone(policies[0])
	}
	return &invokeTool{Native: toolidentity.Builtin("invoke_acp_agent"), info: info, root: root, parent: parent, agents: copyAgents, binding: binding, network: policy}, nil
}

func cloneEnv(src map[string]string) map[string]string {
	if src == nil {
		return nil
	}
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func (t *invokeTool) Info(context.Context) (*schema.ToolInfo, error) { return t.info, nil }

type sessionState struct {
	SessionID    string         `json:"session_id"`
	Policy       string         `json:"policy"`
	WorkspaceSHA string         `json:"workspace_sha,omitempty"`
	Pending      *pendingPrompt `json:"pending,omitempty"`
}

type pendingPrompt struct {
	ID           string `json:"id"`
	PromptSHA    string `json:"prompt_sha"`
	RunID        string `json:"run_id,omitempty"`
	CallID       string `json:"call_id,omitempty"`
	ArgumentsSHA string `json:"arguments_sha,omitempty"`
}

// Local session state is host persistence, not a recoverable remote tool
// failure. Keep the marker through wrapped transport errors and errors.Join.
type sessionPersistenceError struct {
	operation string
	cause     error
}

func (e *sessionPersistenceError) Error() string {
	return "external ACP session " + e.operation + " failed: " + e.cause.Error()
}
func (e *sessionPersistenceError) Unwrap() error            { return e.cause }
func (e *sessionPersistenceError) PersistenceFailure() bool { return true }

func sessionPersistenceFailure(operation string, err error) error {
	if err == nil {
		return nil
	}
	return &sessionPersistenceError{operation: operation, cause: err}
}

func (t *invokeTool) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	var input invokeInput
	decoder := json.NewDecoder(strings.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return "", err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return "", errors.New("invoke_acp_agent expects one JSON object")
	}
	config, ok := t.agents[input.Agent]
	if !ok {
		return "", errors.New("external ACP agent is not configured")
	}
	if strings.TrimSpace(input.Prompt) == "" || len(input.Prompt) > 128<<10 {
		return "", errors.New("external ACP prompt must be 1..131072 bytes")
	}
	binding := t.binding
	if live, ok := taskBindingFrom(ctx); ok {
		if binding != (TaskBinding{}) && live != binding {
			return "", errors.New("external ACP task binding changed during execution")
		}
		binding = live
	}
	stateFile, err := binding.statePath(t.root, t.parent.ID, input.Agent)
	if err != nil {
		return "", err
	}
	unlock, err := lockInvocation(ctx, stateFile)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := os.MkdirAll(filepath.Dir(stateFile), 0700); err != nil {
		return "", sessionPersistenceFailure("state directory creation", err)
	}
	policyBytes, err := json.Marshal(struct {
		Config   harness.ACPAgentConfig
		Duration time.Duration
	}{config, config.Timeout})
	if err != nil {
		return "", err
	}
	policy := fmt.Sprintf("%x", sha256.Sum256(policyBytes))
	var state sessionState
	if raw, readErr := readSessionState(stateFile); readErr == nil {
		if err := json.Unmarshal(raw, &state); err != nil {
			return "", sessionPersistenceFailure("state decode", err)
		}
		if state.SessionID == "" || len(state.SessionID) > 512 {
			return "", sessionPersistenceFailure("state validation", errors.New("invalid remote session identity"))
		}
		if state.Policy != policy {
			return "", errors.New("external ACP agent configuration changed; the previous remote session cannot be reused")
		}
		if state.Pending != nil {
			return "", fmt.Errorf("%w: external ACP prompt %s has no committed terminal receipt; inspect its remote state before choosing another action, and do not replay the old prompt", harness.ErrCommandUncertain, state.Pending.ID)
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return "", readErr
	} else if binding.RequireExisting {
		return "", errors.New("external ACP task has no saved remote session to continue")
	}
	workspace, err := binding.workspace(ctx, t.root, t.parent, input.Agent, config.WorkspaceMode, state.SessionID != "")
	if err != nil {
		return "", err
	}
	workspaceSHA := workspaceDigest(workspace)
	if state.SessionID != "" && state.WorkspaceSHA != workspaceSHA && (state.WorkspaceSHA != "" || binding.Worktree || config.WorkspaceMode == "session") {
		return "", errors.New("external ACP working directory differs from its saved session")
	}
	timeout := config.Timeout
	if timeout == 0 {
		timeout = time.Duration(config.TimeoutSeconds) * time.Second
	}
	callbacks, _ := CallbacksFromContext(ctx)
	if callbacks.WorkspaceReady != nil {
		if err := callbacks.WorkspaceReady(ctx, workspace); err != nil {
			return "", err
		}
	}
	promptID := rand.Text()
	promptDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(input.Prompt)))
	previousReady := callbacks.SessionReady
	callbacks.SessionReady = func(callCtx context.Context, sessionID string) error {
		if previousReady != nil {
			if err := previousReady(callCtx, sessionID); err != nil {
				return err
			}
		}
		state.SessionID = sessionID
		state.Policy = policy
		state.WorkspaceSHA = workspaceSHA
		data, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if err := writeSessionState(stateFile, data); err != nil {
			return err
		}
		return nil
	}
	previousPromptReady := callbacks.PromptReady
	callbacks.PromptReady = func(callCtx context.Context, sessionID string) error {
		if previousPromptReady != nil {
			if err := previousPromptReady(callCtx, sessionID); err != nil {
				return err
			}
		}
		state.SessionID = sessionID
		state.Pending = &pendingPrompt{ID: promptID, PromptSHA: promptDigest, RunID: callbacks.ParentRunID, CallID: callbacks.ParentToolCallID, ArgumentsSHA: callbacks.ParentArgumentsSHA}
		data, err := json.Marshal(state)
		if err != nil {
			return err
		}
		return writeSessionState(stateFile, data)
	}
	result, runErr := Run(ctx, Config{Command: config.Command, Args: config.Args, Env: config.Env, Timeout: timeout, Network: t.network}, workspace, state.SessionID, input.Prompt, callbacks)
	if runErr != nil {
		if result.PromptDispatched {
			return "", errors.Join(runErr, harness.ErrCommandUncertain)
		}
		return "", runErr
	}
	complete := func(ctx context.Context) error {
		release, err := lockInvocation(ctx, stateFile)
		if err != nil {
			return err
		}
		defer release()
		raw, err := readSessionState(stateFile)
		if err != nil {
			return err
		}
		var current sessionState
		if err := json.Unmarshal(raw, &current); err != nil {
			return sessionPersistenceFailure("completion state decode", err)
		}
		if current.SessionID != result.SessionID || current.Policy != policy || current.Pending == nil || current.Pending.ID != promptID || current.Pending.PromptSHA != promptDigest {
			return fmt.Errorf("%w: external ACP prompt completion state changed", harness.ErrCommandUncertain)
		}
		current.Pending = nil
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		return writeSessionState(stateFile, data)
	}
	if callbacks.RegisterCompletion != nil {
		callbacks.RegisterCompletion(complete)
	} else {
		// Direct callers have no harness receipt; their own successful return
		// is the only available completion boundary.
		state.Pending = nil
		data, err := json.Marshal(state)
		if err != nil {
			return "", err
		}
		if err := writeSessionState(stateFile, data); err != nil {
			return "", errors.Join(err, harness.ErrCommandUncertain)
		}
	}
	return result.Text, nil
}

// On Windows an inspector must close the snapshot before os.Rename can
// replace it. Serialize only reads and replacement, never a remote call.
var stateSnapshots sync.RWMutex

func writeSessionState(path string, data []byte) (err error) {
	defer func() { err = sessionPersistenceFailure("state write", err) }()
	file, err := os.CreateTemp(filepath.Dir(path), ".external-session-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	if _, err = file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	stateSnapshots.Lock()
	defer stateSnapshots.Unlock()
	return os.Rename(file.Name(), path)
}

func readSessionState(path string) (data []byte, err error) {
	defer func() { err = sessionPersistenceFailure("state read", err) }()
	stateSnapshots.RLock()
	defer stateSnapshots.RUnlock()
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil {
		return nil, err
	}
	if len(raw) > 4096 {
		return nil, errors.New("external ACP session state exceeds 4 KiB")
	}
	return raw, nil
}
