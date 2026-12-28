package gdrive

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/oauth2"
	"google.golang.org/api/drive/v3"
)

// tokenServer checks the PKCE verifier against challenge and grants scope.
func tokenServer(t *testing.T, challenge *string, scope string) *oauth2.Config {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if r.FormValue("code") != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != *challenge {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"a","refresh_token":"the-refresh-token","token_type":"Bearer","scope":%q}`, scope)
	}))
	t.Cleanup(srv.Close)
	cfg := oauthConfig("id", "secret", manualRedirectURL)
	cfg.Endpoint = oauth2.Endpoint{AuthURL: "https://auth.example/", TokenURL: srv.URL}
	return cfg
}

func parseAuthURL(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("scope") != drive.DriveFileScope || q.Get("access_type") != "offline" || q.Get("code_challenge_method") != "S256" {
		t.Errorf("unexpected auth URL parameters: %v", q)
	}
	return q
}

func get(t *testing.T, rawURL string) int {
	t.Helper()
	resp, err := http.Get(rawURL)
	if err != nil {
		t.Error(err)
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestAuthorizeLoopback(t *testing.T) {
	var challenge string
	cfg := tokenServer(t, &challenge, drive.DriveFileScope)
	token, err := authorize(context.Background(), cfg, func(raw string) {
		q := parseAuthURL(t, raw)
		challenge = q.Get("code_challenge")
		redirect := q.Get("redirect_uri")
		// Stray and forged requests must not end the flow.
		if code := get(t, redirect+"favicon.ico"); code != http.StatusNotFound {
			t.Errorf("favicon status = %d", code)
		}
		if code := get(t, redirect+"?state=forged&code=evil"); code != http.StatusBadRequest {
			t.Errorf("forged state status = %d", code)
		}
		get(t, redirect+"?"+url.Values{"state": {q.Get("state")}, "code": {"the-code"}}.Encode())
	})
	if err != nil || token != "the-refresh-token" {
		t.Errorf("authorize() = %q, %v", token, err)
	}
}

func TestAuthorizeDenied(t *testing.T) {
	var challenge string
	cfg := tokenServer(t, &challenge, drive.DriveFileScope)
	_, err := authorize(context.Background(), cfg, func(raw string) {
		q := parseAuthURL(t, raw)
		get(t, q.Get("redirect_uri")+"?error=access_denied&state="+url.QueryEscape(q.Get("state")))
	})
	if err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Errorf("authorize() error = %v", err)
	}
}

func TestAuthorizeCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	_, err := authorize(ctx, oauthConfig("id", "secret", ""), func(string) { cancel() })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("authorize() error = %v", err)
	}
}

func TestAuthorizeManual(t *testing.T) {
	tests := []struct {
		name, scope string
		query       func(state string) string
		wantErr     string
	}{
		{"success", "openid " + drive.DriveFileScope, func(s string) string { return "?code=the-code&state=" + s }, ""},
		{"wrong state", drive.DriveFileScope, func(string) string { return "?code=the-code&state=x" }, "does not match"},
		{"no code", drive.DriveFileScope, func(s string) string { return "?state=" + s }, "no authorization code"},
		{"bad code", drive.DriveFileScope, func(s string) string { return "?code=nope&state=" + s }, "failed to complete"},
		{"scope declined", "openid", func(s string) string { return "?code=the-code&state=" + s }, "not granted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var challenge string
			cfg := tokenServer(t, &challenge, tt.scope)
			token, err := authorizeManual(context.Background(), cfg, func(raw string) (string, error) {
				q := parseAuthURL(t, raw)
				challenge = q.Get("code_challenge")
				return " " + manualRedirectURL + tt.query(q.Get("state")) + "\n", nil
			})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || token != "the-refresh-token" {
				t.Errorf("authorizeManual() = %q, %v", token, err)
			}
		})
	}
}

func TestExpiredTokenExplainsRemedy(t *testing.T) {
	err := withRetry(context.Background(), func() error {
		return &url.Error{Op: "Get", URL: "x", Err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}
	})
	if err == nil || !strings.Contains(err.Error(), "claude-sync login") {
		t.Errorf("error = %v", err)
	}
}
