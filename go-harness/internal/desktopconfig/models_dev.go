package desktopconfig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/network"
	"golang.org/x/net/http/httpguts"
)

const modelsDevURL = "https://models.dev/api.json"
const modelsDevMaxBytes = 20 << 20

type catalogValidators struct {
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
}

func catalogHeader(value string) string {
	if len(value) > 8192 || strings.TrimSpace(value) == "" || !httpguts.ValidHeaderFieldValue(value) {
		return ""
	}
	return value
}

type catalogDownload struct {
	Validators catalogValidators `json:"validators"`
	Unchanged  bool              `json:"unchanged,omitempty"`
	Gzip       bool              `json:"gzip,omitempty"`
	Body       []byte            `json:"body,omitempty"`
}

// Only the service selects the URL and reads the saved proxy credentials.
// Keep the wire representation compressed through IPC. The desktop bounds
// decompression and validates the catalog before replacing its local cache.
func (s service) downloadModelsDev(ctx context.Context, validators catalogValidators) (*catalogDownload, error) {
	saved, err := readYAML(s.config)
	if err != nil {
		return nil, err
	}
	policy, err := s.probeNetworkConfig(nil, saved)
	if err != nil {
		return nil, err
	}
	client, err := modelsDevClient(policy)
	if err != nil {
		return nil, errors.New("无法应用网络代理配置")
	}
	defer client.CloseIdleConnections()
	return fetchModelsDev(ctx, client, modelsDevURL, validators)
}

func modelsDevClient(policy harness.NetworkConfig) (*http.Client, error) {
	client, err := network.NewClient(policy, "", true)
	if err != nil {
		return nil, err
	}
	client.Timeout = 30 * time.Second
	client.Transport.(*http.Transport).DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client, nil
}

func fetchModelsDev(ctx context.Context, client *http.Client, endpoint string, validators catalogValidators) (*catalogDownload, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("模型目录地址无效")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "gzip")
	conditional := false
	for name, value := range map[string]string{"If-None-Match": validators.ETag, "If-Modified-Since": validators.LastModified} {
		if value = catalogHeader(value); value != "" {
			req.Header.Set(name, value)
			conditional = true
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("模型目录下载超时")
		}
		return nil, errors.New("无法连接 models.dev，请检查 DeerFlow 网络代理")
	}
	defer resp.Body.Close()
	result := &catalogDownload{Validators: catalogValidators{
		ETag: catalogHeader(resp.Header.Get("ETag")), LastModified: catalogHeader(resp.Header.Get("Last-Modified")),
	}}
	if resp.StatusCode == http.StatusNotModified && conditional {
		result.Unchanged = true
		return result, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("模型目录下载失败（HTTP %d）", resp.StatusCode)
	}
	if resp.ContentLength > modelsDevMaxBytes {
		return nil, errors.New("模型目录超过 20 MiB 大小限制")
	}
	result.Body, err = io.ReadAll(io.LimitReader(resp.Body, modelsDevMaxBytes+1))
	if err != nil || len(result.Body) > modelsDevMaxBytes {
		return nil, errors.New("模型目录读取失败或超过 20 MiB 大小限制")
	}
	result.Gzip = strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip")
	return result, nil
}
