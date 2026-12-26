package harness

import "errors"

// ErrModelUnavailable classifies transient model/provider transport failures.
// It does not authorize replay of an execution or its completed tool calls.
var ErrModelUnavailable = errors.New("model provider connection unavailable")

// ModelStreamStop is a terminal, non-replayable model failure. Values are
// fixed diagnostic codes, never provider-supplied text.
type ModelStreamStop string

const (
	StopToolInputLoop     ModelStreamStop = "tool_input_loop"
	StopReasoningLoop     ModelStreamStop = "reasoning_loop"
	StopFirstTokenTimeout ModelStreamStop = "first_token_timeout"
	StopProgressTimeout   ModelStreamStop = "progress_timeout"
	StopHeartbeatTimeout  ModelStreamStop = "heartbeat_timeout"
)

func (s ModelStreamStop) Error() string { return "model stream stopped: " + string(s) }
