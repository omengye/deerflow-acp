package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/circuitbreaker"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

type endpoint struct {
	binding                                *binding
	policy                                 harness.MCPPolicy
	credentialEndpoint, credentialIdentity string
	name                                   string
	client                                 *sdk.ClientSession
	transport                              *trackedTransport
	http                                   *http.Transport
	ctx                                    context.Context
	cancel                                 context.CancelFunc
	secrets                                []string
	closeOnce                              sync.Once
	closed                                 chan struct{}
	closeErr                               error
	initialToolCount                       int
	initialToolBytes                       int
	programKey                             string
	// Desktop discovery is published as one immutable list per connection.
	desktopID    string
	desktopTools atomic.Pointer[[]hosttool.Tool]
	listChanged  chan struct{}
	breaker      *circuitbreaker.Registry
}

// Track the raw connection too: SDK initialization errors must not leak a
// transport even when the SDK returns no ClientSession (e.g. version rejection).
type trackedTransport struct {
	sdk.Transport
	conn sdk.Connection
}

func (t *trackedTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	c, err := t.Transport.Connect(ctx)
	if err == nil {
		t.conn = c
	}
	return c, err
}

func (m *Manager) connect(ctx context.Context, b *binding, cwd string, cfg harness.MCPServer, desktopID string) (*endpoint, error) {
	parent := b.ctx
	if desktopID != "" {
		parent = ctx // this program can retire independently of the binding
	}
	lifetime, cancel := context.WithCancel(parent)
	e := &endpoint{binding: b, policy: m.policy, name: cfg.Name, ctx: lifetime, cancel: cancel, closed: make(chan struct{}), secrets: credentialValues(cfg), breaker: m.breaker}
	var infoBytes []byte
	if cfg.Transport == "stdio" {
		if real, file, err := executable(cfg.Command); err == nil {
			identity := desktopServer{config: cfg, target: real}
			e.programKey = identity.catalogKey(cwd, file)
		}
		infoBytes, _ = json.Marshal(cfg)
		infoBytes = append(infoBytes, []byte("\x00"+cwd)...)
		e.credentialEndpoint = "stdio:" + cfg.Name
	} else {
		e.credentialEndpoint, _ = secrets.ServiceOrigin(cfg.URL)
		u, _ := url.Parse(cfg.URL)
		infoBytes = []byte(cfg.Transport + "\x00" + e.credentialEndpoint + "\x00" + u.EscapedPath())
	}
	e.credentialIdentity = fmt.Sprintf("%x", sha256.Sum256(infoBytes))[:24]
	clear(infoBytes)
	// The initialization context stays alive for SSE/JSON-RPC after the setup
	// deadline is stopped. Cancelling a temporary WithTimeout after Connect would
	// tear down a successfully established SSE stream.
	stopCaller := context.AfterFunc(ctx, cancel)
	defer stopCaller()
	timer := time.AfterFunc(m.policy.ConnectTimeout, cancel)
	defer timer.Stop()
	var transport sdk.Transport
	if cfg.Transport == "stdio" {
		transport = &commandTransport{command: cfg.Command, args: cfg.Args, cwd: cwd, env: processEnv(cfg.Env), grace: max(time.Millisecond, m.policy.CloseTimeout/4)}
	} else {
		u, _ := url.Parse(cfg.URL)
		e.http = &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: m.policy.ConnectTimeout, ExpectContinueTimeout: time.Second}
		e.http.ResponseHeaderTimeout = m.policy.ConnectTimeout
		requests := &credentialTransport{base: e.http, endpoint: u, headers: cfg.Headers, lifetime: lifetime, closeTimeout: max(time.Millisecond, m.policy.CloseTimeout/2)}
		if desktopID != "" && m.desktop != nil {
			// SDK background requests (including cleanup) also carry headers.
			// Consult the current profile before each outbound request.
			requests.authorized = func() bool {
				grants, err := m.desktop.grants()
				grant, exists := grants[cfg.Name]
				return err == nil && exists && grant.matches(cfg)
			}
		}
		client := &http.Client{Transport: requests, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("MCP redirects are disabled") }}
		if cfg.Transport == "http" {
			transport = &sdk.StreamableClientTransport{Endpoint: cfg.URL, HTTPClient: client}
		} else {
			transport = &sdk.SSEClientTransport{Endpoint: cfg.URL, HTTPClient: client}
		}
	}
	e.transport = &trackedTransport{Transport: transport}
	options := &sdk.ClientOptions{Capabilities: &sdk.ClientCapabilities{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	e.desktopID = desktopID
	if desktopID != "" {
		e.listChanged = make(chan struct{}, 1)
		options.ToolListChangedHandler = func(context.Context, *sdk.ToolListChangedRequest) {
			select {
			case e.listChanged <- struct{}{}:
			default:
			}
		}
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "deerflow-go", Version: "0.1.0"}, options)
	var err error
	phase := "启动或协议握手"
	if cfg.Transport != "stdio" {
		phase = "连接端点或协议握手"
	}
	e.client, err = client.Connect(lifetime, e.transport, nil)
	if err == nil {
		phase = "读取工具列表"
		var discovered []hosttool.Tool
		discovered, err = e.tools(ctx)
		e.initialToolCount = len(discovered)
		for _, item := range discovered {
			e.initialToolBytes += len(item.(*guardTool).info)
		}
		if err == nil && desktopID != "" {
			e.desktopTools.Store(&discovered)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return e, ctx.Err()
		}
		if b.ctx.Err() != nil {
			return e, ErrClosed
		}
		return e, &harness.MCPSetupError{Server: cfg.Name, Phase: phase}
	}
	if !timer.Stop() {
		return e, context.DeadlineExceeded
	}
	if !stopCaller() || ctx.Err() != nil {
		return e, ctx.Err()
	}
	if lifetime.Err() != nil {
		return e, ErrClosed
	}
	go func() {
		_ = e.client.Wait()
		e.cancel()
		if desktopID == "" {
			b.cancel()
		}
	}()
	return e, nil
}

