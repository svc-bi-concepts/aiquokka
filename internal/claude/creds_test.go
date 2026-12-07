package claude

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestLoadCredentialsPrefersFileOverKeychain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"claudeAiOauth":{"accessToken":"file-token","refreshToken":"file-refresh"}}`)
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	original := readKeychainCredentials
	t.Cleanup(func() { readKeychainCredentials = original })
	readKeychainCredentials = func(context.Context, string) ([]byte, error) {
		return []byte(`{"accessToken":"keychain-token"}`), nil
	}

	o, err := loadCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if o.AccessToken != "file-token" {
		t.Fatalf("AccessToken = %q, want file-token", o.AccessToken)
	}
}

func TestLoadCredentialsFallsBackToKeychainWhenFileHasNoToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	original := readKeychainCredentials
	t.Cleanup(func() { readKeychainCredentials = original })
	readKeychainCredentials = func(context.Context, string) ([]byte, error) {
		return []byte(`{"accessToken":"keychain-token"}`), nil
	}

	o, err := loadCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if o.AccessToken != "keychain-token" {
		t.Fatalf("AccessToken = %q, want keychain-token", o.AccessToken)
	}
}

func TestLoadCredentialsFallsBackToKeychain(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	original := readKeychainCredentials
	t.Cleanup(func() { readKeychainCredentials = original })
	readKeychainCredentials = func(context.Context, string) ([]byte, error) {
		return []byte(`{"accessToken":"keychain-token"}`), nil
	}

	o, err := loadCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if o.AccessToken != "keychain-token" {
		t.Fatalf("AccessToken = %q, want keychain-token", o.AccessToken)
	}
}

// keychainItems stubs the Keychain seam with items keyed by service name. A
// missing key reads as not found, as the security tool reports it.
func keychainItems(t *testing.T, items map[string][]byte) {
	t.Helper()
	original := readKeychainCredentials
	t.Cleanup(func() { readKeychainCredentials = original })
	readKeychainCredentials = func(_ context.Context, service string) ([]byte, error) {
		if data, ok := items[service]; ok {
			return data, nil
		}
		return nil, errKeychainCredentialsNotFound
	}
}

// oauthItem is a Keychain item holding a token that expires at expiresAt
// (milliseconds since the epoch, as Claude Code writes it).
func oauthItem(token string, expiresAt int64) []byte {
	return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"ref","expiresAt":%d}}`, token, expiresAt))
}

func futureMs() int64 { return time.Now().Add(time.Hour).UnixMilli() }

func pastMs() int64 { return time.Now().Add(-time.Hour).UnixMilli() }

func TestClaudeKeychainServicesSuffixes(t *testing.T) {
	t.Setenv("HOME", "/Users/example")
	t.Setenv("CLAUDE_CONFIG_DIR", "/custom/dir")
	got := claudeKeychainServices("/Users/example")
	want := []string{
		"Claude Code-credentials-7b56fb85",
		"Claude Code-credentials-402b469b",
		"Claude Code-credentials",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("services = %q, want %q", got, want)
	}
}

func TestClaudeKeychainServicesWithoutConfigDirUsesHomeSuffix(t *testing.T) {
	t.Setenv("HOME", "/Users/bsaladin")
	t.Setenv("CLAUDE_CONFIG_DIR", "") // registers restore of the caller's value
	os.Unsetenv("CLAUDE_CONFIG_DIR")
	got := claudeKeychainServices("/Users/bsaladin")
	want := []string{"Claude Code-credentials-30fd20d1", "Claude Code-credentials"}
	if !slices.Equal(got, want) {
		t.Fatalf("services = %q, want %q", got, want)
	}
}

func TestLoadCredentialsSuffixedItemWins(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "/Users/bsaladin/.claude")
	keychainItems(t, map[string][]byte{
		"Claude Code-credentials-30fd20d1": oauthItem("suffixed-token", futureMs()),
		"Claude Code-credentials":          oauthItem("plain-token", futureMs()),
	})

	o, err := loadCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if o.AccessToken != "suffixed-token" {
		t.Fatalf("AccessToken = %q, want suffixed-token", o.AccessToken)
	}
}

func TestLoadCredentialsEnvLessUsesHomeSuffix(t *testing.T) {
	t.Setenv("HOME", "/Users/example")
	t.Setenv("CLAUDE_CONFIG_DIR", "") // registers restore of the caller's value
	os.Unsetenv("CLAUDE_CONFIG_DIR")
	keychainItems(t, map[string][]byte{
		"Claude Code-credentials-402b469b": oauthItem("home-suffixed-token", futureMs()),
		"Claude Code-credentials-30fd20d1": oauthItem("other-config-token", futureMs()),
	})

	o, err := loadCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if o.AccessToken != "home-suffixed-token" {
		t.Fatalf("AccessToken = %q, want home-suffixed-token", o.AccessToken)
	}
}

func TestLoadCredentialsExpiredSuffixedFallsBackToValidPlain(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "/Users/bsaladin/.claude")
	keychainItems(t, map[string][]byte{
		"Claude Code-credentials-30fd20d1": oauthItem("old-suffixed", pastMs()),
		"Claude Code-credentials":          oauthItem("plain-token", futureMs()),
	})

	o, err := loadCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if o.AccessToken != "plain-token" {
		t.Fatalf("AccessToken = %q, want plain-token", o.AccessToken)
	}
}

func TestLoadCredentialsAllExpiredIsStale(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "/Users/bsaladin/.claude")
	keychainItems(t, map[string][]byte{
		"Claude Code-credentials-30fd20d1": oauthItem("old-suffixed", pastMs()),
		"Claude Code-credentials":          oauthItem("old-plain", pastMs()),
	})
	refuseNetwork(t)

	_, err := Fetch(context.Background())
	if !errors.Is(err, errStale) {
		t.Fatalf("Fetch error = %v, want stale", err)
	}
}

func TestLoadCredentialsSkipsUnparseableSuffixedItem(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "/Users/bsaladin/.claude")
	keychainItems(t, map[string][]byte{
		"Claude Code-credentials-30fd20d1": []byte(`{"claudeAiOauth":{"accessToken":""}}`),
		"Claude Code-credentials":          oauthItem("plain-token", futureMs()),
	})

	o, err := loadCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if o.AccessToken != "plain-token" {
		t.Fatalf("AccessToken = %q, want plain-token", o.AccessToken)
	}
}
