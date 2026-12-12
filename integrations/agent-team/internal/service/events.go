package service

import (
	"context"
)

// feedPage bounds one read of the change feed.
const feedPage = 500

// dispatch reads the change feed after cursor and wakes the workers whose job
// or task changed. It reports whether more events are waiting and whether
// any arrived, which may mean new work.
func (s *Service) dispatch(ctx context.Context, cursor *int64) (more, changed bool, err error) {
	events, err := s.store.Events(ctx, "", "", *cursor, feedPage)
	if err != nil || len(events) == 0 {
		return false, false, err
	}
	*cursor = events[len(events)-1].Seq
	s.mu.Lock()
	for _, e := range events {
		for _, id := range []string{e.JobID, e.Root} {
			for ch := range s.watchers[id] {
				notify(ch)
			}
		}
	}
	s.mu.Unlock()
	for _, e := range events {
		s.publishEvent(StreamEvent{
			Type:   "state_changed",
			TeamID: e.TeamID,
			Root:   e.Root,
			JobID:  e.JobID,
			Status: e.Status,
			At:     e.At,
		})
	}
	return len(events) == feedPage, true, nil
}

// watch wakes a worker when its job or task changes. A worker registers
// before it reads its job, so no change between the two is missed.
func (s *Service) watch(jobID, root string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	for _, id := range []string{jobID, root} {
		if s.watchers[id] == nil {
			s.watchers[id] = map[chan struct{}]bool{}
		}
		s.watchers[id][ch] = true
	}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, id := range []string{jobID, root} {
			delete(s.watchers[id], ch)
			if len(s.watchers[id]) == 0 {
				delete(s.watchers, id)
			}
		}
	}
}

// wakeAll wakes every worker, such as when serve stops.
func (s *Service) wakeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, set := range s.watchers {
		for ch := range set {
			notify(ch)
		}
	}
}

// signal asks the scheduler for a pass, such as when a worker ends.
func (s *Service) signal() { notify(s.wake) }

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
