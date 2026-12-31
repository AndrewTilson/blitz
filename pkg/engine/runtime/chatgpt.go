// Copyright (c) 2026 Ryan McGuinness
// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package runtime

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/openai/openai-go/v3/option"
	"github.com/retail-cortex/blitz/pkg/chatgpt"
)

func planModel(name string) chatgpt.Model {
	return chatgpt.Lookup(canonicalModel(name))
}

// CFG-45d, CA-11: use the account's default window, not its optional
// ceiling. Keep the built-in guesses where discovery has no answer.
func applyPlanInfo(info *ModelInfo, m chatgpt.Model) {
	if m.ContextWindow > 0 {
		info.ContextWindow = m.ContextWindow
		info.Guesses = without(info.Guesses, factContext)
	}
	if len(m.InputModalities) > 0 {
		info.Vision = slices.Contains(m.InputModalities, "image")
		info.Guesses = without(info.Guesses, factVision)
	}
	if m.Reasoning != nil {
		info.Thinking = ThinkingNone
		info.Effort = len(m.Reasoning) > 0
		if info.Effort {
			info.Thinking = ThinkingAdaptive
			info.Sampling = false
		}
		info.Guesses = without(info.Guesses, factThinking)
	}
}

func planTools(m chatgpt.Model, fallback []string) []string {
	if m.Search == nil {
		return fallback
	}
	if *m.Search {
		return []string{ptWebSearch}
	}
	return nil
}

// Preserve exact efforts such as xhigh that the common adapter maps to
// high. Leave the choice to the model if the requested level is absent.
func planSettings(body map[string]any, m chatgpt.Model, effort string) {
	if m.Parallel != nil && !*m.Parallel {
		delete(body, "parallel_tool_calls")
	}
	if m.Reasoning == nil {
		return
	}
	reasoning, _ := body["reasoning"].(map[string]any)
	if len(m.Reasoning) == 0 {
		delete(body, "reasoning")
		return
	}
	if effort == "" {
		effort, _ = reasoning["effort"].(string)
	}
	if effort == "" {
		return
	}
	if slices.ContainsFunc(m.Reasoning, func(l chatgpt.ReasoningLevel) bool { return l.Effort == effort }) {
		if reasoning == nil {
			reasoning = map[string]any{}
			body["reasoning"] = reasoning
		}
		reasoning["effort"] = effort
	} else {
		delete(reasoning, "effort")
		if len(reasoning) == 0 {
			delete(body, "reasoning")
		}
	}
}

func planOptions(pol retryPolicy) (string, string, []option.RequestOption, error) {
	c := *pol.httpClient()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	opts := append(pol.openAIOptions(), option.WithHTTPClient(&c), option.WithMiddleware(planRequest))
	return "chatgpt-plan", chatgpt.Base, opts, nil
}

// planBody applies OpenAI's stateless plan contract. Tool execution remains
// local and goes through Blitz's normal approval and sandbox policies.
func planBody(raw []byte) ([]byte, error) {
	return planBodyWithEffort(raw, "")
}

func planBodyWithEffort(raw []byte, effort string) ([]byte, error) {
	var source map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&source); err != nil {
		return nil, err
	}
	body := map[string]any{"stream": true, "store": false}
	for _, k := range []string{"model", "instructions", "reasoning", "parallel_tool_calls", "text", "tool_choice", "prompt_cache_key"} {
		if v, ok := source[k]; ok {
			body[k] = v
		}
	}
	input := []any{}
	var hosted, local []any
	tools, _ := source["tools"].([]any)
	for _, v := range tools {
		tool, _ := v.(map[string]any)
		switch tool["type"] {
		case "function", "custom":
			local = append(local, v)
		case "web_search", "namespace":
			hosted = append(hosted, v)
		default:
			return nil, errors.New("this hosted tool is unavailable on ChatGPT plans")
		}
	}
	if len(local) > 0 {
		input = append(input, map[string]any{"role": "developer", "type": "additional_tools", "tools": local})
	}
	if len(hosted) > 0 {
		body["tools"] = hosted
	}
	switch items := source["input"].(type) {
	case string:
		input = append(input, map[string]any{"role": "user", "content": items})
	case []any:
		for _, v := range items {
			item, _ := v.(map[string]any)
			if item["role"] == "system" {
				item["role"] = "developer"
			}
			if item["type"] == "item_reference" {
				return nil, errors.New("ChatGPT plans require full conversation history")
			}
			input = append(input, v)
		}
	default:
		return nil, errors.New("missing ChatGPT input")
	}
	body["input"] = input
	name, _ := body["model"].(string)
	planSettings(body, planModel(name), effort)
	return json.Marshal(body)
}

func planRequest(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	return sendPlanRequest(req, next, chatgpt.Authorize)
}

