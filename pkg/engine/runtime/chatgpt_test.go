// Copyright (c) 2026 Ryan McGuinness
// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package runtime

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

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
		{"empty", "", "", "", "", false, true},
		{"html", "", "<html>gateway</html>", "", "", false, true},
		{"interrupted", "", "data: [DONE]\n\n", "", "", false, true},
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

func TestChatGPTContract(t *testing.T) {
	raw := []byte(`{"model":"demo","input":[{"type":"message","role":"system","content":"instructions"},{"role":"user","content":"hi"}],"tools":[{"type":"function","name":"demo"}],"store":true,"temperature":1,"previous_response_id":"x"}`)
	b, err := planBody(raw)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Stream, Store         bool
		Input                 []struct{ Type, Role string }
		Temperature, Previous any
	}
	if err = json.Unmarshal(b, &v); err != nil || !v.Stream || v.Store || v.Temperature != nil || len(v.Input) != 3 || v.Input[0].Type != "additional_tools" || v.Input[1].Role != "developer" {
		t.Fatalf("bad plan request %s", b)
	}
	for _, bad := range []string{`{"input":[{"type":"item_reference"}]}`, `{"input":"hello","tools":[{"type":"computer_use"}]}`, `{}`} {
		if _, err := planBody([]byte(bad)); err == nil {
			t.Fatal("accepted incompatible request")
		}
	}
}
