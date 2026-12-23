package channels

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

func publishedFile() harness.AssetRef {
	return harness.AssetRef{ID: "file-id", SessionID: "session", Name: "测试 音频.mp3", SHA256: strings.Repeat("a", 64), Size: 10380228, MimeType: "audio/mpeg", Kind: harness.AssetArtifact}
}

func TestChannelFileOutbox(t *testing.T) {
	for _, mode := range []string{"file_only", "mixed", "old_plugin", "no_scope", "too_large", "bad_workspace", "foreign", "lost_ack", "missing_ack"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			ref := publishedFile()
			refs := []harness.AssetRef{ref}
			text := "下载 [点击下载](" + harness.AssetURI(ref) + ")"
			switch mode {
			case "file_only":
				text = ""
			case "old_plugin":
			case "too_large":
				refs[0].Size = channelproto.MaxFileBytes + 1
			case "foreign":
				refs[0].SessionID = "other"
			default:
				refs = append(refs, imageRef(2))
			}
			m, i, runs := imageFixture(t, "")
			m.run = func(_ context.Context, _, _, _, _ string, bind func(string) error) (automation.Outcome, error) {
				*runs++
				return automation.Outcome{Text: text, Status: "completed", SessionID: "session", Attachments: refs}, bind("session")
			}
			i.manifest.Descriptor = channelproto.FeishuDescriptor()
			i.manifest.Descriptor.OutboundFiles = mode != "old_plugin"
			resolve := m.ResolveAttachment
			m.ResolveAttachment = func(ctx context.Context, session, workspace string, ref harness.AssetRef) (string, error) {
				if ref.Kind == harness.AssetArtifact {
					if mode == "old_plugin" || mode == "foreign" {
						t.Fatal("unauthorized snapshot resolved")
					}
					if mode == "bad_workspace" || mode == "too_large" {
						return "", errors.New("PRIVATE PATH")
					}
				}
				return resolve(ctx, session, workspace, ref)
			}
			var sent []channelproto.Send
			p := &fakeTransport{call: func(_ context.Context, _ string, in, out any) error {
				s := in.(channelproto.Send)
				if s.Message.Context != "reply-token" || s.Message.Sender != "alice" || strings.Contains(s.Text, "deerflow-asset:") || strings.Contains(s.Text, "PRIVATE") {
					t.Fatal("lost reply context or leaked internal details", s.Text)
				}
				sent = append(sent, s)
				if s.File != nil {
					if s.Text != "" || s.Image != nil || *s.File != (channelproto.File{Path: ref.ID, Name: ref.Name, Size: ref.Size, MimeType: ref.MimeType, SHA256: ref.SHA256}) || !strings.HasSuffix(s.Key, "-file-0") {
						t.Fatal("file metadata or key changed")
					}
					switch mode {
					case "no_scope":
						return channelproto.ErrUploadDenied
					case "lost_ack":
						return errors.New("ack lost")
					case "missing_ack":
						return assign(out, map[string]bool{"sent": false})
					}
				}
				return assign(out, map[string]bool{"sent": true})
			}}
			if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{message("a", "alice")}}); err != nil {
				t.Fatal(err)
			}
			_, err := m.process(ctx, i, p, i.auth, i.cfg)
			if mode == "lost_ack" || mode == "missing_ack" {
				if err == nil || messageState(t, m) != "unknown" || imageState(t, m, 0) != "unknown" || imageState(t, m, 1) != "pending" {
					t.Fatal("ambiguous file was replayable", err)
				}
				fresh, err := New(ctx, m.db, m.run)
				if err != nil {
					t.Fatal(err)
				}
				defer fresh.Close()
				j := fresh.items[i.id]
				if _, err = fresh.process(ctx, j, p, j.auth, j.cfg); err != nil || len(sent) != 2 || *runs != 1 {
					t.Fatal("restart replay", err)
				}
				return
			}
			if err != nil || messageState(t, m) != "sent" || *runs != 1 {
				t.Fatal(err)
			}
			switch mode {
			case "file_only":
				if len(sent) != 1 || sent[0].File == nil {
					t.Fatal("file-only response got a placeholder")
				}
			case "mixed":
				if len(sent) != 3 || sent[0].Text != "下载 附件「测试 音频.mp3」" || sent[1].File == nil || sent[2].Image == nil || sent[2].File != nil ||
					!strings.HasSuffix(sent[2].Key, "-image-1") || imageState(t, m, 1) != "sent" {
					t.Fatal("broken mixed reply")
				}
			default:
				last := sent[len(sent)-1]
				if last.File != nil || last.Image != nil || !strings.Contains(last.Text, "未发送成功") {
					t.Fatal("missing failure notice")
				}
				if mode == "no_scope" && (!strings.Contains(last.Text, "im:resource:upload") || imageState(t, m, 0) != "upload_denied") {
					t.Fatal("missing scope guidance")
				}
				if mode == "too_large" && !strings.Contains(last.Text, "30 MiB") {
					t.Fatal("missing size limit")
				}
				if len(refs) == 2 && imageState(t, m, 1) != "sent" {
					t.Fatal("valid image suppressed")
				}
			}
		})
	}
}

func TestAttachmentLinksHaveNoSendingAuthority(t *testing.T) {
	plain := "https://example.org/x?y=1"
	text := plain + " [旧文件](deerflow-asset://old/id) <deerflow-asset://elsewhere/other> .deerflow/outputs/a.txt"
	got := attachmentText(text, nil)
	if strings.Contains(got, "deerflow-asset:") || !strings.Contains(got, plain) || !strings.Contains(got, ".deerflow/outputs/a.txt") || !strings.Contains(got, "桌面") {
		t.Fatal(got)
	}
}
