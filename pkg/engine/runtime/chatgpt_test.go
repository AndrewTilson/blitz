// Copyright (c) 2026 Ryan McGuinness
// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package runtime

import (
	"encoding/json"
	"testing"
)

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
