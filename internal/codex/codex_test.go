package codex

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/McKean/aiquokka/internal/httpx/httpxtest"
	"github.com/McKean/aiquokka/internal/usage"
)

// idToken builds an unsigned JWT with the given payload.
func idToken(payload string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(payload)) + ".sig"
}

func storeLogin(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	path := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Codex learns that a token has expired from a 401, which reads as stale: the
// fetch makes one usage request, no token request, and no write, with or
// without --no-refresh.
func TestFetchWithoutRefreshLeavesRejectedTokenAlone(t *testing.T) {
	stored := `{"tokens":{"access_token":"old","refresh_token":"old-refresh","account_id":"acc-1"}}`
	path := storeLogin(t, stored)
	httpxtest.Stub(t, func(r *http.Request) (int, string) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		return http.StatusUnauthorized, `{}`
	})

	_, err := Fetch(usage.WithoutRefresh(context.Background()))
	if !errors.Is(err, errStale) {
		t.Fatalf("err = %v, want stale", err)
	}
	after, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(after, []byte(stored)) {
		t.Fatalf("stored login was rewritten:\n%s", after)
	}
}

func TestFetchWindowIDsLengthsAndAccount(t *testing.T) {
	storeLogin(t, `{"tokens":{"access_token":"tok","account_id":"acc-1","id_token":"`+idToken(`{"email":"a@example.com","sub":"x"}`)+`"}}`)
	httpxtest.Stub(t, func(*http.Request) (int, string) {
		return http.StatusOK, `{"plan_type":"plus","rate_limit":{
			"primary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_at":1790000000},
			"secondary_window":{"used_percent":20}}}`
	})

	report, err := Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Windows) != 2 {
		t.Fatalf("windows = %+v", report.Windows)
	}
	if w := report.Windows[0]; w.ID != "7d" || w.Label != "Weekly" || w.Duration != 7*24*time.Hour {
		t.Fatalf("weekly window = %+v", w)
	}
	// No length reported: the position is all that names the window.
	if w := report.Windows[1]; w.ID != "secondary" || w.Duration != 0 {
		t.Fatalf("window without a length = %+v", w)
	}
	if a := report.Account; a == nil || a.ID != "acc-1" || a.Email != "a@example.com" {
		t.Fatalf("account = %+v", a)
	}
}

func TestIDTokenEmail(t *testing.T) {
	for token, want := range map[string]string{
		idToken(`{"email":"a@example.com"}`): "a@example.com",
		idToken(`{"sub":"x"}`):               "",
		idToken(`not json`):                  "",
		"not-a-jwt":                          "",
		"":                                   "",
	} {
		if got := idTokenEmail(token); got != want {
			t.Errorf("idTokenEmail(%q) = %q, want %q", token, got, want)
		}
	}
	if a := (&authFile{}).account(); a != nil {
		t.Fatalf("a login with neither id nor email: account = %+v, want nil", a)
	}
}

