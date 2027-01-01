package runtime

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

type backgroundIntentAnswer struct {
	IntentID string                     `json:"intentId"`
	Version  int64                      `json:"version"`
	Decision harness.PermissionDecision `json:"decision"`
}

func decodeStrictBackgroundJSON(data []byte, out any) error {
	if len(data) == 0 || len(data) > 128*1024 {
		return harness.ErrInvalidInput
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return harness.ErrInvalidInput
	}
	var trailing any
	if d.Decode(&trailing) != io.EOF {
		return harness.ErrInvalidInput
	}
	return nil
}

func backgroundAnswers(request harness.TaskApproval, m backgroundPermissionManifest) (map[string]backgroundIntentAnswer, error) {
	if request.ID != m.ID || request.TaskVersion != m.TaskVersion {
		return nil, harness.ErrExecutionConflict
	}
	result := map[string]backgroundIntentAnswer{}
	if len(m.Interrupts) == 0 && request.Decision != "" {
		return nil, harness.ErrInvalidInput
	}
	if len(request.Evidence) > 0 {
		if request.Decision != "" {
			return nil, harness.ErrInvalidInput
		}
		var evidence struct {
			Decisions []backgroundIntentAnswer `json:"decisions"`
		}
		if err := decodeStrictBackgroundJSON(request.Evidence, &evidence); err != nil {
			return nil, err
		}
		for _, answer := range evidence.Decisions {
			if _, ok := result[answer.IntentID]; ok {
				return nil, harness.ErrInvalidInput
			}
			result[answer.IntentID] = answer
		}
	} else {
		for _, b := range m.Interrupts {
			result[b.IntentID] = backgroundIntentAnswer{IntentID: b.IntentID, Version: b.IntentVersion, Decision: request.Decision}
		}
	}
	if len(result) != len(m.Interrupts) {
		return nil, harness.ErrInvalidInput
	}
	for _, b := range m.Interrupts {
		answer, ok := result[b.IntentID]
		if !ok || answer.Version != b.IntentVersion {
			return nil, harness.ErrExecutionConflict
		}
		switch answer.Decision {
		case harness.AllowOnce, harness.RejectOnce:
		default:
			return nil, harness.ErrInvalidInput
		}
	}
	return result, nil
}

// LiveBackgroundPermissionDecision applies the same one-shot decision and
// per-intent evidence rules as a saved native approval. The live host separately
// fences the process attempt and the admissible task versions across heartbeats.
func LiveBackgroundPermissionDecision(request harness.TaskApproval, id string) (harness.PermissionDecision, error) {
	manifest := backgroundPermissionManifest{ID: id, TaskVersion: request.TaskVersion, Interrupts: []interaction.ExecutionInterruptBinding{{IntentID: id, IntentVersion: 1}}}
	answers, err := backgroundAnswers(request, manifest)
	if err != nil {
		return "", err
	}
	return answers[id].Decision, nil
}

func (s *BackgroundInteractionStore) waitingApprovalTx(ctx context.Context, tx *sql.Tx, actor harness.TaskActor, binding background.Binding, request harness.TaskApproval) (backgroundPermissionManifest, map[string]backgroundIntentAnswer, error) {
	var empty backgroundPermissionManifest
	if err := s.authorize(ctx, actor, binding); err != nil {
		return empty, nil, err
	}
	task, err := readBackgroundNativeTask(ctx, tx, binding.TaskID)
	if err != nil {
		return empty, nil, err
	}
	if task.Status != bt.StatusWaitingInput || task.Version != request.TaskVersion {
		return empty, nil, bt.ErrVersionConflict
	}
	m, state, err := s.readManifest(ctx, tx, binding)
	if err != nil {
		return m, nil, err
	}
	if state != "waiting" || m.Attempt != task.Attempt || m.TaskVersion != task.Version {
		return m, nil, harness.ErrExecutionConflict
	}
	if err = s.validateManifest(ctx, tx, m, task); err != nil {
		return m, nil, err
	}
	visible, _, err := backgroundActiveManifest(ctx, tx, m)
	if err != nil {
		return m, nil, err
	}
	answers, err := backgroundAnswers(request, visible)
	return m, answers, err
}

