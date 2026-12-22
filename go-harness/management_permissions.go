package deerflow

import (
	"context"

	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
)

func (c *Client) managementPermissions(ctx context.Context, request localhost.ManagementRequest) (any, error) {
	result := map[string]any{}
	switch request.Operation {
	case "permissions.remembered.list":
		if len(request.Fields) != 1 {
			return nil, managementInvalid("permissions.remembered.list accepts only operation")
		}
	case "permissions.remembered.delete":
		if len(request.Fields) != 2 {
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
	rules, err := c.service.RememberedPermissions(ctx)
	if err != nil {
		return nil, err
	}
	result["rules"] = rules
	return result, nil
}
