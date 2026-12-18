package deerflow

import (
	"context"

	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
)

func (c *Client) managementPermissions(_ context.Context, request localhost.ManagementRequest) (any, error) {
	switch request.Operation {
	case "permissions.remembered.list":
		if len(request.Fields) != 1 {
			return nil, managementInvalid("permissions.remembered.list accepts only operation")
		}
		return map[string]any{"rules": c.service.RememberedPermissions()}, nil
	case "permissions.remembered.delete":
		if len(request.Fields) != 2 {
			return nil, managementInvalid("permissions.remembered.delete requires only id")
		}
		id, err := managementID(request.Fields, "id")
		if err != nil {
			return nil, err
		}
		removed := c.service.RevokePermissions(id)
		return map[string]any{"removed": removed, "rules": c.service.RememberedPermissions()}, nil
	case "permissions.remembered.clear":
		if len(request.Fields) != 1 {
			return nil, managementInvalid("permissions.remembered.clear accepts only operation")
		}
		c.service.RevokePermissions("")
		return map[string]any{"rules": c.service.RememberedPermissions()}, nil
	default:
		return nil, managementInvalid("unsupported permissions management operation")
	}
}
