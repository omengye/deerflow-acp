package deerflow

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"

	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
)

func (c *Client) managementPermissions(ctx context.Context, request localhost.ManagementRequest) (any, error) {
	result := map[string]any{}
	var previews bool
	count := len(request.Fields)
	if raw, ok := request.Fields["include_commands"]; ok && (request.Operation == "permissions.remembered.list" || request.Operation == "permissions.remembered.delete") {
		if string(raw) == "null" || json.Unmarshal(raw, &previews) != nil {
			return nil, managementInvalid("invalid command preview flag")
		}
		count--
	}
	switch request.Operation {
	case "permissions.audit.command":
		var seq int64
		if count != 2 || json.Unmarshal(request.Fields["seq"], &seq) != nil || seq < 1 {
			return nil, managementInvalid("audit command requires only seq")
		}
		return c.service.Store.PermissionAuditCommand(ctx, seq, c.audit.Policy())
	case "permissions.remembered.command":
		id, err := managementID(request.Fields, "id")
		if count != 2 || err != nil {
			return nil, managementInvalid("remembered command requires only id")
		}
		return c.service.RememberedCommand(ctx, id)
	case "permissions.audit.target":
		run, err := managementID(request.Fields, "run_id")
		if err != nil || len(request.Fields) != 2 {
			return nil, managementInvalid("audit target requires run_id")
		}
		session, err := c.service.Store.PermissionAuditSession(ctx, run)
		if err != nil {
			return nil, err
		}
		return map[string]any{"session_id": session.ID, "workspace": session.CWD, "title": session.Title, "approval": session.ApprovalMode, "created_ms": session.CreatedAt.UnixMilli(), "updated_ms": session.UpdatedAt.UnixMilli(), "team": session.TeamControlled()}, nil
	case "permissions.audit.list":
		fields := map[string]json.RawMessage{}
		for k, v := range request.Fields {
			switch k {
			case "operation":
				continue
			case "days", "ai_only", "before", "source", "decision", "include_commands":
				fields[k] = v
			default:
				return nil, managementInvalid("unknown permission audit filter")
			}
		}
		var f hr.AuditFilter
		b, err := json.Marshal(fields)
		if err != nil || json.Unmarshal(b, &f) != nil {
			return nil, managementInvalid("invalid permission audit filter")
		}
		page, err := c.service.Store.PermissionAuditPage(ctx, f, c.audit.Policy())
		if errors.Is(err, harness.ErrInvalidInput) {
			return nil, managementInvalid("invalid permission audit filter")
		}
		return page, err
	case "permissions.audit.cleanup", "permissions.audit.clear":
		clear := request.Operation == "permissions.audit.clear"
		var confirmed bool
		if clear && (len(request.Fields) != 2 || json.Unmarshal(request.Fields["confirm"], &confirmed) != nil || !confirmed) || !clear && len(request.Fields) != 1 {
			return nil, managementInvalid("clearing audit history requires explicit confirmation")
		}
		removed, err := c.audit.Prune(ctx, clear)
		return map[string]any{"removed": removed}, err
	case "permissions.remembered.list":
		if count != 1 {
			return nil, managementInvalid("invalid remembered permission list request")
		}
	case "permissions.remembered.delete":
		if count != 2 {
			return nil, managementInvalid("permissions.remembered.delete requires only id")
		}
		id, err := managementID(request.Fields, "id")
		if err != nil {
			return nil, err
		}
		removed, err := c.service.RevokePermissions(ctx, id)
		if err != nil {
			return nil, err
		}
		result["removed"] = removed
	case "permissions.remembered.clear":
		if len(request.Fields) != 1 {
			return nil, managementInvalid("permissions.remembered.clear accepts only operation")
		}
		if _, err := c.service.RevokePermissions(ctx, ""); err != nil {
			return nil, err
		}
	default:
		return nil, managementInvalid("unsupported permissions management operation")
	}
	list := c.service.RememberedPermissions
	if previews {
		list = c.service.RememberedPermissionPreviews
	}
	rules, err := list(ctx)
	if err != nil {
		return nil, err
	}
	result["rules"] = rules

	return result, nil
}
