package channels

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/documents"
)

type inboundContentKey struct{}

// WithInboundContent attaches host-verified multimodal prompt content for a
// single channel execution.
func WithInboundContent(ctx context.Context, content []harness.Content) context.Context {
	if len(content) == 0 {
		return ctx
	}
	copied := append([]harness.Content(nil), content...)
	return context.WithValue(ctx, inboundContentKey{}, copied)
}

// InboundContentFromContext returns multimodal prompt content prepared by the
// channel host, if any.
func InboundContentFromContext(ctx context.Context) []harness.Content {
	content, _ := ctx.Value(inboundContentKey{}).([]harness.Content)
	return content
}

func validateInboundAttachments(desc channelproto.Descriptor, raw []channelproto.InboundAttachment) ([]channelproto.InboundAttachment, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	if len(raw) > channelproto.MaxInboundAttachments {
		return nil, false
	}
	out := make([]channelproto.InboundAttachment, 0, len(raw))
	for _, att := range raw {
		switch att.Kind {
		case "image":
			if !desc.InboundImages || len(att.Source) == 0 {
				return nil, false
			}
		case "file":
			if !desc.InboundFiles || len(att.Source) == 0 {
				return nil, false
			}
		case "voice":
			if !desc.InboundVoice || (len(att.Source) == 0 && strings.TrimSpace(att.Transcript) == "") {
				return nil, false
			}
		default:
			return nil, false
		}
		if len(att.ID) > 128 || len(att.Name) > 255 || len(att.MimeType) > 128 ||
			len(att.Source) > channelproto.MaxInboundSourceBytes || len(att.Transcript) > 16384 ||
			!utf8.ValidString(att.Name) || !utf8.ValidString(att.MimeType) || !utf8.ValidString(att.Transcript) ||
			att.Size < 0 || att.DurationMS < 0 {
			return nil, false
		}
		if att.Name != "" {
			att.Name = channelproto.SanitizeFileName(att.Name, "attachment")
		}
		out = append(out, att)
	}
	return out, true
}

