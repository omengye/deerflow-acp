package googleadk

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/checkpoint"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/progress"
	"google.golang.org/adk/v2/session"
)

type Checkpoints interface {
	Get(context.Context, string) ([]byte, bool, error)
}

type roleCatalogKey struct{}

// SavedRoleCatalog is available only for a validated resume of a task tree.
func SavedRoleCatalog(ctx context.Context) json.RawMessage {
	stored, _ := ctx.Value(roleCatalogKey{}).(json.RawMessage)
	return stored
}

// ADK persists the actual execution state. This record only binds the
// host transaction to that history, the admitted extension and its grants.
type checkpointData struct {
	Format                              string
	SessionID, RunID, InputID, BudgetID string
	Native                              Binding
	Invocation, Head, Contract          string
	ResumeModel                         string `json:"resumeModel,omitempty"`
	Approvals                           []approval
	RoleCalls                           int                           `json:"roleCalls,omitempty"`
	Delegations                         []roleCheckpoint              `json:"delegations,omitempty"`
	RoleCatalog                         json.RawMessage               `json:"roleCatalog,omitempty"`
	Progress                            *progress.State               `json:"progress,omitempty"`
	TaskWaits                           []interaction.TaskWaitBinding `json:"taskWaits,omitempty"`
	TaskWaitsEnabled                    bool                          `json:"taskWaitsEnabled"`
	Extension                           json.RawMessage               `json:"extension,omitempty"`
}

func digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func (e *Engine) history(ctx context.Context, b Binding) (string, error) {
	r, err := e.Sessions.Get(ctx, &session.GetRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID})
	if err != nil {
		return "", err
	}
	h := sha256.New()
	enc := json.NewEncoder(h)
	// Approvals also depend on the pending call bindings in session state.
	if err := enc.Encode(maps.Collect(r.Session.State().All())); err != nil {
		return "", err
	}
	// Use the service's event order. Hash the entire prefix, not just the
	// final event: preceding tool results must not change under an approval.
	for ev := range r.Session.Events().All() {
		if err = enc.Encode(ev); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func checkpointFor(b Binding, req harness.RunRequest) checkpointData {
	return checkpointData{Format: "google-adk/v1", SessionID: req.Session.ID, RunID: req.RunID, InputID: req.InputID, BudgetID: req.RootBudgetID, Native: b}
}

func (e *Engine) checkpointKey(run string) string {
	if e.TaskID != "" {
		if e.TaskID != run {
			return ""
		}
		return run + "/checkpoint"
	}
	return "harness/turn/v1/" + run
}

func (e *Engine) load(ctx context.Context, key string, want checkpointData) (checkpointData, error) {
	bad := harness.ErrCheckpointInvalid
	if key == "" || key != e.checkpointKey(want.RunID) {
		return want, bad
	}
	raw, ok, err := e.Checkpoints.Get(ctx, key)
	if err != nil {
		return want, err
	}
	if !ok {
		return want, harness.ErrExecutionCheckpointMissing
	}
	meta, payload, _, err := checkpoint.Unpack(raw)
	if err != nil {
		return want, err
	}
	var saved checkpointData
	if json.Unmarshal(meta, &saved) != nil || saved.Format != want.Format || saved.Native != want.Native || saved.SessionID != want.SessionID || saved.InputID != want.InputID || saved.BudgetID != want.BudgetID || saved.RunID != want.RunID || saved.Invocation == "" || saved.Head == "" || string(payload) != saved.Invocation {
		return want, bad
	}
	head, err := e.history(ctx, saved.Native)
	if err != nil {
		return want, err
	}
	if head != saved.Head {
		return want, harness.ErrExecutionUnresumable
	}
	// The public manifest lists all dependencies. Each private Runner
	// receives only its own responses, in the original role scope.
	nested := saved.nestedWaits()
	n := len(saved.TaskWaits) - len(nested)
	if n < 0 || !slices.Equal(saved.TaskWaits[n:], nested) {
		return want, harness.ErrCheckpointInvalid
	}
	saved.TaskWaits = saved.TaskWaits[:n:n]
	return saved, nil
}

func (e *Engine) suspend(ctx context.Context, saved checkpointData, hooks *interaction.ExecutionHooks) error {
	if hooks == nil || hooks.StageCheckpoint == nil || saved.Invocation == "" {
		return harness.ErrExecutionConflict
	}
	head, err := e.history(ctx, saved.Native)
	if err != nil {
		return err
	}
	saved.Head = head
	saved.TaskWaits = append(saved.TaskWaits, saved.nestedWaits()...)
	if len(saved.TaskWaits) == 0 && len(saved.Delegations) == 0 {
		saved.RoleCatalog = nil
	}
	metadata, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	data, _, err := checkpoint.Pack(metadata, []byte(saved.Invocation))
	if err != nil {
		return err
	}
	stage := interaction.StagedExecutionCheckpoint{ID: e.checkpointKey(saved.RunID), Data: data, TaskWaits: saved.TaskWaits}
	for _, a := range saved.allApprovals() {
		stage.Interrupts = append(stage.Interrupts, interaction.ExecutionInterruptBinding{IntentID: a.Intent.ID, IntentVersion: a.Intent.Version, NativeInterruptID: a.Address, RoleID: a.Intent.RoleID})
	}
	return hooks.StageCheckpoint(ctx, stage)
}
