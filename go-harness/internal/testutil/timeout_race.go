//go:build race

package testutil

import "time"

// IntegrationTimeout bounds the outer wait for a test process or an entire
// SDK scenario. CPU profiles of instrumented SQLite startup show most of a
// short deadline spent in the SQLite VM and Go's pointer checks. The extra
// time is for the test driver only. Keep application deadlines, cancellation
// timers, polling intervals and assertions on elapsed time unchanged.
func IntegrationTimeout(normal time.Duration) time.Duration {
	return min(5*time.Minute, 6*normal)
}