func marshalInboundAttachments(attachments []channelproto.InboundAttachment) (string, error) {
	if len(attachments) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(attachments)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func unmarshalInboundAttachments(raw string) ([]channelproto.InboundAttachment, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []channelproto.InboundAttachment
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func attachmentSummaryPreview(raw string) string {
	attachments, err := unmarshalInboundAttachments(raw)
	if err != nil || len(attachments) == 0 {
		return ""
	}
	parts := make([]string, 0, min(len(attachments), 3))
	for i, att := range attachments {
		if i == 3 {
			parts = append(parts, fmt.Sprintf("等 %d 个附件", len(attachments)))
			break
		}
		switch att.Kind {
		case "image":
			parts = append(parts, "[图片]")
		case "voice":
			if t := strings.TrimSpace(att.Transcript); t != "" {
				parts = append(parts, "[语音] "+messagePreview(t))
			} else {
				parts = append(parts, "[语音]")
			}
		case "file":
			if att.Name != "" {
				parts = append(parts, "[文件] "+att.Name)
			} else {
				parts = append(parts, "[文件]")
			}
		}
	}
	return strings.Join(parts, " ")
}

func (m *Manager) prepareInboundContent(ctx context.Context, i *instance, auth channelproto.Auth, cfg Config, msg channelproto.Message) ([]harness.Content, string, error) {
	if len(msg.Attachments) == 0 {
		return nil, "", nil
	}
	needsDownload := false
	for _, att := range msg.Attachments {
		if att.Kind == "voice" && strings.TrimSpace(att.Transcript) != "" {
			continue
		}
		if len(att.Source) > 0 {
			needsDownload = true
			break
		}
	}
	var stageDir string
	var p transport
	if needsDownload {
		var err error
		stageDir, err = os.MkdirTemp("", "deerflow-channel-in-*")
		if err != nil {
			return nil, "", err
		}
		defer os.RemoveAll(stageDir)

		i.mu.Lock()
		manifest := i.manifest
		i.mu.Unlock()
		p, _, err = m.start(ctx, manifest)
		if err != nil {
			return nil, "", err
		}
		defer p.Close()
	}

	i.mu.Lock()
	desc := i.manifest.Descriptor
	i.mu.Unlock()

	var textParts []string
	if trimmed := strings.TrimSpace(msg.Text); trimmed != "" {
		textParts = append(textParts, msg.Text)
	}

	var mediaBlocks []harness.Content
	var notes []string
	var fatalNotices []string

	var imageCount, audioCount, docCount int
	var imageBytes, audioBytes int64
	var textBytes, docBytes int
	hasImage, hasFile, hasAudio, hasVoiceTranscript := false, false, false, false

	// Strip prompt text/attachments from message metadata passed to plugin download RPC.
	wireMsg := channelproto.Message{
		ID: msg.ID, CreatedMS: msg.CreatedMS, Conversation: msg.Conversation,
		Sender: msg.Sender, Context: msg.Context, Group: msg.Group,
	}

	for idx, att := range msg.Attachments {
		if att.Kind == "voice" && strings.TrimSpace(att.Transcript) != "" {
			label := "【语音消息转写】"
			if att.DurationMS > 0 {
				secs := max(1, (att.DurationMS+500)/1000)
				label = fmt.Sprintf("【语音消息（%d秒）转写】", secs)
			}
			textParts = append(textParts, label+"\n"+strings.TrimSpace(att.Transcript))
			hasVoiceTranscript = true
			continue
		}
		if len(att.Source) == 0 {
			fatalNotices = append(fatalNotices, "附件缺少下载信息，无法读取。")
			continue
		}
		maxBytes := inboundMaxBytes(att.Kind)
		stagePath, err := createStagingFile(stageDir, idx)
		if err != nil {
			return nil, "", err
		}
		var res channelproto.DownloadResult
		err = p.Call(ctx, "download", channelproto.Download{
			Auth:       auth,
			Message:    wireMsg,
			Attachment: att,
			Path:       stagePath,
			MaxBytes:   maxBytes,
			Options:    cfg.Options,
		}, &res)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			if errors.Is(err, channelproto.ErrAuthExpired) || errors.Is(err, channelproto.ErrInvalidCredentials) {
				return nil, "", err
			}
			fatalNotices = append(fatalNotices, inboundDownloadError(desc, att, err))
			continue
		}
		data, err := channelproto.ReadDownload(ctx, stagePath, res.SHA256, res.Size, maxBytes)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			fatalNotices = append(fatalNotices, inboundDownloadError(desc, att, err))
			continue
		}
		name := att.Name
		if name == "" && res.Name != "" {
			name = channelproto.SanitizeFileName(res.Name, "attachment")
		}
		switch att.Kind {
		case "image":
			detected := http.DetectContentType(data)
			if !channelproto.ImageMIME(detected) {
				fatalNotices = append(fatalNotices, "不支持该图片格式（目前支持 PNG、JPEG、GIF、WebP）。")
				continue
			}
			if imageCount+1 > harness.MaxInputImagesPerTurn || imageBytes+int64(len(data)) > harness.MaxInputImageTotalBytes {
				fatalNotices = append(fatalNotices, "图片数量或总大小超过限制（单轮最多 8 张、共 40 MiB）。")
				continue
			}
			imageCount++
			imageBytes += int64(len(data))
			hasImage = true
			if name == "" {
				name = fmt.Sprintf("image-%d%s", idx+1, extForImageMIME(detected))
			}
			mediaBlocks = append(mediaBlocks, harness.Content{
				Type:     "image",
				Name:     name,
				MimeType: detected,
				Data:     base64.StdEncoding.EncodeToString(data),
			})
		case "voice":
			audioMIME, ext := detectHarnessAudio(data)
			audioData := data
			if audioMIME == "" {
				wavData, transcodeErr := transcodeAudioToWAV(ctx, stageDir, stagePath, harness.MaxInputAudioBytes)
				if transcodeErr != nil {
					fatalNotices = append(fatalNotices, voiceTranscodeNotice(detectRawAudioFormat(data, res.MimeType, att.MimeType), transcodeErr))
					continue
				}
				audioMIME, ext, audioData = "audio/wav", ".wav", wavData
			}
			if audioCount+1 > harness.MaxInputAudioClips || audioBytes+int64(len(audioData)) > harness.MaxInputAudioTotalBytes {
				fatalNotices = append(fatalNotices, "语音数量或总大小超过限制（单轮最多 8 段、共 40 MiB）。")
				continue
			}
			audioCount++
			audioBytes += int64(len(audioData))
			hasAudio = true
			if name == "" {
				name = fmt.Sprintf("voice-%d%s", idx+1, ext)
			}
			mediaBlocks = append(mediaBlocks, harness.Content{
				Type:     "audio",
				Name:     name,
				MimeType: audioMIME,
				Data:     base64.StdEncoding.EncodeToString(audioData),
			})
		case "file":
			if name == "" {
				name = fmt.Sprintf("file-%d", idx+1)
			}
			block, notice := classifyInboundFile(name, data, &imageCount, &imageBytes, &audioCount, &audioBytes, &docCount, &textBytes, &docBytes)
			if notice != "" {
				fatalNotices = append(fatalNotices, notice)
				continue
			}
			switch block.Type {
			case "image":
				hasImage = true
			case "audio":
				hasAudio = true
			default:
				hasFile = true
			}
			mediaBlocks = append(mediaBlocks, block)
		}
	}

	if len(textParts) == 0 && len(mediaBlocks) == 0 {
		if len(fatalNotices) == 0 {
			return nil, "未能读取消息中的附件，请重新发送或在桌面端提交。", nil
		}
		return nil, strings.Join(fatalNotices, "\n"), nil
	}

	if len(fatalNotices) > 0 {
		notes = append(notes, "【部分附件未能读取】\n"+strings.Join(fatalNotices, "\n"))
	}

	var out []harness.Content
	combinedText := strings.TrimSpace(strings.Join(textParts, "\n\n"))
	if len(notes) > 0 {
		if combinedText != "" {
			combinedText += "\n\n" + strings.Join(notes, "\n")
		} else {
			combinedText = strings.Join(notes, "\n")
		}
	}
	if combinedText == "" && !hasVoiceTranscript {
		switch {
		case hasImage && !hasFile && !hasAudio:
			combinedText = "请查看并理解用户发送的图片内容并回复。"
		case hasAudio && !hasImage && !hasFile:
			combinedText = "请收听用户的语音消息并直接回复。"
		case hasFile && !hasImage && !hasAudio:
			combinedText = "请查看并处理用户发送的文件附件。"
		default:
			combinedText = "请查看并处理用户发送的附件内容。"
		}
	}
	if combinedText != "" {
		out = append(out, harness.Content{Type: "text", Text: combinedText})
	}
	out = append(out, mediaBlocks...)
	return out, "", nil
}

