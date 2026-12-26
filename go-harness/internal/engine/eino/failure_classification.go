package eino

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
)

func toolFailureCode(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errSteered) {
		return "steered"
	}
	if errors.Is(err, harness.ErrCommandUncertain) {
		return "uncertain"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, harness.ErrPermissionDenied) || errors.Is(err, fs.ErrPermission) {
		return "permission"
	}
	var quota *budget.LimitError
	if errors.As(err, &quota) {
		return "quota"
	}
	var classified *harness.ToolFailureError
	if errors.As(err, &classified) {
		switch classified.Code {
		case "network", "permission", "quota", "rate_limit", "remote", "invalid_skill_edit_arguments":
			return classified.Code
		}
	}
	// PathError and LinkError implement net.Error too; that interface alone
	// does not establish a network failure for filesystem operations.
	var pathError *fs.PathError
	var linkError *os.LinkError
	if errors.As(err, &pathError) || errors.As(err, &linkError) {
		return "unknown"
	}
	var network net.Error
	if errors.As(err, &network) {
		return "network"
	}
	return "unknown"
}
