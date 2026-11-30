package test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	infisical "github.com/infisical/go-sdk"
)

type gcpAuthServer struct {
	*httptest.Server

	mu          sync.Mutex
	loginJWTs   []string
	identityIDs []string
	renewals    int

	expiresIn         int
	accessTokenMaxTTL int
	renewStatus       int
}

func newGcpAuthServer(t *testing.T, expiresIn int, accessTokenMaxTTL int, renewStatus int) *gcpAuthServer {
	t.Helper()
	s := &gcpAuthServer{expiresIn: expiresIn, accessTokenMaxTTL: accessTokenMaxTTL, renewStatus: renewStatus}

	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v1/auth/gcp-auth/login":
			var body struct {
				IdentityID string `json:"identityId"`
				JWT        string `json:"jwt"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			s.mu.Lock()
			s.loginJWTs = append(s.loginJWTs, body.JWT)
			s.identityIDs = append(s.identityIDs, body.IdentityID)
			s.mu.Unlock()

			s.writeToken(t, w)
		case "/api/v1/auth/token/renew":
			s.mu.Lock()
			s.renewals++
			s.mu.Unlock()

			if s.renewStatus != http.StatusOK {
				w.WriteHeader(s.renewStatus)
				_, _ = w.Write([]byte(`{"message":"renewal rejected"}`))
				return
			}
			s.writeToken(t, w)
		case "/api/v3/secrets/raw":
			_, _ = w.Write([]byte(`{"secrets":[],"imports":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)

	return s
}

func (s *gcpAuthServer) writeToken(t *testing.T, w http.ResponseWriter) {
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"accessToken":       "access-token",
		"expiresIn":         s.expiresIn,
		"accessTokenMaxTTL": s.accessTokenMaxTTL,
		"tokenType":         "Bearer",
	}); err != nil {
		t.Errorf("Failed to encode token response: %v", err)
	}
}

func (s *gcpAuthServer) logins() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.loginJWTs...)
}

func (s *gcpAuthServer) renewalCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewals
}

type countingTokenFunc struct {
	mu        sync.Mutex
	calls     int
	audiences []string
}

func (f *countingTokenFunc) fn(_ context.Context, audience string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.audiences = append(f.audiences, audience)
	return fmt.Sprintf("token-%d", f.calls), nil
}

func newGcpTestClient(t *testing.T, ctx context.Context, siteURL string, autoTokenRefresh bool) infisical.InfisicalClientInterface {
	t.Helper()
	return infisical.NewInfisicalClient(ctx, infisical.Config{
		SiteUrl:          siteURL,
		SilentMode:       true,
		AutoTokenRefresh: infisical.BoolPtr(autoTokenRefresh),
	})
}