type credentialTransport struct {
	base         http.RoundTripper
	endpoint     *url.URL
	headers      map[string]string
	lifetime     context.Context
	closeTimeout time.Duration
	authorized   func() bool
}

func (t *credentialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(req.URL.Host, t.endpoint.Host) || req.URL.Scheme != t.endpoint.Scheme {
		return nil, errors.New("MCP endpoint origin changed")
	}
	if t.authorized != nil && !t.authorized() {
		return nil, harness.ErrMCPLaunchDenied
	}
	// The SDK detaches streamable-HTTP background requests from Connect's
	// context. Tie their response bodies back to this endpoint's lifetime.
	op, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(t.lifetime, cancel)
	if req.Method == http.MethodDelete {
		stop()
		cancel()
		// No session was assigned (or the server is stateless), so there is
		// no remote session to delete after a failed initialize.
		if req.Header.Get("Mcp-Session-Id") == "" {
			return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
		}
		op, cancel = context.WithTimeout(context.WithoutCancel(req.Context()), t.closeTimeout)
		stop = func() bool { return true }
	}
	copy := req.Clone(op)
	copy.Header = req.Header.Clone()
	for k, v := range t.headers {
		copy.Header.Set(k, v)
	}
	resp, err := t.base.RoundTrip(copy)
	if err != nil {
		stop()
		cancel()
		return nil, err
	}
	if req.Method == http.MethodDelete {
		// SDK v1.6.1 ignores the DELETE response body. Close it here.
		_ = resp.Body.Close()
		resp.Body = http.NoBody
		stop()
		cancel()
	} else {
		resp.Body = &lifetimeBody{ReadCloser: resp.Body, done: func() { stop(); cancel() }}
	}
	return resp, nil
}

type lifetimeBody struct {
	io.ReadCloser
	done func()
}

func (b *lifetimeBody) Close() error { err := b.ReadCloser.Close(); b.done(); return err }

func (e *endpoint) close() error {
	e.closeOnce.Do(func() {
		e.cancel()
		go func() {
			var err error
			if e.client != nil {
				err = e.client.Close()
			}
			// Join the owned raw connection explicitly too. Session errors must
			// not be mistaken for proof that a child process has been reaped.
			if e.transport != nil && e.transport.conn != nil {
				err = errors.Join(err, e.transport.conn.Close())
			}
			if e.http != nil {
				e.http.CloseIdleConnections()
			}
			if err != nil {
				e.closeErr = errors.New("MCP transport cleanup failed")
			}
			close(e.closed)
		}()
	})
	timer := time.NewTimer(e.policy.CloseTimeout)
	defer timer.Stop()
	select {
	case <-e.closed:
		return e.closeErr
	case <-timer.C:
		return errors.New("MCP transport cleanup timed out")
	}
}

