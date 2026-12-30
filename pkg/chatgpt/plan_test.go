// Copyright (c) 2026 Ryan McGuinness
// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package chatgpt

import (
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

func TestCallback(t *testing.T) {
	q := url.Values{"state": {"valid"}, "code": {"example"}, "client_id": {"issued"}}
	if _, err := validate(q, "valid", ""); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ state, client string }{{"bad", ""}, {"valid", "other"}} {
		if _, err := validate(q, test.state, test.client); err == nil {
			t.Fatal("accepted invalid callback")
		}
	}
	q.Del("client_id")
	if _, err := validate(q, "valid", ""); err == nil {
		t.Fatal("no registration")
	}
	if _, err := validate(q, "valid", "issued"); err != nil {
		t.Fatal(err)
	}
	q.Set("error", "access_denied")
	if _, err := validate(q, "valid", "issued"); err == nil {
		t.Fatal("ignored denial")
	}
}
func TestCredentials(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	if err := save(account{Access: "mock", Expires: float64(time.Now().Add(time.Hour).Unix())}); err != nil {
		t.Fatal(err)
	}
	p, _ := path()
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
	for _, uri := range []string{Base + "/responses", "https://other.invalid/v1/responses", Base + "/files"} {
		req, _ := http.NewRequest("POST", uri, nil)
		err := Authorize(req)
		if uri == Base+"/responses" {
			if err != nil || req.Header.Get("Authorization") != "Bearer mock" {
				t.Fatal(err)
			}
		} else if err == nil || req.Header.Get("Authorization") != "" {
			t.Fatal("unexpected credential disclosure")
		}
	}
}
