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
	"strings"

	"github.com/openai/openai-go/v3/option"
	"github.com/retail-cortex/blitz/pkg/chatgpt"
)

func planOptions(pol retryPolicy) (string, string, []option.RequestOption, error) {
	c := *pol.httpClient()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	opts := append(pol.openAIOptions(), option.WithHTTPClient(&c), option.WithMiddleware(planRequest))
	return "chatgpt-plan", chatgpt.Base, opts, nil
}

// planBody applies OpenAI's stateless plan contract. Tool execution remains
// local and goes through Blitz's normal approval and sandbox policies.
func planBody(raw []byte) ([]byte, error) {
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
	return json.Marshal(body)
}

func planRequest(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	raw, err := requestBody(req)
	if err != nil {
		return nil, err
	}
	body, err := planBody(raw)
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
	if err = chatgpt.Authorize(r); err != nil {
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
	if strings.TrimSpace(res.Header.Get("Content-Type")) == "" {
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
	}
	if !stream {
		return foldStream(res)
	}
	return nil
}
