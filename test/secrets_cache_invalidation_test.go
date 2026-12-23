package test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	infisical "github.com/infisical/go-sdk"
)

func TestCacheIsInvalidatedByWrites(t *testing.T) {
	var gets int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			atomic.AddInt32(&gets, 1)
		}
		_, _ = w.Write([]byte(`{"secret":{"secretKey":"K","secretValue":"v"},"secrets":[]}`))
	}))
	defer srv.Close()

	newClient := func() infisical.InfisicalClientInterface {
		c := infisical.NewInfisicalClient(context.Background(), infisical.Config{
			SiteUrl:              srv.URL,
			AutoTokenRefresh:     infisical.BoolPtr(false),
			CacheExpiryInSeconds: 60,
		})
		c.Auth().SetAccessToken("token")
		return c
	}
	var client infisical.InfisicalClientInterface

	retrieve := func() {
		t.Helper()
		_, err := client.Secrets().Retrieve(infisical.RetrieveSecretOptions{
			SecretKey: "K", Environment: "dev", SecretPath: "/", ProjectID: "p",
		})
		if err != nil {
			t.Fatalf("retrieve: %v", err)
		}
	}

	writes := map[string]func() error{
		"update": func() error {
			_, err := client.Secrets().Update(infisical.UpdateSecretOptions{
				SecretKey: "K", Environment: "dev", SecretPath: "/", ProjectID: "p", NewSecretValue: "w",
			})
			return err
		},
		"create": func() error {
			_, err := client.Secrets().Create(infisical.CreateSecretOptions{
				SecretKey: "K", SecretValue: "w", Environment: "dev", SecretPath: "/", ProjectID: "p",
			})
			return err
		},
		"delete": func() error {
			_, err := client.Secrets().Delete(infisical.DeleteSecretOptions{
				SecretKey: "K", Environment: "dev", SecretPath: "/", ProjectID: "p",
			})
			return err
		},
		"batch create": func() error {
			_, err := client.Secrets().Batch().Create(infisical.BatchCreateSecretsOptions{
				Environment: "dev", SecretPath: "/", ProjectID: "p",
				Secrets: []infisical.BatchCreateSecret{{SecretKey: "K", SecretValue: "w"}},
			})
			return err
		},
	}

	for name, write := range writes {
		client = newClient()
		atomic.StoreInt32(&gets, 0)
		retrieve()
		retrieve()
		if got := atomic.LoadInt32(&gets); got != 1 {
			t.Fatalf("%s: expected the second read to be served from cache, got %d requests", name, got)
		}
		if err := write(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		retrieve()
		if got := atomic.LoadInt32(&gets); got != 2 {
			t.Fatalf("%s: read after write must reach the API, got %d requests", name, got)
		}
	}
}

func TestCacheInFlightRead(t *testing.T) {
	for _, read := range cacheReadCases() {
		t.Run(read.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var unblockOnce sync.Once
			unblock := func() { unblockOnce.Do(func() { close(release) }) }
			var gets atomic.Int32
			var updated atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					updated.Store(true)
					writeCacheTestResponse(w, "new")
					return
				}
				value := "old"
				if updated.Load() {
					value = "new"
				}
				if gets.Add(1) == 1 {
					close(started)
					<-release
				}
				writeCacheTestResponse(w, value)
			}))
			defer srv.Close()
			defer unblock()
			client := newCacheTestClient(srv.URL)

			type result struct {
				value string
				err   error
			}
			first := make(chan result, 1)
			go func() {
				value, err := read.call(client)
				first <- result{value, err}
			}()
			select {
			case <-started:
			case got := <-first:
				t.Fatalf("read returned before reaching the server: %+v", got)
			}

			if err := updateCacheTestSecret(client); err != nil {
				t.Fatal(err)
			}
			unblock()
			if got := <-first; got.err != nil || got.value != "old" {
				t.Fatalf("in-flight read = %+v, want old value", got)
			}
			for range 2 {
				if value, err := read.call(client); err != nil || value != "new" {
					t.Fatalf("read after write = %q, %v; want new value", value, err)
				}
			}
			if got := gets.Load(); got != 2 {
				t.Fatalf("GET count = %d, want 2", got)
			}
		})
	}
}

func TestCacheAfterWrite(t *testing.T) {
	for _, read := range cacheReadCases() {
		t.Run(read.name, func(t *testing.T) {
			var gets atomic.Int32
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					if writes.Add(1) == 1 {
						http.Error(w, "rejected update", http.StatusBadRequest)
						return
					}
				} else {
					gets.Add(1)
				}
				value := "old"
				if writes.Load() == 2 {
					value = "new"
				}
				writeCacheTestResponse(w, value)
			}))
			defer srv.Close()
			client := newCacheTestClient(srv.URL)

			checkRead := func(want string, wantGets int32) {
				t.Helper()
				if value, err := read.call(client); err != nil || value != want {
					t.Fatalf("read = %q, %v; want %q", value, err, want)
				}
				if got := gets.Load(); got != wantGets {
					t.Fatalf("GET count = %d, want %d", got, wantGets)
				}
			}
			checkRead("old", 1)
			checkRead("old", 1)
			if err := updateCacheTestSecret(client); err == nil {
				t.Fatal("expected update to fail")
			}
			checkRead("old", 1)
			if err := updateCacheTestSecret(client); err != nil {
				t.Fatal(err)
			}
			checkRead("new", 2)
		})
	}
}

type cacheReadCase struct {
	name string
	call func(infisical.InfisicalClientInterface) (string, error)
}

func cacheReadCases() []cacheReadCase {
	return []cacheReadCase{
		{"Retrieve", func(client infisical.InfisicalClientInterface) (string, error) {
			secret, err := client.Secrets().Retrieve(infisical.RetrieveSecretOptions{
				SecretKey: "K", Environment: "dev", SecretPath: "/", ProjectID: "p",
			})
			return secret.SecretValue, err
		}},
		{"ListSecrets", func(client infisical.InfisicalClientInterface) (string, error) {
			result, err := client.Secrets().ListSecrets(infisical.ListSecretsOptions{
				Environment: "dev", SecretPath: "/", ProjectID: "p",
			})
			if err != nil {
				return "", err
			}
			if len(result.Secrets) != 1 {
				return "", fmt.Errorf("expected one secret, got %d", len(result.Secrets))
			}
			return result.Secrets[0].SecretValue, nil
		}},
	}
}

func newCacheTestClient(url string) infisical.InfisicalClientInterface {
	client := infisical.NewInfisicalClient(context.Background(), infisical.Config{
		SiteUrl: url, AutoTokenRefresh: infisical.BoolPtr(false), CacheExpiryInSeconds: 60,
	})
	client.Auth().SetAccessToken("token")
	return client
}

func updateCacheTestSecret(client infisical.InfisicalClientInterface) error {
	_, err := client.Secrets().Update(infisical.UpdateSecretOptions{
		SecretKey: "K", Environment: "dev", SecretPath: "/", ProjectID: "p", NewSecretValue: "new",
	})
	return err
}

func writeCacheTestResponse(w http.ResponseWriter, value string) {
	w.Header().Set("Content-Type", "application/json")
	secret := fmt.Sprintf(`{"secretKey":"K","secretValue":%q}`, value)
	_, _ = fmt.Fprintf(w, `{"secret":%s,"secrets":[%s]}`, secret, secret)
}
