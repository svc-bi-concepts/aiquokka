package antigravity

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/McKean/aiquokka/internal/httpx/httpxtest"
	"github.com/McKean/aiquokka/internal/usage"
)

func stubKeyring(t *testing.T, r func(context.Context) ([]byte, error)) {
	t.Helper()
	origRead := readKeyring
	t.Cleanup(func() { readKeyring = origRead })
	if r != nil {
		readKeyring = r
	} else {
		readKeyring = func(context.Context) ([]byte, error) { return nil, errKeyringNotFound }
	}
}

func writeTokenFile(t *testing.T, body string) string {
	t.Helper()
	stubKeyring(t, nil)
	dir := t.TempDir()
	path := filepath.Join(dir, "antigravity-oauth-token")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tokenEnvVar, path)
	return path
}

func makeIDToken(email string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(`{"email":"`+email+`"}`)) + ".sig"
}

func TestParseQuotaSummaryWindowIDsAndLengths(t *testing.T) {
	body := []byte(`{
		"groups": [
			{
				"displayName": "Gemini Models",
				"buckets": [
					{
						"bucketId": "gemini-weekly",
						"displayName": "Weekly Limit Remaining",
						"window": "weekly",
						"remainingFraction": 0.93,
						"resetTime": "2026-11-19T18:29:53Z"
					},
					{
						"bucketId": "gemini-5h",
						"displayName": "Five Hour Limit Remaining",
						"window": "5h",
						"remainingFraction": 0.85,
						"resetTime": "2026-11-13T09:06:05Z"
					}
				]
			},
			{
				"displayName": "Gemini 4 Argon",
				"buckets": [
					{
						"bucketId": "gemini-argon-wtu-weekly",
						"displayName": "Gemini 4 Argon Weekly Limit",
						"window": "weekly",
						"remainingFraction": 0,
						"resetTime": "2026-11-14T13:03:20Z"
					},
					{
						"bucketId": "extra-daily",
						"displayName": "Daily Limit Remaining",
						"window": "daily",
						"remainingFraction": 0.5
					},
					{
						"bucketId": "unknown-no-reset",
						"displayName": "No Reset Limit",
						"window": "5h",
						"remainingFraction": 1
					},
					{
						"bucketId": "unknown-no-remaining",
						"displayName": "No Remaining Limit",
						"window": "weekly",
						"resetTime": "2026-11-14T13:03:20Z"
					}
				]
			}
		]
	}`)

	report, err := parseQuotaSummary(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Windows) != 6 {
		t.Fatalf("got %d windows, want 6", len(report.Windows))
	}

	w0 := report.Windows[0]
	if w0.ID != "gemini-models/weekly-limit-remaining" {
		t.Errorf("w0.ID = %q", w0.ID)
	}
	if w0.Label != "Gemini Models - Weekly" {
		t.Errorf("w0.Label = %q", w0.Label)
	}
	if w0.Duration != 7*24*time.Hour {
		t.Errorf("w0.Duration = %v", w0.Duration)
	}
	if w0.UsedPercent == nil || *w0.UsedPercent < 6.9 || *w0.UsedPercent > 7.1 {
		t.Errorf("w0.UsedPercent = %v", w0.UsedPercent)
	}

	w1 := report.Windows[1]
	if w1.ID != "gemini-models/five-hour-limit-remaining" {
		t.Errorf("w1.ID = %q", w1.ID)
	}
	if w1.Label != "Gemini Models - 5h" {
		t.Errorf("w1.Label = %q", w1.Label)
	}
	if w1.Duration != 5*time.Hour {
		t.Errorf("w1.Duration = %v", w1.Duration)
	}

	w2 := report.Windows[2]
	if w2.UsedPercent == nil || *w2.UsedPercent != 100 {
		t.Errorf("w2.UsedPercent = %v, want 100", w2.UsedPercent)
	}

	w3 := report.Windows[3]
	if w3.Label != "Gemini 4 Argon - Daily Limit" || w3.Duration != 0 {
		t.Errorf("w3 = %+v", w3)
	}
	if w3.UsedPercent != nil {
		t.Errorf("w3.UsedPercent = %v, want nil without resetTime", w3.UsedPercent)
	}

	w4 := report.Windows[4]
	if w4.UsedPercent != nil {
		t.Errorf("w4.UsedPercent = %v, want nil without resetTime", w4.UsedPercent)
	}

	w5 := report.Windows[5]
	if w5.UsedPercent != nil {
		t.Errorf("w5.UsedPercent = %v, want nil without remainingFraction", w5.UsedPercent)
	}
}

