package grok

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/McKean/aiquokka/internal/httpx"
	"github.com/McKean/aiquokka/internal/httpx/httpxtest"
	"github.com/McKean/aiquokka/internal/usage"
)

func storeLogin(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GROK_HOME", dir)
	t.Setenv("GROK_CLI_CHAT_PROXY_BASE_URL", "")
	path := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertUntouched(t *testing.T, path, stored string) {
	t.Helper()
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, []byte(stored)) {
		t.Fatalf("stored login was rewritten:\n%s", after)
	}
}

func TestFetchWindowIDLengthAndAccount(t *testing.T) {
	storeLogin(t, `{"https://auth.x.ai::u":{"key":"tok","user_id":"user-1","email":"a@example.com"}}`)
	httpxtest.Stub(t, func(r *http.Request) (int, string) {
		if strings.HasPrefix(r.URL.Path, "/v1/user") {
			return http.StatusOK, `{"subscriptionTier":"XPremium"}`
		}
		return http.StatusOK, `{"config":{"creditUsagePercent":12,"currentPeriod":{
			"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-10-01T00:00:00Z","end":"2026-10-08T00:00:00Z"}}}`
	})

	report, err := Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Windows) != 1 {
		t.Fatalf("windows = %+v", report.Windows)
	}
	if w := report.Windows[0]; w.ID != "weekly" || w.Label != "Weekly" || w.Duration != 7*24*time.Hour {
		t.Fatalf("window = %+v", w)
	}
	if a := report.Account; a == nil || a.ID != "user-1" || a.Email != "a@example.com" {
		t.Fatalf("account = %+v", a)
	}
}

func TestPeriodID(t *testing.T) {
	for in, want := range map[string]string{
		"USAGE_PERIOD_TYPE_WEEKLY":  "weekly",
		"USAGE_PERIOD_TYPE_MONTHLY": "monthly",
		"":                          "usage",
	} {
		if got := periodID(in); got != want {
			t.Errorf("periodID(%q) = %q, want %q", in, got, want)
		}
	}
}

// meet answers a stubbed request only once n requests are in flight together,
// and reports false when they are not: calls made one after the other never meet.
func meet(n int) func() bool {
	var mu sync.Mutex
	waiting := 0
	all := make(chan struct{})
	return func() bool {
		mu.Lock()
		waiting++
		if waiting == n {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
			return true
		case <-time.After(2 * time.Second):
			return false
		}
	}
}

// The tier and the usage window are asked for at once, not one after the other.
func TestFetchAsksUserAndBillingAtOnce(t *testing.T) {
	storeLogin(t, `{"https://auth.x.ai::u":{"key":"tok"}}`)
	together := meet(2)
	httpxtest.Stub(t, func(r *http.Request) (int, string) {
		if !together() {
			t.Errorf("%s was not in flight together with the other call", r.URL.Path)
		}
		if strings.HasPrefix(r.URL.Path, "/v1/user") {
			return http.StatusOK, `{"subscriptionTier":"XPremium","hasGrokCodeAccess":true}`
		}
		return http.StatusOK, `{"config":{"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY"}}}`
	})

	report, err := Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Plan != "XPremium" || len(report.Windows) != 1 || len(report.Extra) != 1 {
		t.Fatalf("report = %+v", report)
	}
}

// A failed tier call stays best-effort; a failed billing call is the
// provider's error.
func TestFetchErrorsOfTheTwoCalls(t *testing.T) {
	storeLogin(t, `{"https://auth.x.ai::u":{"key":"tok"}}`)
	failing := ""
	httpxtest.Stub(t, func(r *http.Request) (int, string) {
		if strings.HasPrefix(r.URL.Path, failing) {
			return http.StatusInternalServerError, `down`
		}
		if strings.HasPrefix(r.URL.Path, "/v1/user") {
			return http.StatusOK, `{"subscriptionTier":"XPremium"}`
		}
		return http.StatusOK, `{"config":{"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY"}}}`
	})

	failing = "/v1/user"
	report, err := Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Plan != "" || len(report.Extra) != 0 || len(report.Windows) != 1 {
		t.Fatalf("report without the tier = %+v", report)
	}

	failing = "/v1/billing"
	if _, err := Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "down") {
		t.Fatalf("err = %v, want the billing call's error", err)
	}
}

