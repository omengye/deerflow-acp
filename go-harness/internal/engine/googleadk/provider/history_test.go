package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

// Both users deliberately have the same session and call IDs. Their initial
// responses overlap in time, and a single agent serves both users.
func TestConcurrentMultiCallHistory(t *testing.T) {
	for _, key := range []string{"OPENAI_API_KEY", "OPENAI_ADMIN_KEY", "OPENAI_ORG_ID", "OPENAI_PROJECT_ID", "OPENAI_CUSTOM_HEADERS", "OPENAI_WEBHOOK_SECRET"} {
		t.Setenv(key, "")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	both := make(chan struct{})
	var initial, requests, effects, edits, switches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		input := gjson.GetBytes(body, "input")
		user := "alpha"
		if strings.Contains(input.Raw, "beta") {
			user = "beta"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if !strings.Contains(input.Raw, "function_call_output") {
			if initial.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-ctx.Done():
				t.Error("other session did not reach the endpoint")
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", fmt.Sprintf(strings.ReplaceAll(`{"type":"response.completed","response":{"status":"completed","output":[
                {"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"%[1]s_1"},
                {"type":"function_call","name":"lookup","id":"fc_1","call_id":"call_1","arguments":"{\"path\":\"one\"}"},
                {"type":"reasoning","id":"rs_2","summary":[],"encrypted_content":"%[1]s_2"},
                {"type":"function_call","name":"lookup","id":"fc_2","call_id":"call_2","arguments":"{\"path\":\"two\"}"}
            ]}}`, "\n", ""), user))
			return
		}
		edited := strings.Contains(input.Raw, "modified")
		if edited {
			edits.Add(1)
		}
		if gjson.GetBytes(body, "model").String() == "second" {
			switches.Add(1)
		}
		expectPrivate := !edited && gjson.GetBytes(body, "model").String() == "first"
		items := input.Array()
		var calls, private int
		for i, item := range items {
			switch item.Get("type").String() {
			case "function_call":
				calls++
				if !expectPrivate {
					continue
				}
				n := fmt.Sprint(calls)
				if i == 0 || items[i-1].Get("encrypted_content").String() != user+"_"+n || items[i-1].Get("id").String() != "rs_"+n ||
					item.Get("id").String() != "fc_"+n || item.Get("call_id").String() != "call_"+n {
					t.Errorf("wrong binding for %s call %s: %s", user, n, input.Raw)
				}
			case "reasoning":
				private++
			}
		}
		if calls != 2 || (expectPrivate && private != 2) || (!expectPrivate && (private != 0 || strings.Contains(input.Raw, "fc_"))) {
			t.Errorf("expected two calls, private=%t: %s", expectPrivate, input.Raw)
		}
		fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`+"\n\n")
	}))
	defer server.Close()
	type input struct {
		Path string `json:"path"`
	}
	type output struct {
		Path string `json:"path"`
	}
	lookup, err := functiontool.New(functiontool.Config{Name: "lookup", Description: "Look up a path."}, func(_ agent.Context, in input) (output, error) {
		effects.Add(1)
		return output(in), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions := session.InMemoryService()
	newRunner := func(name string) *runner.Runner {
		cfg := llmagent.Config{Name: "test", Tools: []tool.Tool{lookup}}
		cfg.BeforeModelCallbacks = []llmagent.BeforeModelCallback{func(ctx agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
			if ctx.UserContent().Parts[0].Text == "edit" {
				req.Contents = slices.Clone(req.Contents)
				req.Contents[0] = genai.NewContentFromText(ctx.UserID()+" modified", genai.RoleUser)
			}
			return nil, nil
		}}
		client := openaimodel.ClientConfig{API: openaimodel.APIResponses, BaseURL: server.URL + "/v1", APIKey: "fake", HTTPClient: server.Client()}
		if err := Configure(&client, name, &cfg); err != nil {
			t.Fatal(err)
		}
		cfg.Model, err = openaimodel.NewModel(ctx, name, &client)
		if err != nil {
			t.Fatal(err)
		}
		a, err := llmagent.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		run, err := runner.New(runner.Config{AppName: "test", Agent: a, SessionService: sessions, AutoCreateSession: true})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	first, second := newRunner("first"), newRunner("second")
	var wg sync.WaitGroup
	for _, user := range []string{"alpha", "beta"} {
		wg.Go(func() {
			for _, turn := range []struct {
				run    *runner.Runner
				prompt string
			}{{first, user}, {first, "edit"}, {second, "switch"}} {
				for _, err := range turn.run.Run(ctx, user, "session", genai.NewContentFromText(turn.prompt, genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 2}) {
					if err != nil {
						t.Errorf("%s/%s: %v", user, turn.prompt, err)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	if edits.Load() != 2 || switches.Load() != 2 {
		t.Errorf("edited requests=%d switched requests=%d", edits.Load(), switches.Load())
	}
	if initial.Load() != 2 || requests.Load() != 8 || effects.Load() != 4 {
		t.Errorf("first=%d requests=%d effects=%d", initial.Load(), requests.Load(), effects.Load())
	}
}
