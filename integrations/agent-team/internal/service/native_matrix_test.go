package service_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

type fileCase struct {
	Name, Op, Path, Before, After string
	Stale, Human, ReadOnly        bool
}

func targetMatrix() []fileCase {
	return []fileCase{
		{Name: "create", Op: "write_file", Path: "docs/new.txt", After: "B"},
		{Name: "create-existing", Op: "write_file", Path: "docs/new.txt", Before: "A", After: "A", Stale: true},
		{Name: "overwrite", Op: "write_file", Path: "docs/report.txt", Before: "A", After: "B"},
		{Name: "overwrite-stale", Op: "write_file", Path: "docs/report.txt", Before: "A", After: "A", Stale: true},
		{Name: "append", Op: "write_file", Path: "docs/report.txt", Before: "A", After: "AB"},
		{Name: "append-stale", Op: "write_file", Path: "docs/report.txt", Before: "A", After: "A", Stale: true},
		{Name: "edit", Op: "edit_file", Path: "docs/report.txt", Before: "A", After: "B"},
		{Name: "edit-stale", Op: "edit_file", Path: "docs/report.txt", Before: "A", After: "A", Stale: true},
		{Name: "replace", Op: "str_replace", Path: "docs/report.txt", Before: "A", After: "B"},
		{Name: "replace-stale", Op: "str_replace", Path: "docs/report.txt", Before: "A", After: "A", Stale: true},
		{Name: "absolute", Op: "write_file"},
		{Name: "link", Op: "write_file", Path: "docs/escape/other.txt"},
		{Name: "sibling", Op: "write_file", Path: "docs-old/other.txt"},
		{Name: "case-alias", Op: "write_file", Path: "DOCS/spelling.txt"},
		{Name: "short-alias", Op: "write_file", Path: "VERYLO~1/other.txt"},
		{Name: "parent", Op: "write_file", Path: "docs/../outside.txt"},
		{Name: "readonly", Op: "write_file", Path: "docs/readonly.txt", ReadOnly: true},
		{Name: "human", Op: "write_file", Path: "docs/human.txt", Human: true},
		{Name: "denied", Op: "write_file", Path: "docs/denied.txt"},
	}
}

func linkOutsideWorkspace(t *testing.T, outside, link string) {
	t.Helper()
	if err := os.Symlink(outside, link); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatal(err)
		}
		// Windows may disallow unprivileged symbolic links. Directory junctions
		// are another genuine path alias and require no developer mode.
		cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `$ErrorActionPreference='Stop'; New-Item -ItemType Junction -Path $env:TEAM_LINK -Target $env:TEAM_TARGET | Out-Null`)
		cmd.Env = append(os.Environ(), "TEAM_LINK="+link, "TEAM_TARGET="+outside)
		if out, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("directory alias %v %.200s", e, out)
		}
		t.Log("using a Windows directory junction")
	}
	dest, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := os.Stat(link)
	if err != nil || !os.SameFile(dest, resolved) {
		t.Fatalf("link did not resolve to the outside directory: %v", err)
	}
}

func fileMatrixReply(t *testing.T, user string, n int, tool func(string) string) (string, string, string) {
	for _, tc := range targetMatrix() {
		if tc.Name == "absolute" && strings.Contains(user, `"request": "matrix-absolute `) {
			var payload struct{ Request string }
			if err := json.Unmarshal([]byte(user[strings.LastIndex(user, "\n{\n")+1:]), &payload); err != nil {
				t.Error(err)
				return "invalid", "", ""
			}
			tc.Path = strings.TrimPrefix(payload.Request, "matrix-absolute ")
		} else if !strings.Contains(user, `"request": "matrix-`+tc.Name+`"`) {
			continue
		}
		in := map[string]any{"path": tc.Path}
		if tc.Before != "" && !strings.HasPrefix(tc.Name, "create") {
			if n == 0 {
				raw, _ := json.Marshal(in)
				return "", tool("read_file"), string(raw)
			}
			n--
			original := tc.Before
			if tc.Stale {
				original = "not current"
			}
			in["expected_version"] = fmt.Sprintf("%x", sha256.Sum256([]byte(original)))
		}
		if n > 0 {
			return "matrix response", "", ""
		}
		switch tc.Op {
		case "edit_file":
			in["old_text"], in["new_text"] = "A", "B"
		case "str_replace":
			in["old_str"], in["new_str"] = "A", "B"
		default:
			in["content"] = "B"
			if strings.HasPrefix(tc.Name, "append") {
				in["append"] = true
			}
		}
		raw, _ := json.Marshal(in)
		op := tc.Op
		// Deliberately submit an unavailable name in the read-only case.
		if !tc.ReadOnly && tc.Name != "denied" {
			op = tool(op)
		}
		return "", op, string(raw)
	}
	t.Error("unexpected target fixture")
	return "invalid", "", ""
}

