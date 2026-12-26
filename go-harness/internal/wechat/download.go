package wechat

import (
	"bytes"
	"context"
	"crypto/aes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

type downloadSource struct {
	EncryptQueryParam string `json:"encrypt_query_param,omitempty"`
	AESKey            string `json:"aes_key,omitempty"`
	RawAESKeyHex      string `json:"aeskey,omitempty"`
	EncryptType       int    `json:"encrypt_type,omitempty"`
	FullURL           string `json:"full_url,omitempty"`
	EncodeType        int    `json:"encode_type,omitempty"`
}

func parseWeChatSize(raw json.RawMessage) int64 {
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err == nil && n > 0 {
			return n
		}
		return 0
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil && n > 0 {
		return n
	}
	return 0
}

func wechatInboundAttachment(index int, item MessageItem) (channelproto.InboundAttachment, bool) {
	id := strconv.Itoa(index)
	switch item.Type {
	case 2: // IMAGE
		if item.Image == nil || item.Image.Media == nil {
			return channelproto.InboundAttachment{}, false
		}
		src := downloadSource{
			EncryptQueryParam: strings.TrimSpace(item.Image.Media.EncryptQueryParam),
			AESKey:            strings.TrimSpace(item.Image.Media.AESKey),
			RawAESKeyHex:      strings.TrimSpace(item.Image.AESKey),
			EncryptType:       item.Image.Media.EncryptType,
			FullURL:           strings.TrimSpace(item.Image.Media.FullURL),
		}
		if src.EncryptQueryParam == "" && src.FullURL == "" {
			return channelproto.InboundAttachment{}, false
		}
		raw, err := json.Marshal(src)
		if err != nil || len(raw) > channelproto.MaxInboundSourceBytes {
			return channelproto.InboundAttachment{}, false
		}
		return channelproto.InboundAttachment{
			ID:     id,
			Kind:   "image",
			Size:   item.Image.MidSize,
			Source: raw,
		}, true
	case 3: // VOICE
		if item.Voice == nil {
			return channelproto.InboundAttachment{}, false
		}
		transcript := strings.TrimSpace(item.Voice.Text)
		var raw json.RawMessage
		if item.Voice.Media != nil {
			src := downloadSource{
				EncryptQueryParam: strings.TrimSpace(item.Voice.Media.EncryptQueryParam),
				AESKey:            strings.TrimSpace(item.Voice.Media.AESKey),
				EncryptType:       item.Voice.Media.EncryptType,
				FullURL:           strings.TrimSpace(item.Voice.Media.FullURL),
				EncodeType:        item.Voice.EncodeType,
			}
			if src.EncryptQueryParam != "" || src.FullURL != "" {
				encoded, err := json.Marshal(src)
				if err == nil && len(encoded) <= channelproto.MaxInboundSourceBytes {
					raw = encoded
				}
			}
		}
		if transcript == "" && len(raw) == 0 {
			return channelproto.InboundAttachment{}, false
		}
		mimeType := ""
		if item.Voice.EncodeType == 6 {
			mimeType = "audio/silk"
		}
		return channelproto.InboundAttachment{
			ID:         id,
			Kind:       "voice",
			MimeType:   mimeType,
			DurationMS: item.Voice.Playtime,
			Transcript: transcript,
			Source:     raw,
		}, true
	case 4: // FILE
		if item.File == nil || item.File.Media == nil {
			return channelproto.InboundAttachment{}, false
		}
		src := downloadSource{
			EncryptQueryParam: strings.TrimSpace(item.File.Media.EncryptQueryParam),
			AESKey:            strings.TrimSpace(item.File.Media.AESKey),
			EncryptType:       item.File.Media.EncryptType,
			FullURL:           strings.TrimSpace(item.File.Media.FullURL),
		}
		if src.EncryptQueryParam == "" && src.FullURL == "" {
			return channelproto.InboundAttachment{}, false
		}
		raw, err := json.Marshal(src)
		if err != nil || len(raw) > channelproto.MaxInboundSourceBytes {
			return channelproto.InboundAttachment{}, false
		}
		return channelproto.InboundAttachment{
			ID:     id,
			Kind:   "file",
			Name:   channelproto.SanitizeFileName(item.File.FileName, "attachment"),
			Size:   parseWeChatSize(item.File.Len),
			Source: raw,
		}, true
	default:
		return channelproto.InboundAttachment{}, false
	}
}

func validateCDNDownloadURL(target string) error {
	u, err := url.Parse(target)
	if err != nil || len(target) > 32768 || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Fragment != "" || !strings.HasSuffix(strings.ToLower(u.Hostname()), ".weixin.qq.com") {
		return errors.New("invalid WeChat CDN download URL")
	}
	return nil
}

func parseAESKey(rawHex, b64Key string) ([]byte, bool, error) {
	if candidate := strings.TrimSpace(rawHex); candidate != "" {
		if len(candidate) == 32 {
			if key, err := hex.DecodeString(candidate); err == nil && len(key) == aes.BlockSize {
				return key, true, nil
			}
		}
		if key, err := decodeBase64AESKey(candidate); err == nil {
			return key, true, nil
		}
		return nil, true, errors.New("invalid WeChat AES key")
	}
	if candidate := strings.TrimSpace(b64Key); candidate != "" {
		if key, err := decodeBase64AESKey(candidate); err == nil {
			return key, true, nil
		}
		if len(candidate) == 32 {
			if key, err := hex.DecodeString(candidate); err == nil && len(key) == aes.BlockSize {
				return key, true, nil
			}
		}
		return nil, true, errors.New("invalid WeChat AES key")
	}
	return nil, false, nil
}

func decodeBase64AESKey(value string) ([]byte, error) {
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return nil, err
	}
	if len(decoded) == aes.BlockSize {
		return decoded, nil
	}
	if len(decoded) == 32 {
		key, hexErr := hex.DecodeString(string(decoded))
		if hexErr == nil && len(key) == aes.BlockSize {
			return key, nil
		}
	}
	return nil, errors.New("unexpected AES key length")
}

