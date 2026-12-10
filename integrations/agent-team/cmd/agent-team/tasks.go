package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// Exit codes of send --wait, wait and retry --wait, so scripts can tell the
// outcome of a task apart from a usage error (1).
const (
	exitFailed         = 3
	exitCancelled      = 4
	exitApproval       = 5
	exitBlocked        = 6
	exitTimeout        = 7
	exitHistoryExpired = 8
)

// exitError ends the program with a code after its message, if any.
type exitError struct {
	code int
	msg  string
}

func (e exitError) Error() string { return e.msg }

// pollEvery bounds how quickly wait and watch notice a change. Every change
// writes an event, so between changes a poll reads only the newest event
// number. (SQLite's data_version would miss commits made on the reader's own
// connection.)
var pollEvery = 200 * time.Millisecond

// waitTask follows a task until it finishes or needs the user, printing its
// progress to stderr and its answer to stdout.
func (c *cli) waitTask(ctx context.Context, root string, timeout time.Duration) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	names := map[string]string{}
	var cursor, seen int64 = 0, -1
	for {
		v, err := c.st.LastEvent(ctx)
		if err != nil && ctx.Err() == nil {
			return err
		}
		if v != seen && ctx.Err() == nil {
			seen = v
			events, err := c.st.Events(ctx, "", root, cursor, 500)
			if err != nil {
				return err
			}
			for _, e := range events {
				cursor = e.Seq
				c.progress(ctx, e, names)
			}
			task, err := c.st.Task(ctx, root)
			if err != nil {
				return err
			}
			if done, err := c.report(ctx, task); done {
				return err
			}
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return exitError{exitTimeout, "still running; continue with: agent-team wait " + short(root)}
			}
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

func reportExpired(t team.Task) error {
	msg := "task " + short(t.Root) + " history expired. The answer is no longer retained"
	switch t.Status {
	case team.StatusCompleted:
		fmt.Fprintln(os.Stderr, msg+" (completed)")
		return nil
	case team.StatusFailed:
		return exitError{exitFailed, msg + " (failed)"}
	case team.StatusCancelled:
		return exitError{exitCancelled, msg + " (cancelled)"}
	default:
		return exitError{exitHistoryExpired, msg + " (final task status unavailable)"}
	}
}

// report prints a task that needs no more waiting and returns its exit error.
func (c *cli) report(ctx context.Context, t team.Task) (bool, error) {
	if t.HistoryExpired {
		return true, reportExpired(t)
	}
	switch t.Status {
	case team.StatusWaitingInput:
		for _, j := range t.Waiting {
			if j.ScopeID != "" {
				fmt.Fprintf(os.Stderr, "job %s needs approval: agent-team task approve %s --version %d --option ID | --reject\n", short(j.ID), short(j.ID), j.ApprovalVersion)
			} else {
				fmt.Fprintf(os.Stderr, "job %s needs approval: agent-team approve %s --option ID | --reject\n", short(j.ID), short(j.ID))
			}
			if j.Permission != "" {
				fmt.Fprintf(os.Stderr, "  request: %s\n", oneLine(j.Permission))
			}
		}
		return true, exitError{exitApproval, "after deciding, continue with: agent-team wait " + short(t.Root)}
	case team.StatusBlocked:
		for _, j := range t.Blocked {
			fmt.Fprintf(os.Stderr, "job %s is blocked: %s\n", short(j.ID), j.Error)
		}
		return true, exitError{exitBlocked, "restart serve after resolving it, or cancel the job"}
	case team.StatusRunning, team.StatusCancelling:
		return false, nil
	}
	if t.Answer == nil {
		return true, exitError{exitFailed, "the task ended without an answer"}
	}
	answer, err := c.st.Output(ctx, t.Answer.ID)
	if errors.Is(err, store.ErrNotFound) {
		// Retention can commit between reading the task and reading its output.
		if archived, lookupErr := c.st.Task(ctx, t.Root); lookupErr == nil && archived.HistoryExpired {
			return true, reportExpired(archived)
		}
	}
	if err != nil {
		return true, err
	}
	if answer != "" {
		fmt.Fprintln(c.out, answer)
	}
	switch t.Status {
	case team.StatusCompleted:
		return true, nil
	case team.StatusCancelled:
		return true, exitError{exitCancelled, "the task was cancelled"}
	}
	msg := "the task failed"
	if t.Answer.Error != "" {
		msg += ": " + t.Answer.Error
	}
	return true, exitError{exitFailed, msg + "\nretry with: agent-team retry " + short(t.Answer.ID)}
}

func (c *cli) progress(ctx context.Context, e team.Event, names map[string]string) {
	switch e.Kind {
	case team.EventJob:
		j, err := c.st.Job(ctx, e.JobID)
		if err != nil {
			return
		}
		from := "user"
		if j.SourceMemberID != "" {
			from = c.memberName(ctx, j.TeamID, j.SourceMemberID, names)
		}
		fmt.Fprintf(os.Stderr, "%s  %s %s  %s → %s  %s\n", e.At.Local().Format("15:04:05"), short(j.ID), j.Kind, from, c.memberName(ctx, j.TeamID, j.MemberID, names), e.Status)
	default:
		fmt.Fprintf(os.Stderr, "%s  team %s %s\n", e.At.Local().Format("15:04:05"), e.Kind, e.Status)
	}
}

func (c *cli) memberName(ctx context.Context, teamID, id string, names map[string]string) string {
	if n, ok := names[teamID+"/"+id]; ok {
		return n
	}
	members, _ := c.st.AllMembers(ctx, teamID)
	for _, m := range members {
		names[teamID+"/"+m.ID] = m.Name
	}
	if n, ok := names[teamID+"/"+id]; ok {
		return n
	}
	return short(id)
}

func (c *cli) wait(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	timeout := fs.Duration("timeout", 0, "give up after this long (exit 7); 0 waits until the task needs you")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("wait needs JOB")
	}
	root, err := c.st.WaitRoot(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	return c.waitTask(ctx, root, *timeout)
}

// watch prints the change feed until interrupted.
func (c *cli) watch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	from := fs.Int64("from", -1, "start after this event number (default: only new events)")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	teamID := ""
	if fs.NArg() > 0 {
		t, err := c.findTeam(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		teamID = t.ID
	}
	cursor := *from
	if cursor < 0 {
		last, err := c.st.LastEvent(ctx)
		if err != nil {
			return err
		}
		cursor = last
	}
	names := map[string]string{}
	var seen int64 = -1
	for {
		if v, err := c.st.LastEvent(ctx); err == nil && v != seen {
			seen = v
			events, err := c.st.Events(ctx, teamID, "", cursor, 500)
			if err != nil {
				return err
			}
			for _, e := range events {
				cursor = e.Seq
				c.progressTo(ctx, e, names)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pollEvery):
		}
	}
}

// progressTo prints one event line to the command's output.
func (c *cli) progressTo(ctx context.Context, e team.Event, names map[string]string) {
	line := e.Kind + " " + e.Status
	if e.Kind == team.EventJob {
		if j, err := c.st.Job(ctx, e.JobID); err == nil {
			from := "user"
			if j.SourceMemberID != "" {
				from = c.memberName(ctx, j.TeamID, j.SourceMemberID, names)
			}
			line = fmt.Sprintf("%s %s  %s → %s  %s", short(j.ID), j.Kind, from, c.memberName(ctx, j.TeamID, j.MemberID, names), e.Status)
		}
	}
	fmt.Fprintf(c.out, "#%d %s  %s\n", e.Seq, e.At.Local().Format("15:04:05"), line)
}

func (c *cli) retry(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("retry", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "retry even though the failed attempt started tools")
	wait := fs.Bool("wait", false, "wait for the task to finish")
	timeout := fs.Duration("timeout", 0, "with --wait, give up after this long")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	orig, err := c.job(ctx, fs.Args(), "retry")
	if err != nil {
		return err
	}
	if orig.ToolsUsed && !*yes {
		return fmt.Errorf("the failed attempt of job %s started tools, so retrying may repeat their effects; check them first (agent-team result %s), then rerun with --yes", short(orig.ID), short(orig.ID))
	}
	j, created, err := c.st.Retry(ctx, orig.ID)
	if err != nil {
		return err
	}
	if created {
		fmt.Fprintf(c.out, "job %s queued (retry of %s)\n", j.ID, short(orig.ID))
	} else {
		fmt.Fprintf(c.out, "job %s already retries %s: %s\n", j.ID, short(orig.ID), j.Status)
	}
	if *wait {
		return c.waitTask(ctx, j.Root, *timeout)
	}
	return nil
}

func (c *cli) updateTeam(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("team update", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	name := fs.String("name", "", "new team name")
	goal := fs.String("goal", "", "new shared goal; members see it from their next job")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("team update needs TEAM [--name N] [--goal G]")
	}
	var newName, newGoal *string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "name":
			newName = name
		case "goal":
			newGoal = goal
		}
	})
	if newName == nil && newGoal == nil {
		return errors.New("team update needs --name or --goal")
	}
	t, err := c.findTeam(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	if t, err = c.st.UpdateTeam(ctx, t.ID, newName, newGoal); err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(c.out).Encode(t)
	}
	fmt.Fprintf(c.out, "team %s updated: %s\n", t.ID, t.Name)
	return nil
}