func inboundMaxBytes(kind string) int64 {
	switch kind {
	case "image":
		return harness.MaxInputImageBytes
	case "voice":
		return harness.MaxInputAudioBytes
	default:
		// Allow up to 20 MiB download so uncompressed images/audio sent as files
		// are handled cleanly; non-image/non-audio files still enforce 8 MiB.
		return harness.MaxInputImageBytes
	}
}

func createStagingFile(dir string, index int) (string, error) {
	p := filepath.Join(dir, fmt.Sprintf("part-%d.bin", index))
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	return p, f.Close()
}

func classifyInboundFile(
	name string, data []byte,
	imageCount *int, imageBytes *int64,
	audioCount *int, audioBytes *int64,
	docCount, textBytes, docBytes *int,
) (harness.Content, string) {
	// 1. Supported Office/PDF documents (up to 8 MiB each, 16 MiB total).
	if docMIME := documents.MIME(name); docMIME != "" {
		if len(data) > documents.MaxBytes {
			return harness.Content{}, fmt.Sprintf("文件「%s」超过 8 MiB 文档上限，无法处理。", name)
		}
		if *docCount+1 > harness.MaxTextAttachments || *docBytes+len(data) > 16<<20 {
			return harness.Content{}, fmt.Sprintf("文件「%s」超出单轮文档数量或 16 MiB 总上限。", name)
		}
		*docCount++
		*docBytes += len(data)
		return harness.Content{
			Type:     "attachment",
			Name:     name,
			MimeType: docMIME,
			Data:     base64.StdEncoding.EncodeToString(data),
		}, ""
	}

	// 2. Native supported text attachment extensions (read_attachment / analyze_attachment).
	if isTextAttachmentExt(name) && validUTF8TextPayload(data) {
		if len(data) > harness.MaxTextAttachmentBytes {
			return harness.Content{}, fmt.Sprintf("文本文件「%s」超过 1 MiB 上限，无法处理。", name)
		}
		if *docCount+1 > harness.MaxTextAttachments || *textBytes+len(data) > harness.MaxTextAttachmentTotal {
			return harness.Content{}, fmt.Sprintf("文本文件「%s」超出单轮数量或 4 MiB 总上限。", name)
		}
		*docCount++
		*textBytes += len(data)
		return harness.Content{
			Type: "attachment",
			Name: name,
			Text: string(data),
		}, ""
	}

	// 3. Uncompressed image sent as a file attachment.
	detected := http.DetectContentType(data)
	if channelproto.ImageMIME(detected) {
		if int64(len(data)) > harness.MaxInputImageBytes {
			return harness.Content{}, fmt.Sprintf("图片文件「%s」超过 20 MiB 上限。", name)
		}
		if *imageCount+1 > harness.MaxInputImagesPerTurn || *imageBytes+int64(len(data)) > harness.MaxInputImageTotalBytes {
			return harness.Content{}, fmt.Sprintf("图片文件「%s」超出单轮图片上限。", name)
		}
		*imageCount++
		*imageBytes += int64(len(data))
		return harness.Content{
			Type:     "image",
			Name:     name,
			MimeType: detected,
			Data:     base64.StdEncoding.EncodeToString(data),
		}, ""
	}

	// 4. WAV / MP3 audio sent as a file attachment.
	if audioMIME, _ := detectHarnessAudio(data); audioMIME != "" {
		if int64(len(data)) > harness.MaxInputAudioBytes {
			return harness.Content{}, fmt.Sprintf("音频文件「%s」超过 20 MiB 上限。", name)
		}
		if *audioCount+1 > harness.MaxInputAudioClips || *audioBytes+int64(len(data)) > harness.MaxInputAudioTotalBytes {
			return harness.Content{}, fmt.Sprintf("音频文件「%s」超出单轮音频上限。", name)
		}
		*audioCount++
		*audioBytes += int64(len(data))
		return harness.Content{
			Type:     "audio",
			Name:     name,
			MimeType: audioMIME,
			Data:     base64.StdEncoding.EncodeToString(data),
		}, ""
	}

	// 5. Other UTF-8 source/config text files (e.g. .py, .go, .html, .sql, .xml) -> embedded resource.
	if len(data) <= harness.MaxTextAttachmentBytes && validUTF8TextPayload(data) {
		if *docCount+1 > harness.MaxTextAttachments || *textBytes+len(data) > harness.MaxTextAttachmentTotal {
			return harness.Content{}, fmt.Sprintf("文本文件「%s」超出单轮文本上限。", name)
		}
		*docCount++
		*textBytes += len(data)
		return harness.Content{
			Type:     "resource",
			URI:      "deerflow-channel://file/" + url.PathEscape(name),
			Name:     name,
			MimeType: "text/plain",
			Text:     string(data),
		}, ""
	}

	// 6. Other binary files up to 8 MiB -> immutable session resource_blob.
	if len(data) > documents.MaxBytes {
		return harness.Content{}, fmt.Sprintf("文件「%s」超过 8 MiB 上限，无法处理。", name)
	}
	if *docCount+1 > harness.MaxTextAttachments || *docBytes+len(data) > 16<<20 {
		return harness.Content{}, fmt.Sprintf("文件「%s」超出单轮文件数量或 16 MiB 总上限。", name)
	}
	*docCount++
	*docBytes += len(data)
	return harness.Content{
		Type:     "resource_blob",
		URI:      "deerflow-channel://file/" + url.PathEscape(name),
		Name:     name,
		MimeType: detected,
		Data:     base64.StdEncoding.EncodeToString(data),
	}, ""
}