func decryptAES128ECB(key, ciphertext []byte) ([]byte, error) {
	if len(key) != aes.BlockSize || len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("invalid AES-128-ECB ciphertext")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	for n := 0; n < len(ciphertext); n += aes.BlockSize {
		block.Decrypt(plain[n:n+aes.BlockSize], ciphertext[n:n+aes.BlockSize])
	}
	pad := int(plain[len(plain)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(plain) {
		return nil, errors.New("invalid PKCS#7 padding")
	}
	for i := len(plain) - pad; i < len(plain); i++ {
		if int(plain[i]) != pad {
			return nil, errors.New("invalid PKCS#7 padding")
		}
	}
	return plain[:len(plain)-pad], nil
}

func detectInboundMIME(kind string, data []byte) string {
	if kind == "voice" {
		if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
			return "audio/wav"
		}
		if (len(data) >= 10 && string(data[:3]) == "ID3") ||
			(len(data) >= 4 && data[0] == 0xff && data[1]&0xe6 == 0xe2 && data[1]&0x18 != 0x08 && data[2]&0x0c != 0x0c && data[2]&0xf0 != 0xf0) {
			return "audio/mpeg"
		}
		if len(data) >= 4 && string(data[:4]) == "OggS" {
			return "audio/ogg"
		}
		if bytes.HasPrefix(data, []byte("\x02#!SILK_V3")) || bytes.HasPrefix(data, []byte("#!SILK_V3")) {
			return "audio/silk"
		}
		if bytes.HasPrefix(data, []byte("#!AMR")) {
			return "audio/amr"
		}
	}
	return http.DetectContentType(data)
}

func (c *Client) DownloadMedia(ctx context.Context, in channelproto.Download) (channelproto.DownloadResult, error) {
	if in.MaxBytes <= 0 || in.MaxBytes > channelproto.MaxFileBytes || len(in.Attachment.Source) == 0 || len(in.Attachment.Source) > channelproto.MaxInboundSourceBytes {
		return channelproto.DownloadResult{}, channelproto.ErrDownloadFailed
	}
	var src downloadSource
	if json.Unmarshal(in.Attachment.Source, &src) != nil {
		return channelproto.DownloadResult{}, channelproto.ErrDownloadFailed
	}
	target := strings.TrimSpace(src.FullURL)
	if target == "" && src.EncryptQueryParam != "" && len(src.EncryptQueryParam) <= 16384 {
		target = wechatCDN + "/download?" + url.Values{"encrypted_query_param": {src.EncryptQueryParam}}.Encode()
	}
	if err := validateCDNDownloadURL(target); err != nil {
		return channelproto.DownloadResult{}, errors.Join(channelproto.ErrDownloadFailed, err)
	}
	key, hasKey, err := parseAESKey(src.RawAESKeyHex, src.AESKey)
	if err != nil {
		return channelproto.DownloadResult{}, errors.Join(channelproto.ErrDownloadFailed, err)
	}
	if !hasKey && src.EncryptType != 0 {
		return channelproto.DownloadResult{}, channelproto.ErrDownloadFailed
	}
	raw, err := c.downloadCiphertext(ctx, target, in.MaxBytes+aes.BlockSize)
	if err != nil {
		return channelproto.DownloadResult{}, err
	}
	plain := raw
	if hasKey {
		plain, err = decryptAES128ECB(key, raw)
		if err != nil {
			return channelproto.DownloadResult{}, errors.Join(channelproto.ErrDownloadFailed, err)
		}
	}
	if int64(len(plain)) > in.MaxBytes {
		return channelproto.DownloadResult{}, channelproto.ErrAttachmentTooLarge
	}
	digest, size, err := channelproto.WriteDownload(ctx, in.Path, in.MaxBytes, bytes.NewReader(plain))
	if err != nil {
		return channelproto.DownloadResult{}, err
	}
	return channelproto.DownloadResult{
		SHA256:   digest,
		Size:     size,
		MimeType: detectInboundMIME(in.Attachment.Kind, plain),
		Name:     in.Attachment.Name,
	}, nil
}

func (c *Client) downloadCiphertext(ctx context.Context, target string, maxBytes int64) ([]byte, error) {
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, channelproto.ErrDownloadFailed
		}
		// CDN downloads carry only the encrypted query parameter, never bot credentials.
		resp, err := c.HTTP.Do(r)
		if err != nil {
			continue
		}
		if resp.StatusCode == http.StatusOK {
			if resp.ContentLength > maxBytes {
				resp.Body.Close()
				return nil, channelproto.ErrAttachmentTooLarge
			}
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
			resp.Body.Close()
			if readErr != nil {
				continue
			}
			if int64(len(data)) > maxBytes {
				return nil, channelproto.ErrAttachmentTooLarge
			}
			if len(data) == 0 {
				return nil, channelproto.ErrDownloadFailed
			}
			return data, nil
		}
		status := resp.StatusCode
		resp.Body.Close()
		if status == http.StatusForbidden {
			return nil, channelproto.ErrDownloadDenied
		}
		if status == http.StatusTooManyRequests {
			return nil, channelproto.ErrRateLimited
		}
		if status >= 300 && status < 500 {
			return nil, errors.Join(channelproto.ErrDownloadFailed, fmt.Errorf("WeChat CDN HTTP status %d", status))
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, channelproto.ErrDownloadFailed
}
