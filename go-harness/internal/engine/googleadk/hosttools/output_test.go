package hosttools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	legacy "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/assets"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"github.com/omengye/deerflow-acp/go-harness/internal/tools"
)

func storedSession(t *testing.T) (*hr.Store, *assets.Store, *secrets.Vault, harness.RunRequest) {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "host.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store, err := hr.NewStore(t.Context(), db.DB())
	if err != nil {
		t.Fatal(err)
	}
	media, err := assets.NewStore(t.Context(), t.TempDir(), db.DB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { media.Close() })
	vault, err := secrets.Open(t.Context(), db.DB(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vault.Close() })
	x, err := store.CreateSession(t.Context(), t.TempDir(), "model")
	if err != nil {
		t.Fatal(err)
	}
	req := harness.RunRequest{Session: x, RunID: "run", InputID: "initial"}
	if err = store.BeginRun(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	return store, media, vault, req
}

func TestOversizedWorkspaceReadMasksVaultBeforeSnapshot(t *testing.T) {
	store, media, vault, req := storedSession(t)
	ctx := t.Context()
	const token = "local-fixture-not-a-real-token"
	if _, err := vault.Set(ctx, secrets.SetRequest{Name: "FIXTURE", Kind: secrets.KindString, Value: []byte(token), Actor: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(req.Session.CWD, "text.txt"), []byte(token+strings.Repeat("思考", 2300)), 0600); err != nil {
		t.Fatal(err)
	}
	ts, close, err := tools.WorkspaceFactory(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	s, err := New(ctx, Config{Request: req, Tools: ts, PermissionMode: harness.PermissionModeAuto, Secrets: vault, ToolOutputStore: media})
	if err != nil {
		t.Fatal(err)
	}
	var full string
	_, result := runWithGuard(t, s, "read_file", map[string]any{"path": "text.txt"}, func(ctx context.Context, e harness.RunEvent) error {
		if e.Kind == "tool_end" && len(e.Content) > 0 {
			full = e.Content[0].Text
		}
		_, err := store.Append(ctx, e, media)
		return err
	})
	preview, _ := result["result"].(string)
	found := regexp.MustCompile(`read_tool_output using id="([^"]+)"`).FindStringSubmatch(preview)
	if len(found) != 2 || len(preview) >= 8192 || len(full) < 8192 || strings.Contains(preview, token) || strings.Contains(full, token) || !utf8.ValidString(preview) {
		t.Fatalf("invalid snapshot or exposed secret, preview=%d host=%d", len(preview), len(full))
	}
	chunk, err := media.ReadToolOutput(ctx, req.Session, found[1], 0, 4096)
	if err != nil || !strings.HasPrefix(full, chunk.Text) || strings.Contains(chunk.Text, token) || chunk.TotalBytes != int64(len(full)) {
		t.Fatalf("snapshot lookup: %v", err)
	}
	other, err := store.CreateSession(ctx, req.Session.CWD, "model")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = media.ReadToolOutput(ctx, other, found[1], 0, 4096); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("session leak %v", err)
	}
	if s.local["read_tool_output"] == nil {
		t.Fatal("missing bounded reader")
	}
}

func TestViewImageStagesOnlyReferences(t *testing.T) {
	store, media, _, req := storedSession(t)
	ctx := t.Context()
	const encoded = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aZ1sAAAAASUVORK5CYII="
	image, err := tools.ViewImageTool(func(_ context.Context, id, path string) (*schema.ToolResult, error) {
		if id != "call" || path != "example.png" {
			return nil, harness.ErrPermissionDenied
		}
		data := encoded
		return &schema.ToolResult{Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeImage, Image: &schema.ToolOutputImage{MessagePartCommon: schema.MessagePartCommon{Base64Data: &data, MIMEType: "image/png"}}}}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, Config{Request: req, Tools: []legacy.BaseTool{image}, ToolImageImporter: media, PermissionMode: harness.PermissionModeAuto})
	if err != nil {
		t.Fatal(err)
	}
	_, response := runWithGuard(t, s, "view_image", map[string]any{"path": "example.png"}, func(ctx context.Context, e harness.RunEvent) error {
		_, err := store.Append(ctx, e, media)
		return err
	})
	raw, err := json.Marshal(response)
	if err != nil || !strings.Contains(string(raw), "deerflow_tool_images") || strings.Contains(string(raw), encoded) {
		t.Fatalf("unexpected response: %v", err)
	}
	receipts, err := store.ListToolReceipts(ctx, req.Session.ID)
	if err != nil || len(receipts) != 1 || len(receipts[0].Result) != 1 || receipts[0].State != harness.ReceiptCompleted {
		t.Fatalf("receipt %v %v", receipts, err)
	}
	item := receipts[0].Result[0]
	if item.Asset == nil || item.Data != "" || item.Type != "image" {
		t.Fatal("missing staged image")
	}
	data, err := media.Resolve(ctx, req.Session.ID, *item.Asset)
	if err != nil || base64.StdEncoding.EncodeToString(data) != encoded {
		t.Fatalf("asset not published %v", err)
	}
}