func isTextAttachmentExt(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".txt", ".md", ".markdown", ".csv", ".tsv", ".json", ".yaml", ".yml", ".log":
		return true
	}
	return false
}

func validUTF8TextPayload(data []byte) bool {
	if len(data) == 0 || !utf8.Valid(data) {
		return false
	}
	for _, r := range string(data) {
		if r < 32 && r != '\n' && r != '\r' && r != '\t' {
			return false
		}
	}
	return true
}

func extForImageMIME(mimeType string) string {
	switch mimeType {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".img"
	}
}

func detectHarnessAudio(data []byte) (string, string) {
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
		return "audio/wav", ".wav"
	}
	if (len(data) >= 10 && string(data[:3]) == "ID3") ||
		(len(data) >= 4 && data[0] == 0xff && data[1]&0xe6 == 0xe2 && data[1]&0x18 != 0x08 && data[2]&0x0c != 0x0c && data[2]&0xf0 != 0xf0) {
		return "audio/mpeg", ".mp3"
	}
	return "", ""
}

func detectRawAudioFormat(data []byte, hints ...string) string {
	switch {
	case len(data) >= 4 && string(data[:4]) == "OggS":
		return "OGG/Opus"
	case bytes.HasPrefix(data, []byte("\x02#!SILK_V3")) || bytes.HasPrefix(data, []byte("#!SILK_V3")):
		return "SILK"
	case bytes.HasPrefix(data, []byte("#!AMR")):
		return "AMR"
	}
	for _, h := range hints {
		if h != "" {
			return h
		}
	}
	return "未知音频"
}

