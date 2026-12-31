// Copyright (c) 2026 Ryan McGuinness
// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package runtime

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3/option"
	"github.com/retail-cortex/blitz/pkg/chatgpt"
	"github.com/retail-cortex/blitz/pkg/config"
	"github.com/retail-cortex/blitz/pkg/engine/tiers"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"
)

// CFG-45d, CA-11, CA-110: a catalog entry overrides both a guessed window
// and a known API family without changing either outside plan mode.
func TestChatGPTModelCapabilities(t *testing.T) {
	for _, name := range []string{"gpt-6.3-astra", "gpt-5.6-luna"} {
		before := Info("", "openai", name)
		info := Info("", "openai", name)
		applyPlanInfo(&info, chatgpt.Model{MaxContextWindow: 872000})
		require.Equal(t, before, info)
		m := chatgpt.Model{ContextWindow: 272000, MaxContextWindow: 872000, InputModalities: []string{"text", "image"}, Reasoning: []chatgpt.ReasoningLevel{{Effort: "xhigh"}}}
		applyPlanInfo(&info, m)
		require.Equal(t, 272000, info.ContextWindow)
		require.False(t, info.Guess(factContext))
		require.True(t, info.Vision && info.Effort)
		require.Equal(t, ThinkingAdaptive, info.Thinking)
		room := 272000 - info.MaxOutput
		require.Equal(t, room-room/10, info.CompactionPoint(config.DefaultTokenThreshold))
		require.Equal(t, 50000, info.CompactionPoint(50000))
		require.Equal(t, before, Info("", "openai", name))
		applyPlanInfo(&info, chatgpt.Model{ContextWindow: 500000, InputModalities: []string{"text"}, Reasoning: []chatgpt.ReasoningLevel{}})
		require.Equal(t, 500000, info.ContextWindow)
		require.False(t, info.Vision || info.Effort)
	}
}

func TestChatGPTToolSettings(t *testing.T) {
	body := map[string]any{"parallel_tool_calls": true, "reasoning": map[string]any{"effort": "high"}}
	m := chatgpt.Model{Parallel: ptr(false), Search: ptr(true), Reasoning: []chatgpt.ReasoningLevel{{Effort: "xhigh"}}}
	planSettings(body, m, "xhigh")
	require.NotContains(t, body, "parallel_tool_calls")
	require.Equal(t, "xhigh", body["reasoning"].(map[string]any)["effort"])
	require.Equal(t, []string{ptWebSearch}, planTools(m, nil))
	planSettings(body, m, "minimal")
	require.NotContains(t, body, "reasoning")
	m.Search = ptr(false)
	require.Empty(t, planTools(m, []string{ptWebSearch}))
	m.Search = nil
	require.Equal(t, []string{ptWebSearch}, planTools(m, []string{ptWebSearch}))
}

func TestChatGPTProviderBoundaries(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.LLM.OpenAI.Auth = "chatgpt"
	cfg.LLM.OpenAI.APIKey = "saved"
	cfg.Audio.Model = "openai/tts-1"
	_, err := NewSpeaker(t.Context(), cfg)
	require.ErrorContains(t, err, "API key mode")
	_, err = NewEmbedder(t.Context(), cfg, "openai/text-embedding-3-small")
	require.ErrorContains(t, err, "API key mode")
	_, err = newOpenAIDrawer(t.Context(), cfg, "gpt-image-1")
	require.ErrorContains(t, err, "API key mode")
	require.Equal(t, "active", ResolveTierRef(cfg, tiers.Settings{}, "openai", "active", tiers.Mid, nil))
	cfg.LLM.OpenAI.Auth = ""
	require.Equal(t, "gpt-5", ResolveTierRef(cfg, tiers.Settings{}, "openai", "active", tiers.Mid, nil))
}

func TestChatGPTProviderIsolation(t *testing.T) {
	llm := config.DefaultConfig().LLM
	llm.OpenAI.Auth = "chatgpt"
	llm.OpenAI.APIKey = "saved-key"
	llm.OpenAI.BaseURL = "https://gateway.invalid/v1"
	llm.Ollama.BaseURL = "http://localhost:11434/v1"
	key, base, _, err := openAIKey(t.Context(), llm, "openai", policyFrom(llm))
	require.NoError(t, err)
	require.Equal(t, "https://api.openai.com/v1", base)
	require.NotEqual(t, llm.OpenAI.APIKey, key)
	key, base, _, err = openAIKey(t.Context(), llm, "ollama", policyFrom(llm))
	require.NoError(t, err)
	require.Equal(t, llm.Ollama.BaseURL, base)
	require.Equal(t, "ollama", key)
	llm.OpenAI.Auth = ""
	key, base, _, err = openAIKey(t.Context(), llm, "openai", policyFrom(llm))
	require.NoError(t, err)
	require.Equal(t, llm.OpenAI.BaseURL, base)
	require.Equal(t, llm.OpenAI.APIKey, key)
}