func (c *cli) result(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("result", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print the job and its full answer as JSON")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	j, err := c.job(ctx, fs.Args(), "result")
	if err != nil {
		return err
	}
	answer, err := c.st.Output(ctx, j.ID)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(c.out)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		return enc.Encode(struct {
			team.Job
			Output string `json:"output,omitempty"`
		}{j, answer})
	}
	names := map[string]string{}
	from := "user"
	if j.SourceMemberID != "" {
		from = c.memberName(ctx, j.TeamID, j.SourceMemberID, names)
	}
	fmt.Fprintf(c.out, "job %s  %s  %s → %s  %s\n", j.ID, j.Kind, from, c.memberName(ctx, j.TeamID, j.MemberID, names), j.Status)
	if j.RetryOf != "" {
		fmt.Fprintf(c.out, "retry of %s\n", short(j.RetryOf))
	}
	if j.Error != "" {
		fmt.Fprintf(c.out, "note: %s\n", j.Error)
	}
	if j.ToolsUsed && team.Terminal(j.Status) && j.Status != team.StatusCompleted {
		fmt.Fprintln(c.out, "the run started tools before it ended; check their effects before retrying")
	}
	if answer != "" {
		fmt.Fprintf(c.out, "\n%s\n", answer)
	}
	return nil
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
