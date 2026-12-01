package infisical_test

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

	mu        sync.Mutex
	loginJWTs []string
}

func newGcpAuthServer(t *testing.T, expiresIn int, accessTokenMaxTTL int) *gcpAuthServer {
	t.Helper()
	s := &gcpAuthServer{}

	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/gcp-auth/login" {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		var body struct {
			JWT string `json:"jwt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		s.loginJWTs = append(s.loginJWTs, body.JWT)
		s.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]interface{}{
			"accessToken":       "access-token",
			"expiresIn":         expiresIn,
			"accessTokenMaxTTL": accessTokenMaxTTL,
			"tokenType":         "Bearer",
		}); err != nil {
			t.Errorf("Failed to encode token response: %v", err)
		}
	}))
	t.Cleanup(s.Close)

	return s
}

func (s *gcpAuthServer) logins() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.loginJWTs...)
}

func newGcpTestClient(ctx context.Context, siteURL string, autoTokenRefresh bool) infisical.InfisicalClientInterface {
	return infisical.NewInfisicalClient(ctx, infisical.Config{
		SiteUrl:          siteURL,
		SilentMode:       true,
		AutoTokenRefresh: infisical.BoolPtr(autoTokenRefresh),
	})
}

func TestGcpIdTokenAuthLoginWithTokenFunc(t *testing.T) {
	server := newGcpAuthServer(t, 3600, 3600)
	client := newGcpTestClient(context.Background(), server.URL, false)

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
	server := newGcpAuthServer(t, 6, 6)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := newGcpTestClient(ctx, server.URL, true)

	var calls atomic.Int32
	tokenFunc := func(context.Context, string) (string, error) {
		return fmt.Sprintf("token-%d", calls.Add(1)), nil
	}
	if _, err := client.Auth().GcpIdTokenAuthLogin("identity-id", infisical.WithGcpIdTokenFunc(tokenFunc)); err != nil {
		t.Fatalf("Failed to login: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for len(server.logins()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("Timed out waiting for re-authentication, got logins %q", server.logins())
		}
		time.Sleep(50 * time.Millisecond)
	}

	if logins := server.logins(); logins[0] != "token-1" || logins[1] != "token-2" {
		t.Fatalf("Expected re-authentication to use a new token from the token function, got %q", logins)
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
			server := newGcpAuthServer(t, 3600, 3600)
			client := newGcpTestClient(context.Background(), server.URL, false)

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
			if logins := server.logins(); len(logins) != 0 {
				t.Fatalf("Expected no login request, got %q", logins)
			}
		})
	}
}
