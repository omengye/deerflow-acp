package eino

import (
	"errors"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func safePreparationError(err error) string {
	var arguments *harness.SkillEditArgumentError
	if errors.As(err, &arguments) {
		return arguments.Error()
	}
	var availability *harness.SkillAvailabilityError
	if errors.As(err, &availability) {
		return availability.Error()
	}
	switch {
	case errors.Is(err, harness.ErrPermissionDenied):
		return "Target or operation is not authorized."
	case errors.Is(err, harness.ErrSkillConflict):
		return "The installed baseline changed; start a new ordinary turn."
	case errors.Is(err, harness.ErrInvalidInput):
		return "Invalid edit arguments, file format, match count or credential-bearing content."
	case errors.Is(err, harness.ErrNotFound):
		return "Installed skill or edit ID not found."
	default:
		return "Host could not verify the request; no application was attempted."
	}
}