// An expired token is stale before any request, with or without --no-refresh,
// and the stored login is left as grok wrote it.
func TestFetchExpiredTokenIsStaleWithoutRequest(t *testing.T) {
	stored := `{"https://auth.x.ai::u":{"key":"old","refresh_token":"old-refresh","oidc_client_id":"c","expires_at":"2020-01-01T00:00:00Z"}}`
	path := storeLogin(t, stored)
	httpxtest.Refuse(t)

	for _, ctx := range []context.Context{context.Background(), usage.WithoutRefresh(context.Background())} {
		if _, err := Fetch(ctx); !errors.Is(err, errStale) {
			t.Fatalf("err = %v, want stale", err)
		}
	}
	assertUntouched(t, path, stored)
}

// Both calls can be rejected with the same token. Neither refreshes: both
// report stale, and the stored login is left as grok wrote it.
func TestFetchBothCallsRejectedIsStaleWithoutRefresh(t *testing.T) {
	stored := `{"https://auth.x.ai::u":{"key":"old","refresh_token":"old-refresh","oidc_client_id":"c"}}`
	path := storeLogin(t, stored)
	together := meet(2)
	httpxtest.Stub(t, func(r *http.Request) (int, string) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		together()
		return http.StatusUnauthorized, `{}`
	})

	if _, err := Fetch(context.Background()); !errors.Is(err, errStale) {
		t.Fatalf("err = %v, want stale", err)
	}
	assertUntouched(t, path, stored)
}

// recordingTransport answers every request with the given status and records
// each URL, so a test can see whether aiquokka asked for anything else.
type recordingTransport struct {
	status int
	urls   *[]string
}

func (r recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	*r.urls = append(*r.urls, req.URL.String())
	return &http.Response{
		StatusCode: r.status,
		Status:     http.StatusText(r.status),
		Body:       io.NopCloser(strings.NewReader(`{}`)),
		Request:    req,
	}, nil
}

// writeAuth puts auth.json in a fresh GROK_HOME and returns its path and bytes.
func writeAuth(t *testing.T, raw string) (string, []byte) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	path := filepath.Join(home, "auth.json")
	data := []byte(raw)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, data
}

// useTransport routes httpx.Client through rt for the rest of the test.
func useTransport(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	old := httpx.Client
	httpx.Client = &http.Client{Transport: rt}
	t.Cleanup(func() { httpx.Client = old })
}

// TestExpiredTokenIsStaleAndAuthFileUntouched checks that an expired access
// token is reported as stale with no request, and auth.json is left as grok
// wrote it.
func TestExpiredTokenIsStaleAndAuthFileUntouched(t *testing.T) {
	path, raw := writeAuth(t, `{"https://auth.x.ai::1":{"key":"old","refresh_token":"single-use","expires_at":"2001-01-01T00:00:00Z","oidc_client_id":"c"}}`)
	var urls []string
	useTransport(t, recordingTransport{status: http.StatusOK, urls: &urls})

	_, err := Fetch(context.Background())
	if !errors.Is(err, errStale) {
		t.Fatalf("Fetch error = %v, want stale", err)
	}
	if len(urls) != 0 {
		t.Errorf("requests = %v, want none", urls)
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(got, raw) {
		t.Errorf("auth.json changed:\n got %s\nwant %s", got, raw)
	}
}

// TestRejectedTokenIsStaleWithoutTokenRequest checks that a 401 or 403 on a
// token that looks valid is stale, and that aiquokka never calls the OAuth
// token endpoint.
func TestRejectedTokenIsStaleWithoutTokenRequest(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			path, raw := writeAuth(t, `{"https://auth.x.ai::1":{"key":"old","refresh_token":"single-use","expires_at":"2099-01-01T00:00:00Z","oidc_client_id":"c"}}`)
			var urls []string
			useTransport(t, recordingTransport{status: status, urls: &urls})

			_, err := Fetch(context.Background())
			if !errors.Is(err, errStale) {
				t.Fatalf("Fetch error = %v, want stale", err)
			}
			for _, u := range urls {
				if strings.Contains(u, "oauth2/token") {
					t.Errorf("aiquokka requested the token endpoint: %s", u)
				}
			}
			got, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !bytes.Equal(got, raw) {
				t.Errorf("auth.json changed:\n got %s\nwant %s", got, raw)
			}
		})
	}
}