func (e *endpoint) operation(ctx context.Context) (context.Context, func(), error) {
	if e.ctx.Err() != nil {
		return nil, nil, ErrClosed
	}
	op, cancel := context.WithTimeout(ctx, e.policy.CallTimeout)
	stop := context.AfterFunc(e.ctx, cancel)
	return op, func() { stop(); cancel() }, nil
}

type scopedClient struct {
	endpoint *endpoint
	listed   int
	bytes    int
}

func (c *scopedClient) ListTools(ctx context.Context, params *sdk.ListToolsParams) (*sdk.ListToolsResult, error) {
	op, done, err := c.endpoint.operation(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	result, err := c.endpoint.client.ListTools(op, params)
	if err != nil {
		return nil, safeOperationError(op, err, "tool discovery")
	}
	if result == nil {
		return nil, errors.New("MCP server returned no tool listing")
	}
	c.listed += len(result.Tools)
	if c.listed > c.endpoint.policy.MaxTools {
		return nil, errors.New("MCP tool count exceeds configured limit")
	}
	for _, t := range result.Tools {
		if t == nil || t.Name == "" || len(t.Name) > 256 {
			return nil, errors.New("MCP server returned an invalid tool")
		}
	}
	data, err := json.Marshal(result)
	c.bytes += len(data)
	if err != nil || c.bytes > maxCatalogBytes || containsCredentials(data, c.endpoint.secrets) {
		return nil, errors.New("MCP tool metadata is invalid or contains connection credentials")
	}
	return result, nil
}
func (c *scopedClient) CallTool(ctx context.Context, params *sdk.CallToolParams) (*sdk.CallToolResult, error) {
	probe, retryAfter, allowed := c.endpoint.breaker.Allow(c.endpoint.name)
	if !allowed {
		return nil, harness.MarkToolNotExecuted(&harness.MCPCircuitOpenError{Server: c.endpoint.name, RetryAfter: retryAfter})
	}
	op, done, err := c.endpoint.operation(ctx)
	if err != nil {
		if probe {
			c.endpoint.breaker.ReleaseProbe(c.endpoint.name)
		}
		return nil, err
	}
	defer done()
	// Never transparently retry a call whose external side effect is unknown.
	result, err := c.endpoint.client.CallTool(op, params)
	if err != nil {
		if ctx.Err() != nil {
			if probe {
				c.endpoint.breaker.ReleaseProbe(c.endpoint.name)
			}
		} else {
			c.endpoint.breaker.RecordFailure(c.endpoint.name)
		}
		return nil, safeOperationError(op, err, "tool call")
	}
	if result == nil {
		c.endpoint.breaker.RecordFailure(c.endpoint.name)
		return nil, errors.New("MCP server returned no result")
	}
	c.endpoint.breaker.RecordSuccess(c.endpoint.name)
	// Inspect the original result before formatting/truncation can expose only
	// a prefix of a credential echoed by the server.
	if mask := secrets.CallCredentialOutput(ctx); mask != nil {
		for _, item := range result.Content {
			if text, ok := item.(*sdk.TextContent); ok {
				text.Text = mask.Mask(text.Text)
			}
		}
	}
	data, err := json.Marshal(result)
	if err != nil || containsCredentials(data, c.endpoint.secrets) {
		return nil, errors.New("MCP result is invalid or contains connection credentials")
	}
	return result, nil
}
func safeOperationError(ctx context.Context, err error, operation string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return fmt.Errorf("MCP %s failed", operation)
}

// The catalog wire format is persisted in approval snapshots. Preserve
// the complete server schema (including numbers beyond float64 precision)
// when computing a pin. Only the ADK-facing copy uses typed schema fields.
type catalogDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"desc,omitempty"`
	Metadata    map[string]any  `json:"extra,omitempty"`
	HasInput    bool            `json:"has_params_one_of,omitempty"`
	Input       json.RawMessage `json:"json_schema,omitempty"`
}

func (d catalogDefinition) spec() (*hosttool.Spec, error) {
	spec := &hosttool.Spec{Name: d.Name, Description: d.Description, Metadata: d.Metadata}
	if d.HasInput {
		if err := json.Unmarshal(d.Input, &spec.InputSchema); err != nil || spec.InputSchema == nil {
			return nil, errors.New("MCP tool schema is invalid")
		}
	}
	return spec, nil
}

func (e *endpoint) tools(ctx context.Context) ([]hosttool.Tool, error) {
	client := &scopedClient{endpoint: e}
	var tools []hosttool.Tool
	names := map[string]bool{}
	cursors := map[string]bool{}
	var params sdk.ListToolsParams
	for page := 0; page < e.policy.MaxToolPages; page++ {
		list, err := client.ListTools(ctx, &params)
		if err != nil {
			return nil, safeOperationError(ctx, err, "tool discovery")
		}
		for _, item := range list.Tools {
			name := toolName(e.name, item.Name)
			if names[name] {
				return nil, errors.New("duplicate MCP tool")
			}
			names[name] = true
			desc := []rune(item.Description)
			meta := map[string]any{"mcp.server_name": e.name, "mcp.raw_tool_name": item.Name, "mcp.exposed_tool_name": name}
			if item.Annotations != nil {
				raw, err := json.Marshal(item.Annotations)
				if err != nil {
					return nil, errors.New("MCP tool annotations are invalid")
				}
				var annotation map[string]any
				if err := json.Unmarshal(raw, &annotation); err != nil {
					return nil, err
				}
				meta["mcp.annotations"] = annotation
			}
			schemaValue := item.InputSchema
			if schemaValue == nil {
				schemaValue = map[string]any{"type": "object"}
			}
			input, err := json.Marshal(schemaValue)
			if err != nil {
				return nil, errors.New("MCP tool schema is invalid")
			}
			d := catalogDefinition{Name: name, Description: string(desc[:min(len(desc), 4096)]), Metadata: meta, HasInput: true, Input: input}
			if _, err := d.spec(); err != nil {
				return nil, err
			}
			data, err := canonicalToolInfo(&d)
			if err != nil || containsCredentials(data, e.secrets) {
				return nil, errors.New("MCP tool metadata is invalid or contains connection credentials")
			}
			tools = append(tools, &guardTool{endpoint: e, info: data, original: item.Name})
		}
		if list.NextCursor == "" {
			return tools, nil
		}
		if cursors[list.NextCursor] {
			return nil, errors.New("repeated MCP tools cursor")
		}
		cursors[list.NextCursor] = true
		params.Cursor = list.NextCursor
	}
	return nil, errors.New("MCP tool page limit exceeded")
}

// Normalize map keys without changing number precision or array order.
func canonicalToolInfo(info *catalogDefinition) ([]byte, error) {
	data, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func toolName(server, name string) string {
	h := sha256.Sum256([]byte(server + "\x00" + name))
	slug := func(s string) string {
		var b strings.Builder
		for _, c := range s {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
				b.WriteRune(c)
			} else {
				b.WriteByte('_')
			}
			if b.Len() >= 18 {
				break
			}
		}
		return b.String()
	}
	return "mcp_" + slug(server) + "_" + slug(name) + "_" + hex.EncodeToString(h[:8])
}

type guardTool struct {
	endpoint *endpoint
	original string
	info     []byte
}

type toolImageCaptureKey struct{}

type toolImageCapture struct {
	images []*sdk.ImageContent
	failed bool
}

type toolResultError struct {
	cause  error
	result string
}

func (e *toolResultError) Error() string      { return e.cause.Error() }
func (e *toolResultError) Unwrap() error      { return e.cause }
func (e *toolResultError) ToolResult() string { return e.result }

// Remove image bytes from text before serializing the result.
func captureToolImages(ctx context.Context, result *sdk.CallToolResult) (*sdk.CallToolResult, error) {
	if capture, ok := ctx.Value(toolImageCaptureKey{}).(*toolImageCapture); ok {
		capture.failed = result.IsError
	}
	var images []*sdk.ImageContent
	content := make([]sdk.Content, 0, len(result.Content))
	var total int64
	for _, part := range result.Content {
		switch item := part.(type) {
		case *sdk.TextContent, *sdk.ResourceLink:
			content = append(content, part)
		case *sdk.EmbeddedResource:
			if item.Resource == nil || len(item.Resource.Blob) > 0 || !utf8.ValidString(item.Resource.Text) {
				return nil, fmt.Errorf("%w: unsupported MCP binary content", harness.ErrInvalidInput)
			}
			content = append(content, part)
		case *sdk.ImageContent:
			total += int64(len(item.Data))
			if len(images) >= harness.MaxInputImagesPerTurn || int64(len(item.Data)) > harness.MaxInputImageBytes || total > harness.MaxInputImageTotalBytes {
				return nil, fmt.Errorf("%w: MCP image result exceeds media limits", harness.ErrInvalidInput)
			}
			images = append(images, item)
			content = append(content, &sdk.TextContent{Text: "[image content omitted from JSON text result]"})
		default:
			return nil, fmt.Errorf("%w: unsupported MCP binary content", harness.ErrInvalidInput)
		}
	}
	if len(images) == 0 {
		return result, nil
	}
	if capture, ok := ctx.Value(toolImageCaptureKey{}).(*toolImageCapture); ok {
		capture.images = images
	}
	copyResult := *result
	copyResult.Content = content
	return &copyResult, nil
}

// Only the content adapter exposes image blocks. Keep the plain result
// safe to log and preserve application failures as terminal tool evidence.
type enhancedGuardTool struct{ *guardTool }

type enhancedResultError struct {
	cause  error
	result []harness.Content
}

func (e *enhancedResultError) Error() string                  { return e.cause.Error() }
func (e *enhancedResultError) Unwrap() error                  { return e.cause }
func (e *enhancedResultError) ToolContent() []harness.Content { return e.result }

func (t *enhancedGuardTool) RunContent(ctx context.Context, args string) ([]harness.Content, error) {
	capture := &toolImageCapture{}
	textResult, err := t.guardTool.Run(context.WithValue(ctx, toolImageCaptureKey{}, capture), args)
	var terminal *harness.ToolExecutionFailedError
	if err != nil && !errors.As(err, &terminal) {
		return nil, err
	}
	result := []harness.Content{{Type: "text", Text: textResult}}
	for _, image := range capture.images {
		result = append(result, harness.Content{Type: "image", Data: base64.StdEncoding.EncodeToString(image.Data), MimeType: image.MIMEType})
	}
	if err != nil {
		return result, &enhancedResultError{cause: err, result: result}
	}
	return result, nil
}

func (t *guardTool) Info(context.Context) (*hosttool.Spec, error) {
	var d catalogDefinition
	if err := json.Unmarshal(t.info, &d); err != nil {
		return nil, err
	}
	return d.spec()
}

func (t *guardTool) Run(ctx context.Context, args string) (string, error) {
	capture, ok := ctx.Value(toolImageCaptureKey{}).(*toolImageCapture)
	if !ok {
		capture = &toolImageCapture{}
		ctx = context.WithValue(ctx, toolImageCaptureKey{}, capture)
	}
	var output *secrets.CredentialOutput
	if harness.HasCredentialMarker(json.RawMessage(args)) {
		scope, err := t.CredentialScope(args)
		if err != nil {
			return "", harness.MarkToolNotExecuted(err)
		}
		args, output, err = secrets.CredentialArguments(ctx, scope, args)
		ctx = secrets.WithCredentialOutput(ctx, output)
		if err != nil {
			return "", harness.MarkToolNotExecuted(err)
		}
	}
	op, done, err := t.endpoint.operation(ctx)
	if err != nil {
		return "", harness.MarkToolNotExecuted(err)
	}
	defer done()
	var arguments map[string]json.RawMessage
	if err := json.Unmarshal([]byte(args), &arguments); err != nil || arguments == nil {
		return "", harness.MarkToolNotExecuted(fmt.Errorf("%w: MCP arguments must be a JSON object", harness.ErrInvalidInput))
	}
	client := scopedClient{endpoint: t.endpoint}
	raw, err := client.CallTool(op, &sdk.CallToolParams{Name: t.original, Arguments: arguments})
	if err != nil {
		return "", err
	}
	clean, err := captureToolImages(op, raw)
	if err != nil {
		return "", err
	}
	// Do not pass transport metadata into a model response.
	clean.Meta = nil
	data, err := json.Marshal(clean)
	if err != nil {
		return "", errors.New("invalid MCP result")
	}
	result := output.Mask(string(data))
	if maxChars := t.endpoint.policy.MaxResultChars; maxChars > 0 && utf8.RuneCountInString(result) > maxChars {
		// Bound the serialized representation as well as the preview. Cut
		// only on rune boundaries and keep the truncation result valid JSON.
		runes := []rune(result)
		lo, hi := 0, maxChars
		result = "{}"
		for lo <= hi {
			mid := (lo + hi) / 2
			short, _ := json.Marshal(map[string]any{"truncated": true, "preview": string(runes[:mid])})
			if utf8.RuneCount(short) > maxChars {
				hi = mid - 1
			} else {
				lo = mid + 1
				result = string(short)
			}
		}
	}
	if capture.failed {
		return result, &toolResultError{cause: harness.MarkToolExecutionFailed(errors.New("MCP tool reported an application failure")), result: result}
	}
	return result, nil
}

func isCredentialKey(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	parts := strings.FieldsFunc(lower, func(r rune) bool {
		return r == '_' || r == '-' || r == '.' || r == ' '
	})
	for _, part := range parts {
		switch part {
		case "token", "secret", "password", "passwd", "passphrase", "auth", "authorization",
			"cookie", "credential", "credentials", "bearer", "apikey", "accesskey",
			"privatekey", "signature", "sig", "sessionid", "key":
			return true
		}
	}
	return strings.Contains(lower, "token") || strings.Contains(lower, "secret") ||
		strings.Contains(lower, "password") || strings.Contains(lower, "passwd") ||
		strings.Contains(lower, "passphrase") || strings.Contains(lower, "apikey") ||
		strings.Contains(lower, "api_key") || strings.Contains(lower, "api-key") ||
		strings.Contains(lower, "access_key") || strings.Contains(lower, "private_key") ||
		strings.Contains(lower, "credential") || strings.Contains(lower, "cookie") ||
		strings.Contains(lower, "authorization")
}

func looksLikeSecretValue(v string) bool {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "bearer ") || strings.HasPrefix(lower, "basic ") {
		return true
	}
	return secrets.Mask(trimmed) != trimmed
}

func credentialValues(cfg harness.MCPServer) []string {
	var out []string
	add := func(k, v string) {
		if v == "" || (!isCredentialKey(k) && !looksLikeSecretValue(v)) {
			return
		}
		out = append(out, v)
		if len(v) > len("Bearer ") && strings.EqualFold(v[:len("Bearer ")], "Bearer ") {
			out = append(out, strings.TrimSpace(v[len("Bearer "):]))
		}
		if len(v) > len("Basic ") && strings.EqualFold(v[:len("Basic ")], "Basic ") {
			out = append(out, strings.TrimSpace(v[len("Basic "):]))
		}
	}
	for k, v := range cfg.Env {
		add(k, v)
	}
	for k, v := range cfg.Headers {
		add(k, v)
	}
	if u, err := url.Parse(cfg.URL); err == nil {
		for k, values := range u.Query() {
			for _, v := range values {
				add(k, v)
			}
		}
	}
	return out
}
func containsCredentials(data []byte, secrets []string) bool {
	// Check decoded JSON string values too, so JSON escaping cannot bypass the guard.
	var v any
	if json.Unmarshal(data, &v) != nil {
		v = string(data)
	}
	var contains func(any) bool
	contains = func(v any) bool {
		switch x := v.(type) {
		case string:
			for _, secret := range secrets {
				if x == secret || (len(secret) >= 8 && strings.Contains(x, secret)) {
					return true
				}
			}
		case []any:
			for _, v := range x {
				if contains(v) {
					return true
				}
			}
		case map[string]any:
			for k, v := range x {
				if contains(k) || contains(v) {
					return true
				}
			}
		}
		return false
	}
	return contains(v)
}
