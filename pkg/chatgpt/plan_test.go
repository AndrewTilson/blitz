// Copyright (c) 2026 Ryan McGuinness
// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package chatgpt

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPlanSession(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	old := client
	t.Cleanup(func() { client = old })
	refreshes, revocations := 0, 0
	client = &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.String() {
		case issuer + "/api/accounts/oauth/token":
			refreshes++
			if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "old" || r.FormValue("resource") != Base {
				t.Fatal("incorrect refresh request")
			}
			body = `{"access_token":"new","refresh_token":"rotated","token_type":"Bearer","expires_in":3600}`
		case Base + "/models":
			if r.Header.Get("Authorization") != "Bearer new" {
				t.Fatal("stale session")
			}
			body = `{"models":[{"slug":"second","visibility":"list"},{"slug":"hidden","visibility":"hide"},{"slug":"first","visibility":"list"}]}`
		case issuer + "/api/accounts/oauth/revoke":
			revocations++
			if r.FormValue("token") != "rotated" {
				t.Fatal("stale refresh token")
			}
		default:
			t.Fatal("unexpected endpoint")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	if err := save(account{Client: "test", Refresh: "old", Access: "expired", Email: "fake@example.invalid", Scope: scope}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		models, err := Models(t.Context())
		if err != nil || strings.Join(models, ",") != "second,first" {
			t.Fatalf("models %v err %v", models, err)
		}
	}
	if email, ok := Status(); !ok || email != "fake@example.invalid" || refreshes != 1 {
		t.Fatal("refresh failed")
	}
	if err := Disconnect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := Status(); ok || revocations != 1 {
		t.Fatal("disconnect failed")
	}
	if _, err := Models(t.Context()); err == nil {
		t.Fatal("disconnected session still authenticated")
	}
}

func TestLoginDeclined(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	err := Login(t.Context(), func(raw string) error {
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		q := u.Query()
		if u.Host != "auth.openai.com" || q.Get("client_id") != registration || q.Get("state") == "" || q.Get("nonce") == "" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
			t.Fatal("invalid registration parameters")
		}
		callback, err := url.Parse(q.Get("redirect_uri"))
		if err != nil || callback.Hostname() != "127.0.0.1" || callback.Path != "/auth/callback" {
			t.Fatal("invalid callback URL")
		}
		for _, tc := range []struct {
			state string
			want  int
		}{{"wrong", http.StatusNotFound}, {q.Get("state"), http.StatusOK}} {
			callback.RawQuery = url.Values{"state": {tc.state}, "error": {"access_denied"}}.Encode()
			res, err := client.Get(callback.String())
			if err != nil {
				return err
			}
			res.Body.Close()
			if res.StatusCode != tc.want {
				t.Fatalf("unexpected callback status %d", res.StatusCode)
			}
		}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatalf("expected denial, got %v", err)
	}
	if _, ok := Status(); ok {
		t.Fatal("declined login stored a session")
	}
}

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
