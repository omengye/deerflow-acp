//go:build !race

package testutil

import "time"

// IntegrationTimeout preserves the normal integration test deadline.
func IntegrationTimeout(normal time.Duration) time.Duration {
	return normal
}
