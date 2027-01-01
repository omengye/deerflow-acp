package host

import (
	"context"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type testGoalStore struct {
	attempt     harness.GoalAttempt
	evaluations []harness.GoalEvaluation
}

func (s *testGoalStore) GoalForRun(context.Context, harness.RunRequest) (*harness.GoalAttempt, error) {
	a := s.attempt
	return &a, nil
}
func (s *testGoalStore) RecordGoalEvaluation(_ context.Context, _ harness.RunRequest, a harness.GoalAttempt, v harness.GoalEvaluation, p string, continued bool) error {
	s.evaluations = append(s.evaluations, v)
	s.attempt = a
	s.attempt.LastProgress = p
	if continued {
		s.attempt.Continuations++
	}
	return nil
}
func goalStore() *testGoalStore {
	return &testGoalStore{attempt: harness.GoalAttempt{Goal: harness.Goal{ID: "goal-1", Objective: "Inspect the workspace and report verified results", Status: "active"}}}
}