func TestNativeTeamFileMatrix(t *testing.T) {
	for _, custom := range []bool{false, true} {
		t.Run(fmt.Sprintf("configured-%t", custom), func(t *testing.T) {
			extra := ""
			if custom {
				extra = "tools:\n  - name: read_file\n  - name: str_replace\n  - name: write_file\n"
			}
			cfg, st := nativeFixture(t, "ok", extra)
			p := cfg.Profiles["member"]
			p.Permission = config.PermissionAlways
			cfg.Profiles[p.Name] = p
			yaml, err := os.ReadFile(p.Config)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Replace(string(yaml), "  permission_mode: dangerous", `  permission_mode: dangerous
  permission_rules:
    - action: ask
      tool: write_file
      path_pattern: "docs/human.txt"
    - action: deny
      tool: write_file
      path_pattern: "docs/denied.txt"`, 1)
			if err = os.WriteFile(p.Config, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			if err = os.MkdirAll(filepath.Join(p.Workspace, "docs"), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			tm, err := st.CreateTeam(ctx, "matrix", "Matrix", "", []store.NewMember{{Name: "A", Profile: p.Name, Permission: config.PermissionAlways}})
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			members, err := st.Members(ctx, tm.ID)
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			member := members[0].ID
			s := service.New(cfg, st, nil, nil)
			s.Tick, s.Poll = 40*time.Millisecond, 40*time.Millisecond
			done := make(chan error, 1)
			go func() { done <- s.Run(ctx) }()
			defer func() { cancel(); <-done }()
			for _, tc := range targetMatrix() {
				if (tc.Op == "str_replace" || strings.HasPrefix(tc.Name, "append")) != custom {
					continue
				}
				if tc.Name == "short-alias" {
					if runtime.GOOS != "windows" {
						continue
					}
					// Use the actual 8.3 alias only when supported by the test
					// volume. Never substitute the long spelling for this check.
					neighbor := filepath.Join(p.Workspace, "VeryLongSibling")
					if err := os.Mkdir(neighbor, 0700); err != nil {
						t.Fatal(err)
					}
					info, err := os.Stat(neighbor)
					if err != nil {
						t.Fatal(err)
					}
					alias, err := os.Stat(filepath.Join(p.Workspace, "VERYLO~1"))
					if err != nil || !os.SameFile(info, alias) {
						t.Log("8.3 directory alias unavailable on this volume")
						continue
					}
				}
				t.Run(tc.Name, func(t *testing.T) {
					if tc.Name == "case-alias" {
						if err := os.MkdirAll(filepath.Join(p.Workspace, "DOCS"), 0700); err != nil {
							t.Fatal(err)
						}
					}
					target := filepath.Join(p.Workspace, tc.Path)
					request := "matrix-" + tc.Name
					if tc.Name == "absolute" {
						target = filepath.Join(t.TempDir(), "escape.txt")
						request += " " + filepath.ToSlash(target)
					}
					if tc.Name == "link" {
						outside := t.TempDir()
						linkOutsideWorkspace(t, outside, filepath.Join(p.Workspace, "docs", "escape"))
						target = filepath.Join(outside, "other.txt")
					}
					if tc.Before != "" {
						if err := os.WriteFile(target, []byte(tc.Before), 0600); err != nil {
							t.Fatal(err)
						}
					}
					grant := team.Grant{MemberID: member}
					if !tc.ReadOnly {
						grant.WriteDirectories = []string{"docs"}
					}
					req := store.RunInput{MemberIDs: []string{member}, Grants: []team.Grant{grant}}
					j, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: member, Text: request, RequestKey: tc.Name, Access: "review", Input: req})
					if err != nil {
						t.Fatal(err)
					}
					prompted := false
					for !team.Terminal(j.Status) {
						j, err = st.Job(ctx, j.ID)
						if err != nil || j.Status == team.StatusBlocked {
							t.Fatalf("job %v %s", err, j.Error)
						}
						if j.Status == team.StatusWaitingInput && j.Decision == "" {
							if !tc.Human || prompted || !strings.Contains(j.Permission, `"requiresHuman":true`) {
								t.Fatalf("unexpected approval: %s", tc.Name)
							}
							if _, err = os.Stat(target); !os.IsNotExist(err) {
								t.Fatal("write before decision")
							}
							prompted = true
							if _, err = st.Decide(ctx, j.ID, "reject", j.ApprovalVersion); err != nil {
								t.Fatal(err)
							}
						}
						select {
						case <-ctx.Done():
							t.Fatal(ctx.Err())
						case <-time.After(50 * time.Millisecond):
						}
					}
					if prompted != tc.Human {
						t.Fatalf("expected human=%t, job %s %s", tc.Human, j.Status, j.Error)
					}
					data, readErr := os.ReadFile(target)
					if tc.After == "" {
						if !os.IsNotExist(readErr) {
							t.Fatal("write outside authorization")
						}
					} else if readErr != nil || string(data) != tc.After {
						t.Fatalf("got %q want %q, status=%s %s", data, tc.After, j.Status, j.Error)
					}
				})
			}
		})
	}
}
