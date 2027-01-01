package deerflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestBuiltinEngineNoProgress(t *testing.T) {
	for _, engine := range []string{EngineADK, EngineEino} {
		t.Run(engine, func(t *testing.T) {
			ctx := t.Context()
			cwd := t.TempDir()
			if err := os.WriteFile(filepath.Join(cwd, "evidence.txt"), []byte("stable evidence"), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, calls := engineTestConfig(t, func(n int, body string) (string, string) {
				if n > 5 {
					if n != 6 || strings.Contains(body, "Progress warning:") || !strings.Contains(body, "new direction") || !strings.Contains(body, "stable evidence") {
						t.Errorf("follow-up %d retained warning or lost evidence", n)
					}
					return `{"role":"assistant","content":"done"}`, "stop"
				}
				if strings.Contains(body, "Progress warning:") != (n >= 4) {
					t.Errorf("incorrect progress warning on request %d", n)
				}
				return fmt.Sprintf(`{"role":"assistant","tool_calls":[{"index":0,"id":"read-%d","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"evidence.txt\"}"}}]}`, n), "tool_calls"
			})
			cfg.NewSessionEngine = engine
			c := openEngineTest(t, cfg)
			defer c.Close()
			sess, err := c.NewSession(ctx, cwd)
			if err != nil {
				t.Fatal(err)
			}
			warned := 0
			run := func(text string) (harness.RunResult, error) {
				return c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: text}}, func(_ context.Context, e harness.RunEvent) error {
					if e.Kind == "no_progress" {
						warned++
					}
					return nil
				}, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
					return harness.AllowOnce, nil
				})
			}
			r, err := run("look for evidence")
			if !errors.Is(err, harness.ErrNoProgress) || r.Limit != "no_progress" || warned != 1 || calls.Load() != 5 {
				t.Fatalf("stop limit=%q event count=%d calls=%d err=%v", r.Limit, warned, calls.Load(), err)
			}
			r, err = run("new direction")
			if err != nil || r.StopReason != "end_turn" || calls.Load() != 6 {
				t.Fatalf("followup=%+v calls=%d err=%v", r, calls.Load(), err)
			}
		})
	}
}
