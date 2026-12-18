package harness

import (
	"fmt"
	"math"
	"time"
)

// ProviderCircuitOpenError reports that an upstream model endpoint is
// temporarily fast-failing after consecutive infrastructure failures.
type ProviderCircuitOpenError struct {
	Model      string
	RetryAfter time.Duration
}

func (e *ProviderCircuitOpenError) Error() string {
	secs := max(1, int(math.Ceil(e.RetryAfter.Seconds())))
	if e.Model != "" {
		return fmt.Sprintf("model provider circuit open for %s; retry after %ds", e.Model, secs)
	}
	return fmt.Sprintf("model provider circuit open; retry after %ds", secs)
}

func (e *ProviderCircuitOpenError) Unwrap() error {
	return ErrModelUnavailable
}

// MCPCircuitOpenError reports that a specific MCP server is temporarily
// fast-failing after consecutive connection or transport failures.
type MCPCircuitOpenError struct {
	Server     string
	RetryAfter time.Duration
}

func (e *MCPCircuitOpenError) Error() string {
	secs := max(1, int(math.Ceil(e.RetryAfter.Seconds())))
	if e.Server != "" {
		return fmt.Sprintf("MCP server %q is temporarily unavailable (circuit open); retry after %ds or use another tool", e.Server, secs)
	}
	return fmt.Sprintf("MCP server is temporarily unavailable (circuit open); retry after %ds", secs)
}