// standIn writes a fake `codex` into a fresh directory and points PATH at only
// that directory, so the test never reaches the real codex or its login.
func standIn(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if script != "" {
		path := filepath.Join(dir, "codex")
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

// appServerScript answers like `codex app-server`: it checks that the three
// requests arrive in order, then writes a notification before the responses.
// It exits non-zero when a request is not the one aiquokka sends. It uses only
// shell builtins, because standIn leaves PATH with nothing else on it.
const appServerScript = `#!/bin/sh
read -r init
read -r initialized
read -r req
case "$init$initialized$req" in
  *'"method":"initialize"'*'"method":"initialized"'*'"method":"account/rateLimits/read"'*) ;;
  *) exit 1 ;;
esac
printf '%s\n' \
  '{"method":"remoteControl/status/changed","params":{"status":"disabled"}}' \
  '{"id":1,"result":{"userAgent":"aiquokka/0.162.1","codexHome":"/tmp/codex","platformFamily":"unix","platformOs":"macos"}}' \
  '{"id":2,"result":{"ordinaryUsageAllowed":true,"rateLimits":{"limitId":"codex","primary":{"usedPercent":12,"windowDurationMins":300,"resetsAt":1792295892},"secondary":{"usedPercent":40,"windowDurationMins":10080,"resetsAt":1792900000},"credits":{"hasCredits":true,"unlimited":false,"balance":"4.50"},"planType":"plus"},"rateLimitResetCredits":{"availableCount":2,"credits":null}}}'
`

func TestFetchFromAppServerWithoutAuthFile(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	standIn(t, appServerScript)

	report, err := Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if report.Plan != "plus" {
		t.Errorf("Plan = %q, want plus", report.Plan)
	}
	if len(report.Windows) != 2 {
		t.Fatalf("got %d windows, want 2: %+v", len(report.Windows), report.Windows)
	}
	five := report.Windows[0]
	if five.Label != "5h" || five.Duration != 5*time.Hour {
		t.Errorf("first window = %q %v, want 5h 5h0m0s", five.Label, five.Duration)
	}
	if five.UsedPercent == nil || *five.UsedPercent != 12 {
		t.Errorf("5h used = %v, want 12", five.UsedPercent)
	}
	if want := time.Unix(1792295892, 0); !five.ResetsAt.Equal(want) {
		t.Errorf("5h resets = %v, want %v", five.ResetsAt, want)
	}
	weekly := report.Windows[1]
	if weekly.Label != "Weekly" || weekly.Duration != 7*24*time.Hour {
		t.Errorf("second window = %q %v, want Weekly 168h0m0s", weekly.Label, weekly.Duration)
	}
	want := []usage.Fact{{Label: "Resets", Value: "2"}, {Label: "Credits", Value: "4.50"}}
	if len(report.Extra) != len(want) {
		t.Fatalf("Extra = %+v, want %+v", report.Extra, want)
	}
	for i := range want {
		if report.Extra[i] != want[i] {
			t.Errorf("Extra[%d] = %+v, want %+v", i, report.Extra[i], want[i])
		}
	}
}

// TestFetchNoLoginAndNoCodex checks that with no auth.json and no codex the
// not-configured error names the auth.json path it looked at.
func TestFetchNoLoginAndNoCodex(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	standIn(t, "")

	_, err := Fetch(context.Background())
	if !usage.IsNotConfigured(err) {
		t.Fatalf("Fetch error = %v, want not configured", err)
	}
	if want := filepath.Join(home, "auth.json"); !strings.Contains(err.Error(), want) {
		t.Errorf("message = %q, want it to name %s", err, want)
	}
	if !strings.Contains(err.Error(), "run `codex login`") {
		t.Errorf("message = %q, want the login hint", err)
	}
}

// TestFetchAppServerFailureIsNotConfigured checks that a codex that does not
// answer produces the not-configured error with the app-server wording, and
// no Keychain read is attempted (runSecurity no longer exists for codex).
func TestFetchAppServerFailureIsNotConfigured(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	standIn(t, "#!/bin/sh\nexit 1\n")

	_, err := Fetch(context.Background())
	if !usage.IsNotConfigured(err) {
		t.Fatalf("Fetch error = %v, want not configured", err)
	}
	if !strings.Contains(err.Error(), "codex app-server did not answer") {
		t.Errorf("message = %q, want the app-server wording", err)
	}
}

// TestFetchAuthFileFirst checks that an auth.json login is used and codex is
// not asked: the stand-in codex fails if it is called.
func TestFetchAuthFileFirst(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":7,"limit_window_seconds":18000,"reset_after_seconds":600}}}`))
	}))
	defer srv.Close()
	old := usageEndpoint
	usageEndpoint = srv.URL
	t.Cleanup(func() { usageEndpoint = old })

	home := t.TempDir()
	auth := `{"tokens":{"access_token":"tok-1","account_id":"acc-1"}}`
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(auth), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	standIn(t, "#!/bin/sh\nexit 1\n")

	report, err := Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if gotAuth != "Bearer tok-1" {
		t.Errorf("Authorization = %q, want Bearer tok-1", gotAuth)
	}
	if report.Plan != "pro" || len(report.Windows) != 1 || report.Windows[0].Label != "5h" {
		t.Errorf("report = %+v, want pro with a 5h window", report)
	}
}

// TestFetchSilentAppServerIsKilled checks that a codex that reads its requests
// and never answers is killed at the timeout, so Fetch returns instead of
// hanging on launchd. The stand-in blocks on stdin, which only the kill ends.
func TestFetchSilentAppServerIsKilled(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	standIn(t, "#!/bin/sh\nwhile :; do read -r line || :; done\n")
	old := appServerTimeout
	appServerTimeout = 200 * time.Millisecond
	t.Cleanup(func() { appServerTimeout = old })

	start := time.Now()
	_, err := Fetch(context.Background())
	if !usage.IsNotConfigured(err) {
		t.Fatalf("Fetch error = %v, want not configured", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Fetch took %v, want it cut off near the timeout", d)
	}
}