func TestParseQuotaSummarySkipsDisabledBuckets(t *testing.T) {
	body := []byte(`{
		"groups": [{
			"displayName": "Gemini Models",
			"buckets": [
				{
					"bucketId": "gemini-weekly",
					"displayName": "Weekly Limit Remaining",
					"window": "weekly",
					"remainingFraction": 0.4
				},
				{
					"bucketId": "gemini-5h",
					"displayName": "Five Hour Limit Remaining",
					"window": "5h",
					"remainingFraction": 1,
					"disabled": true
				}
			]
		}]
	}`)

	report, err := parseQuotaSummary(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Windows) != 1 {
		t.Fatalf("got %d windows, want 1 (disabled 5h bucket must be omitted): %+v", len(report.Windows), report.Windows)
	}
	if report.Windows[0].ID != "gemini-models/weekly-limit-remaining" {
		t.Errorf("window ID = %q", report.Windows[0].ID)
	}
}

func TestParseQuotaSummaryAllDisabledReportsFact(t *testing.T) {
	body := []byte(`{
		"groups": [{
			"displayName": "Gemini Models",
			"buckets": [{
				"bucketId": "gemini-5h",
				"displayName": "Five Hour Limit Remaining",
				"window": "5h",
				"remainingFraction": 1,
				"disabled": true
			}]
		}]
	}`)

	report, err := parseQuotaSummary(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Windows) != 0 {
		t.Fatalf("Windows = %+v, want 0", report.Windows)
	}
	if len(report.Extra) != 1 || report.Extra[0].Label != "Usage" {
		t.Fatalf("Extra = %+v, want disabled usage fact", report.Extra)
	}
}

func TestDecodeKeyringSecret(t *testing.T) {
	want := []byte(`{"token":{"access_token":"abc"}}`)

	if got := decodeKeyringSecret(want); !bytes.Equal(got, want) {
		t.Errorf("raw = %q", got)
	}
	b64 := []byte(goKeyringBase64Prefix + base64.StdEncoding.EncodeToString(want))
	if got := decodeKeyringSecret(b64); !bytes.Equal(got, want) {
		t.Errorf("base64 = %q", got)
	}
	hexWrapped := []byte(hex.EncodeToString(b64))
	if got := decodeKeyringSecret(hexWrapped); !bytes.Equal(got, want) {
		t.Errorf("hex+base64 = %q", got)
	}
}

