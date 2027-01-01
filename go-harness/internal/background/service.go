package background

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

type Service struct {
	config                Config
	store                 *sqlite.Store
	tasks                 *sqlite.TaskStore
	active                map[string]*claim
	keys                  []string
	handlers              map[string]Handler
	mu                    sync.Mutex
	attempts              map[string]*attemptState
	inflight              map[string]bool
	backoff               map[string]time.Time
	closed, started       bool
	draining              bool
	submissions           int
	running               int
	dispatchCancel        context.CancelFunc
	scanDone, workersDone chan struct{}
	jobs                  chan string
	wakeup                chan struct{}
	workers               sync.WaitGroup
	cleanupErr            error
}

func New(ctx context.Context, cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("background: SQLite store is required")
	}
	if len(cfg.AgentNames) > 0 && cfg.Attempts == nil {
		return nil, errors.New("background: durable agents require an attempt factory")
	}
	if cfg.MaxWorkers == 0 {
		cfg.MaxWorkers = 4
	}
	if cfg.MaxWorkers < 1 || cfg.MaxWorkers > 64 {
		return nil, errors.New("background: worker limit must be 1..64")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 250 * time.Millisecond
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 5 * time.Second
	}
	if cfg.NotificationLease <= 0 {
		cfg.NotificationLease = 30 * time.Second
	}
	if cfg.MaxCheckpointBytes <= 0 {
		cfg.MaxCheckpointBytes = 8 << 20
	}
	if cfg.DrainCancelTimeout <= 0 {
		cfg.DrainCancelTimeout = 5 * time.Second
	}
	s := &Service{config: cfg, store: cfg.Store, active: make(map[string]*claim), handlers: make(map[string]Handler), attempts: map[string]*attemptState{}, inflight: map[string]bool{}, backoff: map[string]time.Time{}, wakeup: make(chan struct{}, 1), scanDone: make(chan struct{}), workersDone: make(chan struct{}), jobs: make(chan string, cfg.MaxWorkers)}
	if err := s.migrate(ctx); err != nil {
		return nil, err
	}
	s.tasks = cfg.Store.Tasks().WithHooks(sqlite.TaskHooks{Create: s.onCreate, Transition: s.onTransition})
	for _, executor := range cfg.AdditionalExecutors {
		if executor == nil || executor.Key() == "" || executor.Key() == subagentKey || s.handlers[executor.Key()] != nil {
			return nil, errors.New("background: invalid or duplicate executor")
		}
		s.handlers[executor.Key()] = executor
		s.keys = append(s.keys, executor.Key())
	}
	if len(cfg.AgentNames) > 0 {
		seen := map[string]bool{}
		for _, name := range cfg.AgentNames {
			if name == "" || seen[name] {
				return nil, errors.New("background: invalid or duplicate durable agent name")
			}
			seen[name] = true
		}
		s.keys = append(s.keys, subagentKey)
	}
	return s, nil
}

type createContextKey struct{}

// Activity includes submissions that have passed admission and jobs reserved
// by the dispatcher. During drain, zero means no local background operation
// can still start or be running; persisted pending tasks remain durable.
type Activity struct {
	Draining         bool
	ActiveOperations int
	ActiveRuns       int
	QueuedRuns       int
}

func (s *Service) SetDraining(value bool) Activity {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.draining = value
	if !value {
		s.wake()
	}
	return s.activityLocked()
}

func (s *Service) Activity() Activity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activityLocked()
}

func (s *Service) activityLocked() Activity {
	return Activity{Draining: s.draining, ActiveOperations: s.submissions + len(s.inflight), ActiveRuns: s.running, QueuedRuns: len(s.inflight) - s.running}
}

func (s *Service) beginSubmission() (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, harness.ErrBackgroundClosed
	}
	if s.draining {
		return nil, harness.ErrBusy
	}
	s.submissions++
	return func() { s.mu.Lock(); s.submissions--; s.mu.Unlock() }, nil
}

