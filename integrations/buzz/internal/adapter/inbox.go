package adapter

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Wakeups coalesce. SQLite owns the messages, including when a worker is busy.
func wake(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

type subscriptionInbox struct {
	app      *App
	started  int64
	receipts chan struct{}
	tasks    chan struct{}
	discover chan struct{}
	repair   chan struct{}
	live     atomic.Bool
}

func (a *App) runSubscriptionInbox(ctx context.Context, started int64) error {
	r := &subscriptionInbox{app: a, started: started, receipts: make(chan struct{}, 1), tasks: make(chan struct{}, 1), discover: make(chan struct{}, 1), repair: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Go(func() { r.runStage(ctx, r.receipts, awaitingReceipt) })
	workers.Go(func() { r.runStage(ctx, r.tasks, readyForModel) })
	defer func() { cancel(); workers.Wait() }()
	r.receive(ctx)
	return nil
}

func (r *subscriptionInbox) runStage(ctx context.Context, signal <-chan struct{}, stage string) {
	for ctx.Err() == nil {
		batch, err := r.app.State.pending(stage)
		if err == nil {
			if stage == awaitingReceipt {
				err = r.finishReceipts(ctx, batch)
			} else {
				err = r.app.processMessages(ctx, batch)
			}
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("Buzz inbox worker will retry", "receipt_worker", stage == awaitingReceipt, "category", category(err))
		}
		if err == nil && len(batch) == 100 {
			continue
		}
		// Empty healthy queues sleep until the next committed message. A partial
		// batch may contain a retained reply or a task waiting for a retry.
		var retry <-chan time.Time
		if err != nil || len(batch) > 0 {
			retry = time.After(seconds(r.app.Config.Adapter.PollInterval))
		}
		select {
		case <-ctx.Done():
			return
		case <-signal:
		case <-retry:
		}
	}
}

func (r *subscriptionInbox) finishReceipts(ctx context.Context, batch []Pending) error {
	for _, m := range batch {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.app.Config.Buzz.Acknowledgement.Enabled && r.app.Config.eligible(m.Message) {
			r.app.acknowledge(ctx, m.ID)
		}
		if err := r.app.State.finishReceipt(ctx, m.Key); err != nil {
			return err
		}
		wake(r.tasks)
	}
	return nil
}

func (r *subscriptionInbox) receive(ctx context.Context) {
	a := r.app
	discovery := time.NewTicker(time.Minute)
	fallback := time.NewTicker(seconds(a.Config.Adapter.PollInterval))
	reconcile := time.NewTicker(10 * time.Minute)
	defer discovery.Stop()
	defer fallback.Stop()
	defer reconcile.Stop()
	var channels []Channel
	firstSeenSince := make(map[string]int64)
	lastDiscovery := r.started
	failedScans := make(map[string]bool)
	var stop context.CancelFunc
	var done chan struct{}
	stopStream := func() {
		if stop != nil {
			stop()
			<-done
			stop = nil
		}
	}
	defer stopStream()
	refresh, scan := true, true
	for ctx.Err() == nil {
		if refresh {
			discoveryStarted := time.Now().Unix()
			current, err := a.Buzz.Channels(ctx)
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("Buzz channel discovery will retry", "category", category(err))
				}
			} else {
				if stop == nil || !slices.Equal(current, channels) {
					floors := make(map[string]int64, len(current))
					for _, ch := range current {
						floor, known := firstSeenSince[ch.ID]
						if !known {
							floor = lastDiscovery
							if stop != nil && !ch.DM {
								floor = discoveryStarted
							}
						}
						floors[ch.ID] = floor
					}
					firstSeenSince = floors
					clear(failedScans)
					stopStream()
					channels = current
					socketCtx, cancel := context.WithCancel(ctx)
					stop = cancel
					done = make(chan struct{})
					go func(snapshot []Channel, finished chan struct{}) {
						defer close(finished)
						r.maintainStream(socketCtx, snapshot)
					}(current, done)
					scan = true
				}
				lastDiscovery = discoveryStarted
			}
		}
		if scan || len(failedScans) > 0 {
			for _, ch := range channels {
				if !scan && !failedScans[ch.ID] {
					continue
				}
				if ctx.Err() != nil {
					return
				}
				floor := firstSeenSince[ch.ID]
				admitted, err := a.pollChannel(ctx, ch, &floor)
				if err != nil {
					failedScans[ch.ID] = true
					if ctx.Err() == nil {
						slog.Warn("Buzz history scan will retry", "category", category(err))
					}
					continue
				}
				delete(failedScans, ch.ID)
				if len(admitted) > 0 {
					slog.Info("Buzz messages admitted from history", "count", len(admitted))
					wake(r.receipts)
				}
			}
		}
		refresh, scan = false, false
		select {
		case <-ctx.Done():
			return
		case <-r.discover:
			refresh = true
		case <-discovery.C:
			refresh = true
		case <-r.repair:
			scan = true
		case <-reconcile.C:
			scan = true
		case <-fallback.C:
			if !r.live.Load() {
				refresh, scan = true, true
			}
		}
	}
}