// Exercise the same SDK, middleware order and tool-result replay as a
// delegated call. Only authorization and the remote endpoint are replaced.
func TestChatGPTToolLoop(t *testing.T) {
	t.Setenv("OPENAI_PROJECT_ID", "other-project")
	t.Setenv("OPENAI_ORG_ID", "other-org")
	const call = "event: response.output_item.done\ndata: " + `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_9","name":"read_file","arguments":"{}","status":"completed"}}` + "\n\n"
	const end = "event: response.completed\ndata: " + `{"type":"response.completed","response":{"status":"completed","output":[]}}` + "\n\n"
	g := newFakeGateway(t, [2]any{200, call + end}, [2]any{200, gwText}, [2]any{200, `{"status":"completed","error":{"message":"quota exceeded"},"output":[]}`}, [2]any{200, call})
	mw := func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		return sendPlanRequest(req, next, func(r *http.Request) error {
			r.Header.Set("Authorization", "Bearer fake-plan")
			return nil
		})
	}
	m, err := newOpenAIModel(t.Context(), "gpt-test", "placeholder", g.URL+"/v1", option.WithMiddleware(mw), option.WithMaxRetries(0))
	require.NoError(t, err)
	text, calls, err := callAPI(t.Context(), m, helloRequest())
	require.NoError(t, err)
	require.Empty(t, text)
	require.Len(t, calls, 1)
	require.Equal(t, "read_file", calls[0].Name)
	require.Equal(t, "call_9", calls[0].ID)
	next := helloRequest()
	next.Contents = append(next.Contents,
		&genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: calls[0]}}},
		&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "call_9", Name: "read_file", Response: map[string]any{"text": "example"}}}}})
	text, _, err = callAPI(t.Context(), m, next)
	require.NoError(t, err)
	require.Equal(t, "One cell, c1, alive.", text)
	got := g.requests()
	require.Len(t, got, 2)
	for _, r := range got {
		require.Equal(t, "Bearer fake-plan", r.Header.Get("Authorization"))
		require.Empty(t, r.Header.Get("OpenAI-Project"))
		require.Empty(t, r.Header.Get("OpenAI-Organization"))
		require.Equal(t, true, r.Body["stream"])
		require.Equal(t, false, r.Body["store"])
		require.NotContains(t, r.Body, "max_output_tokens")
	}
	input, err := json.Marshal(got[1].Body["input"])
	require.NoError(t, err)
	require.Contains(t, string(input), `"type":"function_call_output"`)
	require.Contains(t, string(input), `"call_id":"call_9"`)
	_, _, err = callAPI(t.Context(), m, helloRequest())
	require.ErrorContains(t, err, "quota exceeded")
	_, calls, err = callAPI(t.Context(), m, helloRequest())
	require.ErrorContains(t, err, "ended before it was complete")
	require.Empty(t, calls)
}

func TestChatGPTResponseFormat(t *testing.T) {
	const doc = `{"id":"resp_test","status":"completed","output":[]}`
	const data = "data: " + `{"type":"response.completed","response":` + doc + "}\n\n"
	const events = "event: response.completed\n" + data
	for _, tc := range []struct {
		name, header, input, wantType, want string
		stream, fail                        bool
	}{
		{"subagent", "", events, "application/json", doc, false, false},
		{"data only", "", data, "application/json", doc, false, false},
		{"keepalive", "", ": ping\r\n\r\n" + events, "application/json", doc, false, false},
		{"parent", "", events, "text/event-stream", events, true, false},
		{"typed", "text/event-stream; charset=utf-8", events, "application/json", doc, false, false},
		{"whole", "", doc, "application/json", doc, false, false},
		{"generic type", "application/octet-stream", data, "application/json", doc, false, false},
		{"plain type", "text/plain; charset=utf-8", events, "application/json", doc, false, false},
		{"unknown format", "text/html", "<html>gateway</html>", "", "", false, true},
		{"empty", "", "", "", "", false, true},
		{"html", "", "<html>gateway</html>", "", "", false, true},
		{"interrupted", "", "data: [DONE]\n\n", "", "", false, true},
		{"failed", "", "data: " + `{"type":"response.failed","response":{"status":"failed"}}` + "\n\n", "application/json", `{"status":"failed"}`, false, false},
		{"unfinished tool", "", "data: " + `{"type":"response.output_item.done","item":{"type":"function_call","call_id":"abc"}}` + "\n\n", "", "", false, true},
		{"invalid parent", "application/json", "not-json", "", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := &http.Response{Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.input))}
			if tc.header != "" {
				res.Header.Set("Content-Type", tc.header)
			}
			err := normalizePlanResponse(res, tc.stream)
			defer res.Body.Close()
			if (err != nil) != tc.fail {
				t.Fatalf("unexpected result %v", err)
			}
			if tc.fail {
				return
			}
			b, err := io.ReadAll(res.Body)
			if err != nil || string(b) != tc.want || res.Header.Get("Content-Type") != tc.wantType {
				t.Fatalf("body %q header %v error %v", b, res.Header, err)
			}
		})
	}
}