var errFFmpegUnavailable = errors.New("ffmpeg not available")

// transcodeAudioToWAV converts non-WAV/MP3 voice clips (e.g. Feishu OGG/Opus)
// to 16 kHz mono PCM WAV using a local ffmpeg binary when available.
var transcodeAudioToWAV = func(ctx context.Context, stageDir, inputPath string, maxBytes int64) ([]byte, error) {
	ffmpeg := strings.TrimSpace(os.Getenv("DEERFLOW_FFMPEG"))
	if ffmpeg == "" {
		found, err := exec.LookPath("ffmpeg")
		if err != nil {
			return nil, errFFmpegUnavailable
		}
		ffmpeg = found
	}
	outPath := filepath.Join(stageDir, filepath.Base(inputPath)+".wav")
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, ffmpeg,
		"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-i", inputPath, "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", "-f", "wav", outPath,
	)
	hideProcess(cmd)
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	info, err := os.Lstat(outPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytes {
		return nil, channelproto.ErrAttachmentTooLarge
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		return nil, err
	}
	if mimeType, _ := detectHarnessAudio(data); mimeType != "audio/wav" {
		return nil, errors.New("transcoded output is not valid WAV")
	}
	return data, nil
}

func voiceTranscodeNotice(format string, err error) string {
	if errors.Is(err, errFFmpegUnavailable) {
		return fmt.Sprintf("收到 %s 格式语音消息，但本机未找到 ffmpeg，无法自动转码为 WAV。请安装 ffmpeg 并加入 PATH（或设置 DEERFLOW_FFMPEG），或改为发送文字。", format)
	}
	if format == "SILK" {
		return "收到微信 SILK 格式语音且未附带微信语音转文字结果，当前无法直接解码该音频。请开启微信语音转文字或改为发送文字。"
	}
	return fmt.Sprintf("语音消息（%s）解码失败，请重新发送或改为发送文字。", format)
}

func inboundDownloadError(desc channelproto.Descriptor, att channelproto.InboundAttachment, err error) string {
	kindLabel := "附件"
	switch att.Kind {
	case "image":
		kindLabel = "图片"
	case "voice":
		kindLabel = "语音"
	case "file":
		if att.Name != "" {
			kindLabel = fmt.Sprintf("文件「%s」", att.Name)
		} else {
			kindLabel = "文件"
		}
	}
	switch {
	case errors.Is(err, channelproto.ErrAttachmentTooLarge):
		return kindLabel + "体积超过上限，无法接收。"
	case errors.Is(err, channelproto.ErrDownloadDenied) && desc.ID == "feishu":
		return kindLabel + "下载被飞书拒绝，请检查飞书应用的 im:message.p2p_msg:readonly 或 im:resource 权限并发布新版本。"
	case errors.Is(err, channelproto.ErrDownloadDenied):
		return kindLabel + "下载被渠道拒绝。"
	case errors.Is(err, channelproto.ErrRateLimited):
		return kindLabel + "触发渠道限流，请稍后重试。"
	default:
		return kindLabel + "下载失败，请重新发送。"
	}
}
