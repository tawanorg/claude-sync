package gdrive

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/drive/v3"
)

const (
	// authTimeout bounds how long Authorize waits for the browser sign-in.
	authTimeout = 5 * time.Minute

	// manualRedirectURL is used when the browser runs on another machine.
	// Nothing listens there; the user copies the resulting URL back.
	manualRedirectURL = "http://127.0.0.1:53682/"
)

// oauthConfig requests only the drive.file scope, which grants access solely to
// files this OAuth client created and not to the rest of the user's Drive.
func oauthConfig(clientID, clientSecret, redirectURL string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     google.Endpoint,
		RedirectURL:  redirectURL,
		Scopes:       []string{drive.DriveFileScope},
	}
}

// authFlow is a single OAuth authorization attempt.
type authFlow struct {
	cfg      *oauth2.Config
	state    string
	verifier string
}

func newAuthFlow(cfg *oauth2.Config) *authFlow {
	return &authFlow{
		cfg:      cfg,
		state:    oauth2.GenerateVerifier(), // any unguessable string works
		verifier: oauth2.GenerateVerifier(),
	}
}

func (f *authFlow) url() string {
	// ApprovalForce makes Google return a refresh token on repeat sign-ins too.
	return f.cfg.AuthCodeURL(f.state, oauth2.AccessTypeOffline, oauth2.ApprovalForce,
		oauth2.S256ChallengeOption(f.verifier))
}

var errStateMismatch = errors.New("sign-in response does not match this request")

// code extracts the authorization code from the redirect's query parameters.
func (f *authFlow) code(q url.Values) (string, error) {
	if q.Get("state") != f.state {
		return "", errStateMismatch
	}
	if e := q.Get("error"); e != "" {
		return "", fmt.Errorf("sign-in failed: %s", e)
	}
	if q.Get("code") == "" {
		return "", errors.New("sign-in response has no authorization code")
	}
	return q.Get("code"), nil
}

// exchange trades the authorization code for a refresh token.
func (f *authFlow) exchange(ctx context.Context, code string) (string, error) {
	tok, err := f.cfg.Exchange(ctx, code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		return "", fmt.Errorf("failed to complete Google sign-in: %w", err)
	}
	// Google's consent screen can let users decline individual permissions.
	if scope, ok := tok.Extra("scope").(string); ok && !strings.Contains(scope, drive.DriveFileScope) {
		return "", errors.New("permission to access Drive files was not granted; sign in again and allow it")
	}
	if tok.RefreshToken == "" {
		return "", errors.New("no refresh token in Google's response")
	}
	return tok.RefreshToken, nil
}

// Authorize signs the user in through a browser on this machine and returns a
// refresh token. showURL is called with the address the user must visit; the
// result arrives on a temporary loopback listener.
func Authorize(ctx context.Context, clientID, clientSecret string, showURL func(string)) (string, error) {
	return authorize(ctx, oauthConfig(clientID, clientSecret, ""), showURL)
}

func authorize(ctx context.Context, cfg *oauth2.Config, showURL func(string)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, authTimeout)
	defer cancel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("failed to listen for the sign-in response: %w", err)
	}
	cfg.RedirectURL = "http://" + listener.Addr().String() + "/"
	flow := newAuthFlow(cfg)

	type result struct {
		code string
		err  error
	}
	results := make(chan result, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/{$}", func(w http.ResponseWriter, r *http.Request) {
		code, err := flow.code(r.URL.Query())
		if errors.Is(err, errStateMismatch) {
			// Not our redirect; keep waiting for the real one.
			http.Error(w, "Unexpected request.", http.StatusBadRequest)
			return
		}
		if err != nil {
			_, _ = fmt.Fprintln(w, "Sign-in failed. Return to the terminal for details.")
		} else {
			_, _ = fmt.Fprintln(w, "Google Drive authorized. You can close this tab and return to the terminal.")
		}
		select {
		case results <- result{code, err}:
		default:
		}
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(listener) }()
	defer func() {
		// Let the final response reach the browser before closing.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	showURL(flow.url())

	select {
	case <-ctx.Done():
		return "", fmt.Errorf("gave up waiting for Google sign-in: %w", ctx.Err())
	case res := <-results:
		if res.err != nil {
			return "", res.err
		}
		return flow.exchange(ctx, res.code)
	}
}

// AuthorizeManual signs the user in through a browser on a different machine
// (e.g. over SSH). ask receives the address to visit and returns the URL the
// browser was finally redirected to.
func AuthorizeManual(ctx context.Context, clientID, clientSecret string, ask func(string) (string, error)) (string, error) {
	return authorizeManual(ctx, oauthConfig(clientID, clientSecret, manualRedirectURL), ask)
}

func authorizeManual(ctx context.Context, cfg *oauth2.Config, ask func(string) (string, error)) (string, error) {
	flow := newAuthFlow(cfg)
	answer, err := ask(flow.url())
	if err != nil {
		return "", err
	}
	redirect, err := url.Parse(strings.TrimSpace(answer))
	if err != nil {
		return "", errors.New("that is not a valid URL")
	}
	code, err := flow.code(redirect.Query())
	if err != nil {
		return "", err
	}
	return flow.exchange(ctx, code)
}

// IsAPIDisabled reports whether err means the Drive API is not enabled in the
// Google Cloud project that owns the OAuth client.
func IsAPIDisabled(err error) bool {
	return hasReason(err, http.StatusForbidden, "accessNotConfigured")
}

// EnableAPIURL returns the page for enabling the Drive API in the project that
// owns clientID. Client IDs start with that project's number.
func EnableAPIURL(clientID string) string {
	project := clientID
	if i := strings.IndexFunc(clientID, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		project = clientID[:i]
	}
	return "https://console.developers.google.com/apis/api/drive.googleapis.com/overview?project=" + project
}

// explainAuthError adds a remedy to errors caused by a dead refresh token.
func explainAuthError(err error) error {
	var tokenErr *oauth2.RetrieveError
	if errors.As(err, &tokenErr) && tokenErr.ErrorCode == "invalid_grant" {
		return fmt.Errorf("access to Google Drive has expired or was revoked; run 'claude-sync login' to sign in again "+
			"(if this happens every 7 days, set your OAuth app's publishing status to 'In production'): %w", tokenErr)
	}
	return err
}