// A keyring login is read, never written back: the keyring seam is read-only,
// and a live token makes no token request.
func TestFetchKeyringOnlyLoginIsReadOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(tokenEnvVar, "")

	future := time.Now().Add(time.Hour).Format(time.RFC3339Nano)
	stored := `{
		"token": {"access_token": "kr-access", "refresh_token": "kr-refresh", "expiry": "` + future + `", "keep": 1},
		"auth_method": "consumer",
		"id_token_email": "kr@example.com"
	}`
	stubKeyring(t, func(context.Context) ([]byte, error) { return []byte(stored), nil })

	httpxtest.Stub(t, func(r *http.Request) (int, string) {
		switch {
		case r.URL.Path == "/v1internal:loadCodeAssist":
			if got := r.Header.Get("Authorization"); got != "Bearer kr-access" {
				t.Errorf("Authorization = %q, want Bearer kr-access", got)
			}
			return http.StatusOK, `{"cloudaicompanionProject":"aicode-consumers","paidTier":{"name":"Google AI Pro"}}`
		case r.URL.Path == "/v1internal:retrieveUserQuotaSummary":
			return http.StatusOK, `{"groups":[{"displayName":"Gemini Models","buckets":[{"displayName":"Weekly Limit Remaining","window":"weekly","remainingFraction":0.75}]}]}`
		default:
			t.Errorf("unexpected request: %s", r.URL.String())
			return http.StatusInternalServerError, ""
		}
	})

	report, err := Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Plan != "Google AI Pro" || report.Account == nil || report.Account.Email != "kr@example.com" {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestFetchFallsBackToFileWhenKeyringLockedAndPrefersFresher(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(tokenEnvVar, "")

	tokPath := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(tokPath), 0o700); err != nil {
		t.Fatal(err)
	}
	newer := time.Now().Add(2 * time.Hour).Format(time.RFC3339Nano)
	older := time.Now().Add(10 * time.Minute).Format(time.RFC3339Nano)

	if err := os.WriteFile(tokPath, []byte(`{
		"token": {"access_token": "file-access", "refresh_token": "ref", "expiry": "`+newer+`"},
		"id_token_email": "file@example.com"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Case 1: keyring is locked -> falls back cleanly to file.
	stubKeyring(t, func(context.Context) ([]byte, error) { return nil, errKeyringLocked })
	auth, err := loadAuth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if auth.Token.AccessToken != "file-access" || auth.source != sourceFile {
		t.Errorf("locked fallback got %+v", auth)
	}

	// Case 2: keyring has older token, file has newer -> chooses file.
	stubKeyring(t, func(context.Context) ([]byte, error) {
		return []byte(`{"token":{"access_token":"kr-older","refresh_token":"ref","expiry":"` + older + `"}}`), nil
	})
	auth, err = loadAuth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if auth.Token.AccessToken != "file-access" || auth.source != sourceFile {
		t.Errorf("fresher selection got %+v", auth)
	}
}

func TestFetchKeyringLockedWithoutFileSurfacesError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(tokenEnvVar, "")
	stubKeyring(t, func(context.Context) ([]byte, error) { return nil, errKeyringLocked })
	httpxtest.Refuse(t)

	_, err := Fetch(context.Background())
	if !errors.Is(err, errKeyringLocked) {
		t.Fatalf("err = %v, want errKeyringLocked", err)
	}
}

func TestFetchLoadsTierQuotaAndAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(tokenEnvVar, "")
	stubKeyring(t, nil)

	tokPath := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(tokPath), 0o700); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour).Format(time.RFC3339Nano)
	err := os.WriteFile(tokPath, []byte(`{
		"token": {"access_token": "valid-access", "refresh_token": "ref", "expiry": "`+future+`"},
		"auth_method": "consumer",
		"id_token_email": "user@example.com"
	}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	httpxtest.Stub(t, func(r *http.Request) (int, string) {
		if got := r.Header.Get("User-Agent"); got != apiUserAgent {
			t.Errorf("User-Agent = %q, want %q", got, apiUserAgent)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer valid-access" {
			t.Errorf("Authorization = %q", got)
		}
		rawBody, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1internal:loadCodeAssist":
			if !strings.Contains(string(rawBody), `"ANTIGRAVITY"`) {
				t.Errorf("loadCodeAssist body = %s", rawBody)
			}
			return http.StatusOK, `{
				"cloudaicompanionProject": "aicode-consumers",
				"currentTier": {"id": "free-tier", "name": "Antigravity"},
				"paidTier": {"id": "g1-pro-tier", "name": "Google AI Pro"}
			}`
		case "/v1internal:retrieveUserQuotaSummary":
			if !strings.Contains(string(rawBody), `"aicode-consumers"`) {
				t.Errorf("retrieveUserQuotaSummary body = %s", rawBody)
			}
			return http.StatusOK, `{
				"groups": [{
					"displayName": "Gemini Models",
					"buckets": [{"displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": 0.8}]
				}]
			}`
		default:
			t.Fatalf("unexpected request: %s", r.URL.String())
			return 0, ""
		}
	})

	report, err := Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Plan != "Google AI Pro" {
		t.Errorf("Plan = %q, want Google AI Pro", report.Plan)
	}
	if report.Account == nil || report.Account.Email != "user@example.com" {
		t.Errorf("Account = %+v", report.Account)
	}
	if len(report.Windows) != 1 {
		t.Fatalf("Windows = %+v", report.Windows)
	}
}

// An expired token is stale before any request, and a rejected one is stale
// with no retry, with or without --no-refresh. The token file is left as it was.
func TestFetchNoRefreshLeavesExpiredAndRejectedTokensAlone(t *testing.T) {
	expired := `{
		"token": {"access_token": "old", "refresh_token": "ref", "expiry": "2020-01-01T00:00:00Z"},
		"id_token_email": "user@example.com"
	}`
	path := writeTokenFile(t, expired)
	httpxtest.Refuse(t)

	for _, ctx := range []context.Context{context.Background(), usage.WithoutRefresh(context.Background())} {
		if _, err := Fetch(ctx); !errors.Is(err, errStale) {
			t.Fatalf("expired err = %v, want stale", err)
		}
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(after, []byte(expired)) {
		t.Fatalf("expired token file modified:\n%s", after)
	}

	future := time.Now().Add(time.Hour).Format(time.RFC3339Nano)
	rejected := `{"token":{"access_token":"revoked","refresh_token":"ref","expiry":"` + future + `"}}`
	path = writeTokenFile(t, rejected)
	httpxtest.Stub(t, func(r *http.Request) (int, string) {
		if r.URL.Host == "oauth2.googleapis.com" {
			t.Errorf("unexpected token request")
		}
		return http.StatusUnauthorized, `{}`
	})

	_, err := Fetch(usage.WithoutRefresh(context.Background()))
	if !errors.Is(err, errStale) {
		t.Fatalf("401 err = %v, want stale", err)
	}
	after, _ = os.ReadFile(path)
	if !bytes.Equal(after, []byte(rejected)) {
		t.Fatalf("rejected token file modified:\n%s", after)
	}
}

func TestFetchMissingTokenIsNotConfigured(t *testing.T) {
	stubKeyring(t, nil)
	t.Setenv(tokenEnvVar, filepath.Join(t.TempDir(), "missing"))
	httpxtest.Refuse(t)

	_, err := Fetch(context.Background())
	if !usage.IsNotConfigured(err) {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}