func TestChatGPTWholeParent(t *testing.T) {
	for _, header := range []string{"", "application/json; charset=utf-8"} {
		for _, status := range []string{"completed", "failed"} {
			doc := `{"id":"test","status":"` + status + `","output":[]}`
			res := &http.Response{Header: make(http.Header), Body: io.NopCloser(strings.NewReader(doc))}
			res.Header.Set("Content-Type", header)
			if err := normalizePlanResponse(res, true); err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(res.Body)
			res.Body.Close()
			prefix := "event: response." + status + "\ndata: "
			data, ok := strings.CutPrefix(string(b), prefix)
			var event struct {
				Type     string
				Response json.RawMessage
			}
			if err != nil || !isEventStream(res) || !ok || json.Unmarshal([]byte(data), &event) != nil || event.Type != "response."+status || string(event.Response) != doc {
				t.Fatalf("unexpected event %q, err %v", b, err)
			}
		}
	}
}

func TestChatGPTStreamItems(t *testing.T) {
	const reason = `{"id":"r","type":"reasoning","encrypted_content":"opaque"}`
	const call = `{"type":"function_call","id":"fc","call_id":"c","name":"demo","arguments":"{}"}`
	const msg = `{"type":"message","id":"m","content":[]}`
	const first = "data: " + `{"type":"response.output_item.done","output_index":0,"item":` + reason + "}\n\n"
	const second = "data: " + `{"type":"response.output_item.done","output_index":1,"item":` + call + "}\n\n"
	for _, tc := range []struct{ name, prefix, output, want string }{
		{"empty", first + second, "", reason + "," + call},
		{"partial", first + second, msg, reason + "," + call + "," + msg},
		{"duplicate", first + second + second, reason + "," + call, reason + "," + call},
		{"missing middle", second, reason + "," + msg, reason + "," + call + "," + msg},
		{"out of order", second + first, msg, reason + "," + call + "," + msg},
		{"richer reasoning", first, `{"id":"r","type":"reasoning"}` + "," + msg, reason + "," + msg},
		{"call identity", second, reason + `,{"type":"function_call","call_id":"c"}`, reason + "," + call},
		{"no events", "", msg, msg},
		{"repeated call", second + "data: " + `{"type":"response.output_item.done","output_index":2,"item":` + call + "}\n\n", reason, reason + "," + call},
		{"sparse indexes", "data: " + `{"type":"response.output_item.done","output_index":999999999,"item":` + call + "}\n\n", reason + "," + msg, reason + "," + msg + "," + call},
		{"missing index", "data: " + `{"type":"response.output_item.done","item":` + msg + "}\n\n", "", msg},
		{"bad item", "data: " + `{"type":"response.output_item.done","item":null}` + "\n\n", msg, msg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := tc.prefix + "data: " + `{"type":"response.completed","response":{"usage":{"total_tokens":42},"output":[` + tc.output + "]}}\n\n"
			res := &http.Response{Body: io.NopCloser(strings.NewReader(data))}
			if err := normalizePlanResponse(res, false); err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			var got struct {
				Output json.RawMessage
				Usage  json.RawMessage
			}
			if err := json.NewDecoder(res.Body).Decode(&got); err != nil || string(got.Output) != "["+tc.want+"]" || string(got.Usage) != `{"total_tokens":42}` {
				t.Fatalf("unexpected output %s usage %s err %v", got.Output, got.Usage, err)
			}
		})
	}
}

func TestChatGPTContract(t *testing.T) {
	raw := []byte(`{"model":"demo","input":[{"type":"message","role":"system","content":"instructions"},{"role":"user","content":"hi"}],"tools":[{"type":"function","name":"demo"}],"store":true,"temperature":1,"previous_response_id":"x"}`)
	b, err := planBody(raw)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Stream, Store bool
		Input         []struct{ Type, Role string }
		Temperature   any
		Previous      any `json:"previous_response_id"`
	}
	if err = json.Unmarshal(b, &v); err != nil || !v.Stream || v.Store || v.Temperature != nil || v.Previous != nil || len(v.Input) != 3 || v.Input[0].Type != "additional_tools" || v.Input[1].Role != "developer" {
		t.Fatalf("bad plan request %s", b)
	}
	for _, bad := range []string{`{"input":[{"type":"item_reference"}]}`, `{"input":"hello","tools":[{"type":"computer_use"}]}`, `{}`} {
		if _, err := planBody([]byte(bad)); err == nil {
			t.Fatal("accepted incompatible request")
		}
	}
}