func waitForLogins(t *testing.T, server *gcpAuthServer, n int, timeout time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if logins := server.logins(); len(logins) >= n {
			return logins
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("Timed out waiting for %d logins, got %d", n, len(server.logins()))
	return nil
}

func TestGcpIdTokenAuthLoginWithTokenFunc(t *testing.T) {
	server := newGcpAuthServer(t, 3600, 3600, http.StatusOK)
	client := newGcpTestClient(t, context.Background(), server.URL, false)

	var audience string
	credential, err := client.Auth().GcpIdTokenAuthLogin("identity-id", infisical.WithGcpIdTokenFunc(func(_ context.Context, aud string) (string, error) {
		audience = aud
		return "  google-id-token\n", nil
	}))
	if err != nil {
		t.Fatalf("Failed to login: %v", err)
	}

	if credential.AccessToken != "access-token" {
		t.Fatalf("Expected access token %q, got %q", "access-token", credential.AccessToken)
	}
	if audience != "identity-id" {
		t.Fatalf("Expected the token function to get the identity ID as audience, got %q", audience)
	}
	if logins := server.logins(); len(logins) != 1 || logins[0] != "google-id-token" {
		t.Fatalf("Expected one login with the trimmed token, got %q", logins)
	}
}

func TestGcpIdTokenAuthLoginTokenFuncUsedOnReAuth(t *testing.T) {
	// max TTL equal to the token TTL forces re-authentication (not renewal) once the token is expiring
	server := newGcpAuthServer(t, 6, 6, http.StatusOK)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := newGcpTestClient(t, ctx, server.URL, true)

	tokenFunc := &countingTokenFunc{}
	if _, err := client.Auth().GcpIdTokenAuthLogin("identity-id", infisical.WithGcpIdTokenFunc(tokenFunc.fn)); err != nil {
		t.Fatalf("Failed to login: %v", err)
	}

	logins := waitForLogins(t, server, 2, 10*time.Second)
	if logins[0] != "token-1" || logins[1] != "token-2" {
		t.Fatalf("Expected re-authentication to use a new token from the token function, got %q", logins)
	}
	if server.renewalCount() != 0 {
		t.Fatalf("Expected re-authentication without renewal, got %d renewals", server.renewalCount())
	}
}

func TestGcpIdTokenAuthLoginTokenFuncSurvivesRenewal(t *testing.T) {
	// the refresh loop can wake up to a second late, so the max TTL leaves room to renew before re-authenticating
	server := newGcpAuthServer(t, 6, 9, http.StatusOK)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := newGcpTestClient(t, ctx, server.URL, true)

	tokenFunc := &countingTokenFunc{}
	if _, err := client.Auth().GcpIdTokenAuthLogin("identity-id", infisical.WithGcpIdTokenFunc(tokenFunc.fn)); err != nil {
		t.Fatalf("Failed to login: %v", err)
	}

	logins := waitForLogins(t, server, 2, 15*time.Second)
	if server.renewalCount() < 1 {
		t.Fatalf("Expected at least one renewal before re-authentication")
	}
	if logins[1] != "token-2" {
		t.Fatalf("Expected re-authentication after renewal to use the token function, got %q", logins)
	}
}

func TestGcpIdTokenAuthLoginTokenFuncUsedWhenRenewalFails(t *testing.T) {
	server := newGcpAuthServer(t, 6, 3600, http.StatusUnauthorized)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := newGcpTestClient(t, ctx, server.URL, true)

	tokenFunc := &countingTokenFunc{}
	if _, err := client.Auth().GcpIdTokenAuthLogin("identity-id", infisical.WithGcpIdTokenFunc(tokenFunc.fn)); err != nil {
		t.Fatalf("Failed to login: %v", err)
	}

	logins := waitForLogins(t, server, 2, 10*time.Second)
	if server.renewalCount() < 1 {
		t.Fatalf("Expected a renewal attempt before falling back to re-authentication")
	}
	if logins[1] != "token-2" {
		t.Fatalf("Expected the re-authentication fallback to use the token function, got %q", logins)
	}
}

func TestGcpIdTokenAuthLoginTokenFuncErrors(t *testing.T) {
	errTokenFunc := errors.New("sts exchange failed")

	tests := []struct {
		name        string
		tokenFunc   infisical.GcpIdTokenFunc
		wantErr     error
		wantMessage string
	}{
		{
			name:      "token function error",
			tokenFunc: func(context.Context, string) (string, error) { return "", errTokenFunc },
			wantErr:   errTokenFunc,
		},
		{
			name:        "empty token",
			tokenFunc:   func(context.Context, string) (string, error) { return "", nil },
			wantMessage: "empty token",
		},
		{
			name:        "whitespace token",
			tokenFunc:   func(context.Context, string) (string, error) { return " \n\t", nil },
			wantMessage: "empty token",
		},
		{
			name:        "panicking token function",
			tokenFunc:   func(context.Context, string) (string, error) { panic("boom") },
			wantMessage: "panicked: boom",
		},
		{
			name:        "nil token function",
			tokenFunc:   nil,
			wantMessage: "nil function",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()

			client := newGcpTestClient(t, context.Background(), server.URL, false)

			_, err := client.Auth().GcpIdTokenAuthLogin("identity-id", infisical.WithGcpIdTokenFunc(tt.tokenFunc))
			if err == nil {
				t.Fatalf("Expected an error")
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("Expected error to wrap %v, got %v", tt.wantErr, err)
			}
			if tt.wantMessage != "" && !strings.Contains(err.Error(), tt.wantMessage) {
				t.Fatalf("Expected error to contain %q, got %v", tt.wantMessage, err)
			}
			if n := requests.Load(); n != 0 {
				t.Fatalf("Expected no requests to Infisical, got %d", n)
			}
		})
	}
}