func sendPlanRequest(req *http.Request, next option.MiddlewareNext, authorize func(*http.Request) error) (*http.Response, error) {
	raw, err := requestBody(req)
	if err != nil {
		return nil, err
	}
	body, err := planBodyWithEffort(raw, effortFrom(req.Context()))
	if err != nil {
		return nil, err
	}
	r := req.Clone(req.Context())
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	r.Body, _ = r.GetBody()
	r.ContentLength = int64(len(body))
	r.Header.Del("Content-Length")
	r.Header.Del("OpenAI-Organization")
	r.Header.Del("OpenAI-Project")
	r.Header.Set("Accept", "text/event-stream")
	if err = authorize(r); err != nil {
		return nil, err
	}
	res, err := next(r)
	r.Header.Del("Authorization")
	if err != nil || res.StatusCode != 200 {
		return res, err
	}
	if err = normalizePlanResponse(res, streamRequested(raw)); err != nil {
		res.Body.Close()
		return nil, err
	}
	return res, nil
}

// A plan request always asks for SSE, even for non-streaming callers such
// as invoke_agent. Some replies omit Content-Type. Inspect only a bounded
// prefix, leaving the complete body available to the stream reader.
func normalizePlanResponse(res *http.Response, stream bool) error {
	if res.Body == nil {
		return errors.New("ChatGPT returned no response body")
	}
	if res.Header == nil {
		res.Header = make(http.Header)
	}
	media, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";")
	switch strings.ToLower(strings.TrimSpace(media)) {
	case "text/event-stream":
		res.Header.Set("Content-Type", "text/event-stream")
	case "application/json":
		res.Header.Set("Content-Type", "application/json")
	case "", "application/octet-stream", "text/plain":
		reader := bufio.NewReader(res.Body)
		res.Body = struct {
			io.Reader
			io.Closer
		}{reader, res.Body}
		prefix, err := reader.Peek(6)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		start := strings.TrimSpace(string(prefix))
		switch {
		case strings.HasPrefix(start, "{"):
			res.Header.Set("Content-Type", "application/json")
		case strings.HasPrefix(start, ":"), strings.HasPrefix(start, "data:"), strings.HasPrefix(start, "event:"), strings.HasPrefix(start, "id:"):
			res.Header.Set("Content-Type", "text/event-stream")
		default:
			return errors.New("ChatGPT returned an unrecognized response format")
		}
	default:
		return errors.New("ChatGPT returned an unexpected content type")
	}
	if isEventStream(res) {
		if stream {
			return nil
		}
		if err := foldStreamWithItems(res, planItems{}); err != nil {
			return err
		}
	}
	if err := fixResponse(res); err != nil {
		return err
	}
	if stream {
		return asEventStream(res)
	}
	return nil
}

// With store=false a final response may omit some or all completed items.
// Keep only finished items. Deltas alone must never authorize a tool call.
type planItems map[int]json.RawMessage

func (items planItems) add(data []byte) {
	var event struct {
		Index *int            `json:"output_index"`
		Item  json.RawMessage `json:"item"`
	}
	if json.Unmarshal(data, &event) != nil || len(event.Item) == 0 || event.Item[0] != '{' {
		return
	}
	index := len(items)
	if event.Index == nil {
		for items[index] != nil {
			index++
		}
	} else {
		index = *event.Index
	}
	if index >= 0 {
		items[index] = event.Item
	}
}

func planItemKey(raw json.RawMessage) string {
	var item struct {
		ID     string
		CallID string `json:"call_id"`
	}
	_ = json.Unmarshal(raw, &item)
	if item.CallID != "" {
		return "call:" + item.CallID
	}
	if item.ID != "" {
		return "id:" + item.ID
	}
	return string(raw)
}

func (items planItems) merge(final json.RawMessage) json.RawMessage {
	if len(items) == 0 {
		return final
	}
	var response map[string]json.RawMessage
	if json.Unmarshal(final, &response) != nil || response == nil {
		return final
	}
	var output []json.RawMessage
	if raw := response["output"]; raw != nil && json.Unmarshal(raw, &output) != nil {
		return final
	}

	// Match by stable identity, since a partial final list can have gaps.
	// Fill remaining slots in envelope order, never allocating by a remote index.
	indexes := make([]int, 0, len(items))
	for index := range items {
		indexes = append(indexes, index)
	}
	slices.Sort(indexes)
	seen := make(map[string]bool)
	unique := indexes[:0]
	for _, index := range indexes {
		item := items[index]
		key := planItemKey(item)
		if seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, index)
	}
	remaining := output[:0]
	for _, item := range output {
		if !seen[planItemKey(item)] {
			remaining = append(remaining, item)
		}
	}
	result := make([]json.RawMessage, 0, len(unique)+len(remaining))
	for _, index := range unique {
		n := min(index-len(result), len(remaining))
		result = append(result, remaining[:n]...)
		remaining = remaining[n:]
		result = append(result, items[index])
	}
	response["output"], _ = json.Marshal(append(result, remaining...))
	b, _ := json.Marshal(response)
	return b
}