func (s *Service) Submit(ctx context.Context, actor harness.TaskActor, in Submission) (harness.BackgroundTask, error) {
	if in.Binding.ContinuationOf != "" || in.Binding.InvocationID != "" {
		return harness.BackgroundTask{}, harness.ErrPermissionDenied
	}
	if err := s.authorize(ctx, actor); err != nil {
		return harness.BackgroundTask{}, err
	}
	finish, err := s.beginSubmission()
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	defer finish()
	if s.config.Budgets == nil {
		return harness.BackgroundTask{}, harness.ErrBackgroundUnavailable
	}
	in.Binding, err = s.bindSubmissionTree(ctx, nil, in.Binding)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	in, err = prepareSubmission(actor, in)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	if existing, _, loadErr := loadBinding(ctx, s.store.DB(), in.Binding.TaskID); loadErr == nil {
		if existing.IntentHash != in.Binding.IntentHash {
			return harness.BackgroundTask{}, harness.ErrTaskOriginConflict
		}
		return s.Get(ctx, actor, existing.TaskID)
	} else if !errors.Is(loadErr, harness.ErrNotFound) {
		return harness.BackgroundTask{}, loadErr
	}
	if s.config.Attempts != nil {
		if err = s.config.Attempts.Validate(ctx, in.Binding); err != nil {
			return harness.BackgroundTask{}, err
		}
	}
	ctx = context.WithValue(ctx, createContextKey{}, in.Binding)
	task, submitErr := s.submitTask(ctx, in.Spec)
	if errors.Is(submitErr, bt.ErrAlreadyExists) {
		existing, _, loadErr := loadBinding(ctx, s.store.DB(), in.Binding.TaskID)
		if loadErr != nil {
			return harness.BackgroundTask{}, errors.Join(submitErr, loadErr)
		}
		if existing.IntentHash != in.Binding.IntentHash {
			return harness.BackgroundTask{}, harness.ErrTaskOriginConflict
		}
		return s.Get(ctx, actor, existing.TaskID)
	}
	if task == nil {
		return harness.BackgroundTask{}, submitErr
	}
	s.wake()
	return project(task, in.Binding, ""), submitErr // nonnil accepted result retains ownership on notification failure
}

// SubmitNativeSubagent binds immutable agent input to an idempotent task origin.
func (s *Service) SubmitNativeSubagent(ctx context.Context, actor harness.TaskActor, b Binding, input *AgentInput, description string) (harness.BackgroundTask, error) {
	if b.ContinuationOf != "" || b.InvocationID != "" {
		return harness.BackgroundTask{}, harness.ErrPermissionDenied
	}
	if err := s.authorize(ctx, actor); err != nil {
		return harness.BackgroundTask{}, err
	}
	finish, err := s.beginSubmission()
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	defer finish()
	if s.config.Budgets == nil || b.AgentVersion == "" {
		return harness.BackgroundTask{}, harness.ErrBackgroundUnavailable
	}
	// The transaction hook binds the final serialized spec to the origin.
	if b.ParentSessionID != "" && b.ParentSessionID != actor.SessionID {
		return harness.BackgroundTask{}, harness.ErrPermissionDenied
	}
	b.ParentSessionID = actor.SessionID
	b, err = s.bindSubmissionTree(ctx, nil, b)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	b.ExecutorKey = subagentKey
	b.TaskID = originTaskID(b)
	if b.ChildSessionID == "" {
		b.ChildSessionID = b.TaskID + "/session"
	}
	data, hashErr := json.Marshal(struct {
		Input       *AgentInput
		Description string
	}{input, description})
	if hashErr != nil {
		return harness.BackgroundTask{}, hashErr
	}
	b.RequestHash = fmt.Sprintf("%x", sha256.Sum256(data))
	if s.config.Attempts != nil {
		if err := s.config.Attempts.Validate(ctx, b); err != nil {
			return harness.BackgroundTask{}, err
		}
	}
	if _, _, err := loadBinding(ctx, s.store.DB(), b.TaskID); err == nil {
		return s.nativeReplay(ctx, actor, b)
	} else if !errors.Is(err, harness.ErrNotFound) {
		return harness.BackgroundTask{}, err
	}
	request := &nativeSubmission{actor: actor, binding: b}
	ctx = context.WithValue(ctx, nativeContextKey{}, request)
	task, err := s.submitAgent(ctx, b, input, description)
	if errors.Is(err, bt.ErrAlreadyExists) {
		return s.nativeReplay(ctx, actor, b)
	}
	if task == nil {
		return harness.BackgroundTask{}, err
	}
	s.wake()
	binding, _, loadErr := loadBinding(ctx, s.store.DB(), task.Spec.ID)
	if loadErr != nil {
		return harness.BackgroundTask{}, errors.Join(err, loadErr)
	}
	return project(task, binding, ""), err
}

func (s *Service) nativeReplay(ctx context.Context, actor harness.TaskActor, b Binding) (harness.BackgroundTask, error) {
	old, err := s.tasks.Get(ctx, b.TaskID)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	binding, _, err := loadBinding(ctx, s.store.DB(), b.TaskID)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	prepared, err := prepareSubmission(actor, Submission{Binding: b, Spec: old.Spec})
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	if binding.IntentHash != prepared.Binding.IntentHash {
		return harness.BackgroundTask{}, harness.ErrTaskOriginConflict
	}
	return s.Get(ctx, actor, b.TaskID)
}

type nativeContextKey struct{}
type nativeSubmission struct {
	actor   harness.TaskActor
	binding Binding
}

func (s *Service) report(err error) {
	if err != nil && s.config.OnError != nil {
		s.config.OnError(err)
	}
}
func (s *Service) wake() {
	select {
	case s.wakeup <- struct{}{}:
	default:
	}
}
func attemptKey(scope TaskScope) string {
	return fmt.Sprintf("%s/%d", scope.Binding.TaskID, scope.Attempt)
}