// PrepareResume is read-only. It constructs native addresses exclusively from
// the persisted manifest. No grant exists until the native version CAS commits.
func (s *BackgroundInteractionStore) PrepareResume(ctx context.Context, actor harness.TaskActor, binding background.Binding, request harness.TaskApproval) (background.ResumeGrant, error) {
	var grant background.ResumeGrant
	if err := s.authorize(ctx, actor, binding); err != nil {
		return grant, err
	}
	err := withExecutionTransaction(ctx, s.store, func(tx *sql.Tx) error {
		m, _, err := s.waitingApprovalTx(ctx, tx, actor, binding, request)
		if err != nil {
			return err
		}
		visible, cancelled, err := backgroundActiveManifest(ctx, tx, m)
		if err != nil {
			return err
		}
		targets := backgroundResumeTargets{Permissions: map[string]interaction.PermissionResume{}, Cancellations: cancelled}
		for _, b := range visible.Interrupts {
			targets.Permissions[b.NativeInterruptID] = interaction.PermissionResume{IntentID: b.IntentID, IntentVersion: b.IntentVersion, GrantID: NewID()}
		}
		grant.Data, err = targets.encoded()
		grant.Approval = request
		return err
	})
	return grant, err
}

// CommitResumeTx creates one-use grants for the next native attempt in the
// same transaction as waiting_input -> pending. It does not consume permission
// to execute a tool; that consumption belongs to the tool receipt transaction.
func (s *BackgroundInteractionStore) CommitResumeTx(ctx context.Context, tx *sql.Tx, actor harness.TaskActor, binding background.Binding, grant background.ResumeGrant) error {
	m, answers, err := s.waitingApprovalTx(ctx, tx, actor, binding, grant.Approval)
	if err != nil {
		return err
	}
	var targets map[string]json.RawMessage
	if err = decodeStrictBackgroundJSON(grant.Data, &targets); err != nil {
		return err
	}
	if len(targets) != len(m.Interrupts) {
		return harness.ErrExecutionConflict
	}
	seen := map[string]bool{}
	_, cancelled, err := backgroundActiveManifest(ctx, tx, m)
	if err != nil {
		return err
	}
	for _, b := range m.Interrupts {
		if stop, ok := cancelled[b.NativeInterruptID]; ok {
			var decoded interaction.RoleCancellationResume
			if decodeStrictBackgroundJSON(targets[b.NativeInterruptID], &decoded) != nil || decoded != stop {
				return harness.ErrExecutionConflict
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO harness_background_role_cancellations(task_id,attempt,intent_id,intent_version,role_id,task_version) VALUES(?,?,?,?,?,?)`, binding.TaskID, m.Attempt+1, b.IntentID, b.IntentVersion, stop.RoleID, m.TaskVersion); err != nil {
				return err
			}
			continue
		}
		var resume interaction.PermissionResume
		if decodeStrictBackgroundJSON(targets[b.NativeInterruptID], &resume) != nil || resume.IntentID != b.IntentID || resume.IntentVersion != b.IntentVersion || resume.GrantID == "" || len(resume.GrantID) > 256 || seen[resume.GrantID] {
			return harness.ErrExecutionConflict
		}
		seen[resume.GrantID] = true
		p, _, _, readErr := readBackgroundIntent(ctx, tx, binding.TaskID, b.IntentID)
		if readErr != nil {
			return readErr
		}
		if err = auditGrantTx(ctx, tx, p, answers[b.IntentID].Decision, auditChoice{route: "human_review"}, "ready"); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO harness_background_permission_grants(id,task_id,attempt,intent_id,intent_version,decision,state,approved_by,task_version) VALUES(?,?,?,?,?,?,'ready',?,?)`, resume.GrantID, binding.TaskID, m.Attempt+1, b.IntentID, b.IntentVersion, answers[b.IntentID].Decision, actor.OwnerID, m.TaskVersion)
		if err != nil {
			return err
		}
	}
	return executionCAS(ctx, tx, `UPDATE harness_background_permission_manifests SET state='approved' WHERE task_id=? AND id=? AND state='waiting'`, binding.TaskID, m.ID)
}

var _ background.ApprovalBroker = (*BackgroundInteractionStore)(nil)
