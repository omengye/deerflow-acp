package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	hostengine "github.com/omengye/deerflow-acp/go-harness/internal/engine/host"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
)

func memorySleepMode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("DEERFLOW_MEMORY_SLEEP"))) {
	case "", "auto", "preview":
		return "preview"
	case "archive":
		return "archive"
	default:
		return "off"
	}
}

func memoryExtractorFor(ctx context.Context, cfg Config) (*hostengine.MemoryExtractor, error) {
	return hostengine.NewMemoryExtractor(ctx, hostengine.Config{
		AuxiliaryModel: cfg.AuxiliaryModel, Models: cfg.Models, ModelRoutes: cfg.ModelRoutes,
		ProviderOwnsKey: cfg.ProviderOwnsKey, API: cfg.API, Network: cfg.Network,
		Provider: cfg.Provider, APIKey: cfg.APIKey, BaseURL: cfg.BaseURL, Model: cfg.Model,
		OutputTokenParameter: cfg.OutputTokenParameter,
	})
}

func (c *Client) startMemoryWorker(ctx context.Context, cfg Config) error {
	c.memoryWorkerMu.Lock()
	defer c.memoryWorkerMu.Unlock()
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return harness.ErrInvalidInput
	}
	if c.memoryDone != nil {
		select {
		case <-c.memoryDone:
		default:
			return nil
		}
	}
	extract, err := memoryExtractorFor(ctx, cfg)
	if err != nil {
		return err
	}
	c.memoryExtractor.Store(extract)
	workerCtx, cancel := context.WithCancel(context.Background())
	c.memoryCancel, c.memoryDone = cancel, make(chan struct{})
	done := c.memoryDone
	c.service.Memory.SetExtractionWorkerRunning(true)
	go func() {
		defer close(done)
		defer c.service.Memory.SetExtractionWorkerRunning(false)
		sleepMode := memorySleepMode()
		sleepEnabled := sleepMode == "preview" || sleepMode == "archive"
		var nextSleepCheck time.Time
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-workerCtx.Done():
				return
			case <-ticker.C:
			}
			j, err := c.service.Memory.ClaimJob(workerCtx)
			if errors.Is(err, harness.ErrNotFound) {
				// Sleep work is due at minute granularity. Avoid opening a
				// second SQLite transaction every second on idle desktops.
				if sleepEnabled && !time.Now().Before(nextSleepCheck) {
					nextSleepCheck = time.Now().Add(10 * time.Second)
					step, stop := context.WithTimeout(workerCtx, 2*time.Second)
					err = c.service.Memory.SleepStep(step, time.Now(), sleepMode == "archive")
					stop()
					if err != nil && workerCtx.Err() == nil {
						slog.Warn("memory sleep deferred")
					}
				}
				continue
			}
			if err != nil {
				slog.Warn("memory worker admission unavailable")
				continue
			}
			currentExtract := c.memoryExtractor.Load()
			if currentExtract == nil {
				currentExtract = extract
			}
			if err = c.processMemoryJob(workerCtx, currentExtract, j); err != nil && workerCtx.Err() == nil {
				slog.Warn("memory job requires retry or reconciliation", "job_id", j.ID)
			} else if err == nil && sleepEnabled {
				if err = c.service.Memory.ScheduleSleep(workerCtx, j.ID, time.Now()); err != nil && workerCtx.Err() == nil {
					slog.Warn("memory sleep scheduling deferred")
				}
			}
		}
	}()
	return nil
}

// One invocation owns exactly one claim and at most one HTTP dispatch. Retries
// are persisted queue transitions and always receive a new budget reservation.
func (c *Client) processMemoryJob(ctx context.Context, extract *hostengine.MemoryExtractor, j memory.Job) (err error) {
	callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	done := make(chan struct{})
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		interval := min(5*time.Second, c.budgets.HeartbeatInterval())
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				probe, stop := context.WithTimeout(context.Background(), 5*time.Second)
				e := c.service.Memory.HeartbeatJob(probe, j)
				if e == nil {
					e = c.budgets.TaskTreeRootStopped(probe, j.RootBudgetID)
				}
				stop()
				if e != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		close(done)
		<-joined
		if err != nil {
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			// A failed cleanup leaves the running lease for durable recovery.
			_ = c.service.Memory.AbortJob(cleanup, j, err)
		}
	}()
	result := j.Result
	if result == "" {
		payload, e := json.Marshal(map[string]string{"user": j.Text})
		if e != nil {
			return e
		}
		req, e := extract.Prepare(memory.ExtractionInstruction, string(payload))
		if e != nil {
			return e
		}
		grant, e := c.service.Memory.ReserveJobCall(callCtx, j, req.Digest, req.InputTokens, 1024)
		if e != nil {
			return e
		}
		first, e := c.service.Memory.DispatchJobCall(callCtx, j, grant)
		if e != nil {
			return e
		}
		if !first {
			return budget.ErrUnknown
		}
		response := extract.Stream(callCtx, req, grant.MaxOutputTokens)
		// Join provider I/O before closing the attempt, even if Close cancelled ctx.
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if e = c.service.Memory.SaveJobResponse(cleanup, j, response); e != nil {
			return e
		}
		if e = c.service.Memory.SettleJobResponse(cleanup, j); e != nil {
			return e
		}
		if !response.Complete {
			return budget.ErrUnknown
		}
		if response.ErrorCode != "" {
			return nil
		}
		if _, e = memory.ParseAttributes(response.Raw, j.Text); e != nil {
			return nil
		}
		result = response.Raw
	}
	return c.service.Memory.ApplyJob(callCtx, j, result)
}
