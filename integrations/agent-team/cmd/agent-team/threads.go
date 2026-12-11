package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"

	"github.com/gofrs/flock"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
)

func (c *cli) threadCommand(ctx context.Context, op string, args []string, in io.Reader) error {
	fs := flag.NewFlagSet("task "+op, flag.ContinueOnError)
	var change store.ThreadChange
	change.Op = op
	withStatus := fs.Bool("with-status", false, "include the coordinator's service lock state")
	fs.StringVar(&change.Expected, "expected", "", "expected conversation version")
	key := fs.String("request-id", "", "stable submission ID")
	thread := fs.String("thread", "", "existing conversation root")
	fs.StringVar(&change.TeamID, "team", "", "owning team ID")
	fs.StringVar(&change.RunID, "run", "", "turn ID")
	fs.StringVar(&change.Title, "title", "", "new display title")
	fs.IntVar(&change.Index, "index", -1, "step index")
	fs.IntVar(&change.Attempt, "attempt", 0, "expected attempt")
	if err := fs.Parse(args); err != nil {
		return err
	}
	enc := json.NewEncoder(c.out)
	if op == "threads" {
		threads, err := c.st.Threads(ctx)
		if err != nil {
			return err
		}
		if *withStatus {
			lock := flock.New(c.cfg.Database + ".service-lock")
			defer lock.Close()
			idle, err := lock.TryRLock()
			if err != nil {
				return err
			}
			if idle {
				if err = lock.Unlock(); err != nil {
					return err
				}
			}
			return enc.Encode(map[string]any{"threads": threads, "running": !idle})
		}
		return enc.Encode(threads)
	}
	if fs.NArg() != 1 {
		return errors.New("one team or thread ID required")
	}
	switch op {
	case "collaborate":
		data, err := io.ReadAll(io.LimitReader(in, 1<<20+1))
		if err != nil {
			return err
		}
		if len(data) > 1<<20 {
			return errors.New("request exceeds 1 MiB")
		}
		var request store.CollaborationRequest
		if err = json.Unmarshal(data, &request); err != nil {
			return err
		}
		root, err := c.st.Collaborate(ctx, fs.Arg(0), *thread, *key, request, c.cfg.GrantKey)
		if err != nil {
			return err
		}
		return enc.Encode(map[string]string{"root": root})
	case "timeline":
		turns, err := c.st.Timeline(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		return enc.Encode(turns)
	default:
		change.Thread = fs.Arg(0)
		return c.st.ChangeThread(ctx, change, c.cfg.GrantKey)
	}
}
