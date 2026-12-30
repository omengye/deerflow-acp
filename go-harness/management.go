package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
	"github.com/omengye/deerflow-acp/go-harness/internal/configschema"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
	"github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

func managementInvalid(message string) error {
	return &localhost.ManagementError{Code: "invalid_request", Message: message}
}

func managementID(fields map[string]json.RawMessage, key string) (string, error) {
	var value string
	if json.Unmarshal(fields[key], &value) != nil || value == "" || len(value) > 256 || strings.TrimSpace(value) != value {
		return "", managementInvalid("invalid " + key)
	}
	return value, nil
}

type managementScope struct {
	kind  harness.MemoryScope
	scope memory.Scope
}

func (c *Client) managementMemoryScopes(x harness.Session) ([]managementScope, error) {
	options := []harness.MemoryScope{harness.MemorySession, harness.MemoryWorkspace}
	if c.service.MemoryUserID != "" {
		options = append(options, harness.MemoryUser)
	}
	if c.service.MemoryGlobalID != "" {
		options = append(options, harness.MemoryGlobal)
	}
	result := make([]managementScope, 0, len(options))
	for _, kind := range options {
		var sessionID, userID string
		workspace := x.CWD
		if kind == harness.MemorySession {
			sessionID = x.ID
		} else if kind == harness.MemoryUser {
			userID = c.service.MemoryUserID
		} else if kind == harness.MemoryGlobal {
			workspace, userID = "", c.service.MemoryGlobalID
		}
		scope, err := memory.NewScope(memory.ScopeKind(kind), workspace, sessionID, userID, "")
		if err != nil {
			return nil, err
		}
		result = append(result, managementScope{kind: kind, scope: scope})
	}
	return result, nil
}

func memoryManagementFact(kind harness.MemoryScope, fact memory.Fact) map[string]any {
	return map[string]any{
		"id": fact.ID, "scope": kind, "revision": fact.Revision, "content": fact.Content,
		"category": fact.Category, "confidence": fact.Confidence, "updated_at": fact.UpdatedAt,
		"source": memoryManagementSource(fact),
	}
}

func (c *Client) memorySnapshotHeader(ctx context.Context, x harness.Session, scopes []managementScope) (map[string]any, error) {
	labels := make([]string, 0, len(scopes))
	for _, item := range scopes {
		labels = append(labels, string(item.kind))
	}
	snapshot := map[string]any{"workspace": x.CWD, "scope": strings.Join(labels, "/")}
	if x.ID != "" {
		enabled, err := c.service.Memory.SessionLearningEnabled(ctx, x.ID)
		if err != nil {
			return nil, err
		}
		snapshot["auto_learning"] = enabled
		if c.service.MemoryGlobalID != "" {
			snapshot["pending_supported"] = true
		}
	}
	return snapshot, nil
}

func (c *Client) managementMemorySnapshot(ctx context.Context, x harness.Session, scopes []managementScope) (any, error) {
	facts := make([]map[string]any, 0)
	bytesUsed := 0
	truncated := false
	snapshot, err := c.memorySnapshotHeader(ctx, x, scopes)
	if err != nil {
		return nil, err
	}
	for _, item := range scopes {
		cursor := ""
		for {
			page, err := c.service.Memory.List(ctx, item.scope, cursor, 100)
			if err != nil {
				return nil, err
			}
			for _, fact := range page.Facts {
				entry := memoryManagementFact(item.kind, fact)
				encoded, err := json.Marshal(entry)
				if err != nil {
					return nil, err
				}
				if len(facts) == 1000 || bytesUsed+len(encoded) > 3<<20 {
					truncated = true
					snapshot["memory"], snapshot["truncated"] = map[string]any{"facts": facts}, truncated
					return snapshot, nil
				}
				bytesUsed += len(encoded)
				facts = append(facts, entry)
			}
			if page.Next == "" {
				break
			}
			cursor = page.Next
		}
	}
	snapshot["memory"], snapshot["truncated"] = map[string]any{"facts": facts}, truncated
	return snapshot, nil
}