func TestGcpIdTokenAuthLoginTokenFuncPanicDuringReAuth(t *testing.T) {
	server := newGcpAuthServer(t, 6, 6, http.StatusOK)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := newGcpTestClient(t, ctx, server.URL, true)

	var calls atomic.Int32
	tokenFunc := func(context.Context, string) (string, error) {
		if calls.Add(1) > 1 {
			panic("boom")
		}
		return "token-1", nil
	}

	if _, err := client.Auth().GcpIdTokenAuthLogin("identity-id", infisical.WithGcpIdTokenFunc(tokenFunc)); err != nil {
		t.Fatalf("Failed to login: %v", err)
	}

	// the background refresh goroutine keeps calling the token function after it panics, so the process survived
	deadline := time.Now().Add(10 * time.Second)
	for calls.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("Timed out waiting for re-authentication")
		}
		time.Sleep(50 * time.Millisecond)
	}

	if logins := server.logins(); len(logins) != 1 {
		t.Fatalf("Expected no login after the token function panicked, got %q", logins)
	}
}

func TestGcpIdTokenAuthLoginIdentityIDFromEnv(t *testing.T) {
	t.Setenv("INFISICAL_GCP_AUTH_IDENTITY_ID", "env-identity-id")

	server := newGcpAuthServer(t, 3600, 3600, http.StatusOK)
	client := newGcpTestClient(t, context.Background(), server.URL, false)

	tokenFunc := &countingTokenFunc{}
	if _, err := client.Auth().GcpIdTokenAuthLogin("", infisical.WithGcpIdTokenFunc(tokenFunc.fn)); err != nil {
		t.Fatalf("Failed to login: %v", err)
	}

	if len(tokenFunc.audiences) != 1 || tokenFunc.audiences[0] != "env-identity-id" {
		t.Fatalf("Expected the identity ID from the environment as audience, got %q", tokenFunc.audiences)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.identityIDs) != 1 || server.identityIDs[0] != "env-identity-id" {
		t.Fatalf("Expected the identity ID from the environment in the login request, got %q", server.identityIDs)
	}
}

func TestGcpIdTokenAuthLoginTokenFuncAfterClientContextCancelled(t *testing.T) {
	server := newGcpAuthServer(t, 6, 6, http.StatusOK)

	ctx, cancel := context.WithCancel(context.Background())
	client := newGcpTestClient(t, ctx, server.URL, true)

	tokenFunc := &countingTokenFunc{}
	if _, err := client.Auth().GcpIdTokenAuthLogin("identity-id", infisical.WithGcpIdTokenFunc(tokenFunc.fn)); err != nil {
		t.Fatalf("Failed to login: %v", err)
	}

	// cancelling the client context stops the background refresh, but requests still refresh the token themselves
	cancel()
	time.Sleep(1500 * time.Millisecond)

	if _, err := client.Secrets().List(infisical.ListSecretsOptions{ProjectID: "project-id", Environment: "dev"}); err != nil {
		t.Fatalf("Failed to list secrets: %v", err)
	}

	tokenFunc.mu.Lock()
	defer tokenFunc.mu.Unlock()
	if tokenFunc.calls != 2 {
		t.Fatalf("Expected the request to re-authenticate with the token function, got %d calls", tokenFunc.calls)
	}
}

func TestGcpIdTokenAuthLoginTokenFuncConcurrentRequests(t *testing.T) {
	server := newGcpAuthServer(t, 6, 6, http.StatusOK)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := newGcpTestClient(t, ctx, server.URL, true)

	tokenFunc := &countingTokenFunc{}
	if _, err := client.Auth().GcpIdTokenAuthLogin("identity-id", infisical.WithGcpIdTokenFunc(tokenFunc.fn)); err != nil {
		t.Fatalf("Failed to login: %v", err)
	}

	stop := time.Now().Add(3 * time.Second)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(stop) {
				if _, err := client.Secrets().List(infisical.ListSecretsOptions{ProjectID: "project-id", Environment: "dev"}); err != nil {
					t.Errorf("Failed to list secrets: %v", err)
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}
	wg.Wait()

	logins := server.logins()
	if len(logins) < 2 {
		t.Fatalf("Expected at least one re-authentication, got %d logins", len(logins))
	}
	for i, jwt := range logins {
		if !strings.HasPrefix(jwt, "token-") {
			t.Fatalf("Expected login %d to use the token function, got %q", i, jwt)
		}
	}
}