func managementStatus(activity session.Activity, tasks background.Activity, connections int) map[string]any {
	return map[string]any{
		"config_schema":     configschema.Describe(),
		"draining":          activity.Draining,
		"active_operations": activity.ActiveOperations + tasks.ActiveOperations,
		"active_runs":       activity.ActiveOperations + tasks.ActiveRuns,
		"queued_runs":       tasks.QueuedRuns, // The foreground coordinator does not queue runs.
		"connections":       connections,
	}
}

// ManageLocal serves only the authenticated DFACP/1 local control channel.
// It is deliberately separate from ACP methods and does not accept a session
// owner supplied by a client connection.
func (c *Client) ManageLocal(ctx context.Context, request localhost.ManagementRequest) (any, error) {
	done, err := c.operation()
	if err != nil {
		return nil, err
	}
	defer done()
	// Channel instances serialize their own mutations; provider long-polls must
	// not hold the global management lock used by unrelated desktop settings.
	if strings.HasPrefix(request.Operation, "channel.") {
		value, err := c.managementChannel(ctx, request)
		return value, channelManagementError(err)
	}
	if request.Operation == "personal.today" {
		var revision *int64
		var zone string
		var days int
		allowedCount := 2 // operation + expected_revision
		rawZone, hasZone := request.Fields["timezone"]
		if hasZone {
			allowedCount++
			if json.Unmarshal(rawZone, &zone) != nil || zone == "" {
				return nil, managementInvalid("expected_revision and an optional IANA timezone are required")
			}
		}
		rawDays, hasDays := request.Fields["days"]
		if hasDays {
			allowedCount++
			var d int
			if json.Unmarshal(rawDays, &d) != nil || d < 1 || d > 7 {
				return nil, managementInvalid("days must be an integer between 1 and 7")
			}
			days = d
		}
		if len(request.Fields) != allowedCount ||
			json.Unmarshal(request.Fields["expected_revision"], &revision) != nil || revision == nil || *revision < 0 {
			return nil, managementInvalid("expected_revision and an optional IANA timezone are required")
		}
		var extPerms map[string]string
		if c.background != nil {
			extPerms = c.background.PendingExternalPermissions()
		}
		view, err := c.service.Store.PersonalTodayRangeWithLive(ctx, *revision, zone, days, time.Now(), extPerms)
		if errors.Is(err, runtime.ErrHomeChanged) {
			return nil, &localhost.ManagementError{Code: "revision_conflict", Message: "The Bot session changed. Refresh before choosing again."}
		}
		if errors.Is(err, harness.ErrInvalidInput) {
			return nil, managementInvalid("invalid timezone or days")
		}
		var occurrences []string
		for _, item := range view.Items {
			if item.Occurrence != "" {
				occurrences = append(occurrences, item.Occurrence)
			}
		}
		if len(occurrences) > 0 && c.channels != nil {
			states, readErr := c.channels.ScheduleDeliveryStates(ctx, occurrences)
			if readErr != nil {
				view.Partial = true
			}
			for i, item := range view.Items {
				switch state := states[item.Occurrence]; state {
				case "delivered", "failed", "unknown", "sent", "ready", "queued", "sending", "expired", "cancelled", "send_failed", "blocked":
					view.Items[i].Delivery = state
				}
			}
		}
		return view, err
	}
	c.manageMu.Lock()
	defer c.manageMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch request.Operation {
	case "search.status", "search.select", "search.configure":
		return c.managementSearch(ctx, request)
	case "schedule.buzz.register", "schedule.buzz.bind", "schedule.buzz.poll", "schedule.buzz.claim", "schedule.buzz.ack", "schedule.owner.link":
		return c.managementScheduleSources(ctx, request)
	case "schedule.desktop.poll", "schedule.desktop.ack":
		return c.managementDesktopScheduleDelivery(ctx, request)
	case "schedule.create", "schedule.list", "schedule.snapshot", "schedule.inbox", "schedule.triage", "schedule.occurrence.approve", "schedule.preview", "schedule.reschedule", "schedule.update", "schedule.run", "schedule.cancel", "schedule.occurrence.events", "schedule.status", "schedule.pause", "schedule.history", "schedule.history.page", "schedule.history.delete", "schedule.ack", "schedule.delete", "wechat.status", "wechat.history", "wechat.login.start", "wechat.login.poll", "wechat.logout", "wechat.review":
		return c.managementAutomation(ctx, request)
	case "skill.learning.status", "skill.learning.diagnostics", "skill.learning.extraction.retry", "skill.learning.control.get", "skill.learning.control.set", "skill.learning.episode.start", "skill.learning.lineage.link", "skill.learning.experiences", "skill.learning.patterns", "skill.learning.matches", "skill.learning.workspace.patterns", "skill.learning.workspace.matches", "skill.learning.jobs", "skill.learning.cancel", "skill.learning.pattern.ignore", "skill.learning.pattern.adjudicate", "skill.learning.creation_retry.prepare", "skill.learning.creation_retry.enqueue", "skill.learning.source.get":
		value, err := c.managementLearning(ctx, request)
		return value, proposalManagementError(err)
	case "session.diagnostics":
		if len(request.Fields) != 2 {
			return nil, managementInvalid("session diagnostics accepts only operation and session_id")
		}
		id, err := managementID(request.Fields, "session_id")
		if err != nil {
			return nil, err
		}
		data, err := c.service.SessionDiagnostics(ctx, id)
		if err != nil {
			return nil, err
		}
		return data, nil
	case "skill.discovery.status", "skill.discovery.list":
		data, err := c.managementDiscovery(ctx, request)
		return data, proposalManagementError(err)
	case "skill.missing.submit", "skill.missing.get", "skill.missing.list", "skill.missing.history", "skill.missing.targets":
		data, err := c.managementMissing(ctx, request)
		if errors.Is(err, harness.ErrPermissionDenied) {
			return nil, &localhost.ManagementError{Code: "permission_denied", Message: "The requested run does not belong to this foreground session."}
		}
		if errors.Is(err, harness.ErrNotFound) {
			return nil, &localhost.ManagementError{Code: "not_found", Message: "The requested task report context was not found."}
		}
		return data, proposalManagementError(err)
	case "skill.feedback.get", "skill.feedback.list", "skill.feedback.submit":
		data, err := c.managementFeedback(ctx, request)
		return data, proposalManagementError(err)
	case "skill.generation.status", "skill.generation.prepare", "skill.generation.list", "skill.generation.enqueue", "skill.generation.get", "skill.generation.cancel", "skill.generation.receipts":
		data, err := c.managementGeneration(ctx, request)
		return data, proposalManagementError(err)
	case "skill.signals.list", "skill.signals.get", "skill.collector.status", "skill.collector.jobs", "skill.collector.retry":
		data, err := c.managementSignals(ctx, request)
		return data, proposalManagementError(err)
	case "skill.verify":
		data, err := c.managementSkillVerify(ctx, request)
		return data, proposalManagementError(err)
	case "skill.recovery.plan", "skill.recovery.apply":
		data, err := c.managementSkillRecovery(ctx, request)
		return data, proposalManagementError(err)
	case "skill.activity.list", "skill.activity.get", "skill.list", "skill.get", "skill.set_enabled", "skill.delete", "skill.imports.refresh", "skill.export.retry":
		data, err := c.managementSkills(ctx, request)
		return data, proposalManagementError(err)
	case "skill.edits.list", "skill.edits.reconcile":
		data, err := c.managementSkillEdits(ctx, request)
		return data, proposalManagementError(err)
	case "skill.publications.list", "skill.publications.reconcile":
		data, err := c.managementSkillPublications(ctx, request)
		return data, proposalManagementError(err)
	case "daemon.status", "daemon.drain", "daemon.resume":
		if len(request.Fields) != 1 {
			return nil, managementInvalid("daemon status accepts only operation")
		}
		var activity session.Activity
		if request.Operation == "daemon.drain" {
			activity = c.service.Coordinator.SetDraining(true)
			if c.background != nil {
				c.background.service.SetDraining(true)
			}
		} else if request.Operation == "daemon.resume" {
			if c.background != nil {
				c.background.service.SetDraining(false)
			}
			activity = c.service.Coordinator.SetDraining(false)
		} else {
			activity = c.service.Coordinator.Activity()
		}
		var tasks background.Activity
		if c.background != nil {
			tasks = c.background.service.Activity()
		}
		return managementStatus(activity, tasks, request.ActiveConnections), nil
	case "personal.home.get":
		if len(request.Fields) != 1 {
			return nil, managementInvalid("personal.home.get accepts only operation")
		}
		return c.service.Store.PersonalHome(ctx)
	case "personal.topic.new", "personal.topic.resume", "personal.topic.rename", "personal.topic.delete":
		var rev *int64
		if json.Unmarshal(request.Fields["expected_revision"], &rev) != nil || rev == nil || *rev < 0 {
			return nil, managementInvalid("expected_revision is required")
		}
		var home runtime.PersonalHome
		if request.Operation == "personal.topic.new" {
			var cwd, approval string
			if len(request.Fields) != 4 || json.Unmarshal(request.Fields["approval_mode"], &approval) != nil || !harness.ValidApproval(approval) || json.Unmarshal(request.Fields["cwd"], &cwd) != nil || strings.TrimSpace(cwd) == "" {
				return nil, managementInvalid("cwd and approval_mode are required")
			}
			home, err = c.service.NewPersonalTopic(ctx, cwd, approval, *rev)
		} else {
			id, e := managementID(request.Fields, "session_id")
			if e != nil {
				return nil, e
			}
			if request.Operation == "personal.topic.rename" {
				var title string
				if len(request.Fields) != 4 || json.Unmarshal(request.Fields["title"], &title) != nil {
					return nil, managementInvalid("title is required")
				}
				home, err = c.service.Store.RenamePersonalTopic(ctx, id, title, *rev)
			} else if len(request.Fields) != 3 {
				return nil, managementInvalid("unexpected topic fields")
			} else if request.Operation == "personal.topic.delete" {
				_, err = c.service.DeletePersonalTopic(ctx, id, *rev)
				if err == nil {
					return map[string]any{"deleted": []string{id}}, nil
				}
				if errors.Is(err, harness.ErrBusy) || errors.Is(err, harness.ErrAttachedElsewhere) || errors.Is(err, harness.ErrReceiptConflict) {
					return nil, &localhost.ManagementError{Code: "busy", Message: "Finish tasks, approvals and pending reviews before deleting this topic."}
				}
			} else {
				home, err = c.service.Store.ResumePersonalTopic(ctx, id, *rev)
			}
		}
		if errors.Is(err, runtime.ErrHomeChanged) {
			return nil, &localhost.ManagementError{Code: "revision_conflict", Message: "Bot topics changed. Refresh and try again."}
		}
		if errors.Is(err, harness.ErrInvalidInput) {
			return nil, managementInvalid("Invalid workspace or Bot history selection.")
		}
		return home, err
	case "personal.home.restore":
		var revision *int64
		if len(request.Fields) != 2 || json.Unmarshal(request.Fields["expected_revision"], &revision) != nil || revision == nil || *revision < 0 {
			return nil, managementInvalid("expected_revision is required")
		}
		home, err := c.service.Store.RestorePersonalHome(ctx, *revision)
		if errors.Is(err, runtime.ErrHomeChanged) {
			return nil, &localhost.ManagementError{Code: "revision_conflict", Message: "The Bot session changed. Refresh before choosing again."}
		}
		if errors.Is(err, harness.ErrInvalidInput) {
			return nil, managementInvalid("Only an archived Bot topic can be restored.")
		}
		return home, err
	case "personal.channel.list":
		if len(request.Fields) != 1 {
			return nil, managementInvalid("personal.channel.list accepts only operation")
		}
		return c.service.Store.ListBotChannelBindings(ctx)
	case "personal.channel.bind":
		var in struct {
			Instance         string `json:"instance"`
			PushApprovals    *bool  `json:"push_approvals"`
			PushFailures     *bool  `json:"push_failures"`
			AllowNewTopic    *bool  `json:"allow_new_topic"`
			ExpectedRevision *int64 `json:"expected_revision"`
		}
		if err := decodeManagement(request, &in, "instance", "push_approvals", "push_failures", "allow_new_topic", "expected_revision"); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Instance) == "" {
			return nil, managementInvalid("instance is required")
		}
		expectedRev := int64(-1)
		if in.ExpectedRevision != nil {
			if *in.ExpectedRevision < 0 {
				return nil, managementInvalid("invalid expected_revision")
			}
			expectedRev = *in.ExpectedRevision
		}
		pushApprovals := in.PushApprovals == nil || *in.PushApprovals
		pushFailures := in.PushFailures == nil || *in.PushFailures
		allowNewTopic := in.AllowNewTopic == nil || *in.AllowNewTopic
		binding, err := c.bindBotChannel(ctx, in.Instance, pushApprovals, pushFailures, allowNewTopic, expectedRev)
		if errors.Is(err, runtime.ErrHomeChanged) {
			return nil, &localhost.ManagementError{Code: "revision_conflict", Message: "The Bot session changed. Refresh before choosing again."}
		}
		return binding, err
	case "personal.channel.unbind":
		var in struct {
			Instance         string `json:"instance"`
			ExpectedRevision *int64 `json:"expected_revision"`
		}
		if err := decodeManagement(request, &in, "instance", "expected_revision"); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Instance) == "" {
			return nil, managementInvalid("instance is required")
		}
		expectedRev := int64(-1)
		if in.ExpectedRevision != nil {
			if *in.ExpectedRevision < 0 {
				return nil, managementInvalid("invalid expected_revision")
			}
			expectedRev = *in.ExpectedRevision
		}
		account, owner := "", ""
		if c.channels != nil {
			account, owner, _, _ = c.channels.PairedIdentity(in.Instance)
		}
		if err := c.service.Store.DeleteBotChannelBinding(ctx, in.Instance, account, owner, expectedRev); err != nil {
			if errors.Is(err, runtime.ErrHomeChanged) {
				return nil, &localhost.ManagementError{Code: "revision_conflict", Message: "The Bot session changed. Refresh before choosing again."}
			}
			return nil, err
		}
		return map[string]any{"unbound": in.Instance}, nil
	case "personal.prefs.get":
		if len(request.Fields) != 1 {
			return nil, managementInvalid("personal.prefs.get accepts only operation")
		}
		return c.service.Store.PersonalPrefs(ctx)
	case "personal.prefs.set":
		var in struct {
			CompletionReport *string `json:"completion_report"`
			BusySideReply    *bool   `json:"busy_side_reply"`
			ExpectedRevision *int64  `json:"expected_revision"`
		}
		if err := decodeManagement(request, &in, "completion_report", "busy_side_reply", "expected_revision"); err != nil {
			return nil, err
		}
		if in.CompletionReport == nil && in.BusySideReply == nil {
			return nil, managementInvalid("completion_report or busy_side_reply is required")
		}
		expectedRev := int64(-1)
		if in.ExpectedRevision != nil {
			if *in.ExpectedRevision < 0 {
				return nil, managementInvalid("invalid expected_revision")
			}
			expectedRev = *in.ExpectedRevision
		}
		prefs, err := c.service.Store.UpdatePersonalPrefs(ctx, runtime.PersonalPrefsPatch{
			CompletionReport: in.CompletionReport,
			BusySideReply:    in.BusySideReply,
		}, expectedRev)
		if errors.Is(err, runtime.ErrHomeChanged) {
			return nil, &localhost.ManagementError{Code: "revision_conflict", Message: "Bot preferences changed. Refresh and try again."}
		}
		if errors.Is(err, harness.ErrInvalidInput) {
			return nil, managementInvalid("invalid Bot preferences")
		}
		return prefs, err
	case "session.list":
		if len(request.Fields) != 1 {
			return nil, managementInvalid("session list accepts only operation")
		}
		listed, err := c.service.Store.ListForManagement(ctx, 1001)
		if err != nil {
			return nil, err
		}
		truncated := len(listed) > 1000
		if truncated {
			listed = listed[:1000]
		}
		activity := c.service.Coordinator.Activity()
		sessions := make([]map[string]any, 0, len(listed))
		inventoryBytes := 0
		for _, x := range listed {
			var phase any
			if current, exists := activity.Phases[x.ID]; exists {
				phase = current
			}
			eligible := false
			if c.retention.Enabled && phase == nil {
				eligible, err = c.service.Store.IsCleanupEligible(ctx, x.ID, time.Now().UTC(), c.retention)
				if err != nil {
					return nil, err
				}
			}
			entry := map[string]any{
				"session_id":       x.ID,
				"cwd":              x.CWD,
				"title":            x.Title,
				"updated_at":       x.UpdatedAt.Format(time.RFC3339Nano),
				"model_name":       x.Model,
				"subagent_enabled": x.Subagents,
				"plan_mode":        x.Mode == "plan",
				"approval_mode":    x.ApprovalMode,
				"phase":            phase,
				"cleanup_eligible": eligible,
			}
			encoded, err := json.Marshal(entry)
			if err != nil {
				return nil, err
			}
			if inventoryBytes+len(encoded) > 3<<20 {
				truncated = true
				break
			}
			inventoryBytes += len(encoded)
			sessions = append(sessions, entry)
		}
		return map[string]any{"sessions": sessions, "truncated": truncated}, nil
	case "memory.personal.get", "memory.personal.mutate", "memory.personal.receipt":
		return c.managementPersonalMemory(ctx, request)
	case "memory.session.learning":
		return c.managementSessionLearning(ctx, request)
	case "memory.pending.list", "memory.pending.get", "memory.pending.confirm", "memory.pending.cancel":
		return c.managementPendingMemory(ctx, request)
	case "memory.get", "memory.edit", "memory.delete", "memory.promote":
		return c.managementMemory(ctx, request)
	case "permissions.audit.target", "permissions.audit.list", "permissions.audit.command", "permissions.audit.cleanup", "permissions.audit.clear", "permissions.remembered.list", "permissions.remembered.command", "permissions.remembered.delete", "permissions.remembered.clear":
		return c.managementPermissions(ctx, request)
	case "session.delete":
		if len(request.Fields) != 2 {
			return nil, managementInvalid("session delete requires only session_id")
		}
		id, err := managementID(request.Fields, "session_id")
		if err != nil {
			return nil, err
		}
		alreadyDeleted, err := c.service.DeleteSession(ctx, id)
		if err != nil {
			switch {
			case errors.Is(err, harness.ErrBusy), errors.Is(err, harness.ErrAttachedElsewhere):
				return nil, &localhost.ManagementError{Code: "busy", Message: "session is attached or has background work"}
			case errors.Is(err, harness.ErrReceiptConflict):
				return nil, &localhost.ManagementError{Code: "unresolved_receipts", Message: "reconcile uncertain tool receipts before deleting the session"}
			case errors.Is(err, harness.ErrInvalidInput):
				return nil, managementInvalid("background child sessions cannot be deleted directly")
			default:
				return nil, err
			}
		}
		return map[string]any{"deleted": []string{id}, "already_deleted": alreadyDeleted}, nil
	default:
		return nil, &localhost.ManagementError{Code: "unsupported_operation", Message: fmt.Sprintf("unsupported management operation: %s", request.Operation)}
	}
}
