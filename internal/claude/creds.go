// Package claude reads Claude Code credentials and fetches subscription usage.
package claude

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/McKean/aiquokka/internal/usage"
)

// credentialsPath is ~/.claude/.credentials.json.
func credentialsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", ".credentials.json"), nil
}

// oauth mirrors the claudeAiOauth object in .credentials.json.
type oauth struct {
	AccessToken           string   `json:"accessToken"`
	RefreshToken          string   `json:"refreshToken"`
	ExpiresAt             int64    `json:"expiresAt"`
	RefreshTokenExpiresAt int64    `json:"refreshTokenExpiresAt"`
	Scopes                []string `json:"scopes"`
	SubscriptionType      string   `json:"subscriptionType"`
	RateLimitTier         string   `json:"rateLimitTier"`
}

type credentialsFile struct {
	ClaudeAiOauth oauth `json:"claudeAiOauth"`
}

var errKeychainCredentialsNotFound = errors.New("Claude Code Keychain credentials not found")

// errStale means the access token has expired. aiquokka does not refresh it
// and never writes Claude Code's credentials: running claude renews the token.
var errStale = errors.New("Claude credentials are stale: the access token expired — run `claude`")

// readKeychainCredentials is a private seam so tests never touch the real
// Keychain. Production code always uses the platform implementation; it reads
// the generic-password item named by service.
var readKeychainCredentials = loadKeychainCredentials

// claudeKeychainServices lists the Keychain items to try, in order. Claude Code
// suffixes its item with the first 8 hex digits of sha256 of its config
// directory: CLAUDE_CONFIG_DIR when set, else ~/.claude. launchd jobs have no
// CLAUDE_CONFIG_DIR, so the ~/.claude suffix is the one they need. The plain
// name is the older unsuffixed item.
func claudeKeychainServices(home string) []string {
	var services []string
	add := func(service string) {
		for _, s := range services {
			if s == service {
				return
			}
		}
		services = append(services, service)
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		add(claudeCredentialsService + "-" + configDirSuffix(dir))
	}
	add(claudeCredentialsService + "-" + configDirSuffix(filepath.Join(home, ".claude")))
	add(claudeCredentialsService)
	return services
}

// configDirSuffix is the Keychain item suffix Claude Code derives from its
// config directory string.
func configDirSuffix(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:])[:8]
}

// expired reports whether the access token is past its expiry.
func (o oauth) expired(now time.Time) bool {
	if o.ExpiresAt == 0 {
		return false
	}
	return now.UnixMilli() >= o.ExpiresAt
}

// loadCredentials prefers ~/.claude/.credentials.json when it contains an
// OAuth access token and falls back to the macOS Keychain otherwise.
func loadCredentials(ctx context.Context) (*oauth, error) {
	path, err := credentialsPath()
	if err != nil {
		return nil, err
	}

	data, fileErr := os.ReadFile(path)
	if fileErr == nil {
		o, _, err := parseCredentials(data)
		if err == nil {
			return o, nil
		}
		fileErr = fmt.Errorf("parsing %s: %w", path, err)
	} else if !os.IsNotExist(fileErr) {
		return nil, fileErr
	}

	o, err := loadKeychainOAuth(ctx)
	if err != nil {
		return nil, err
	}
	if o != nil {
		return o, nil
	}

	if fileErr != nil && !os.IsNotExist(fileErr) {
		return nil, fileErr
	}
	return nil, usage.NotConfigured("no Claude credentials at %s — run `claude` to log in", path)
}

// loadKeychainOAuth returns the first Keychain credential, in the order of
// claudeKeychainServices, that has not expired. Items that do not parse are
// skipped. When every readable item has expired, it returns the first of them
// so the caller reports the token as stale. It returns nil when no item exists.
func loadKeychainOAuth(ctx context.Context) (*oauth, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var firstExpired *oauth
	var parseErr error
	for _, service := range claudeKeychainServices(home) {
		data, err := readKeychainCredentials(ctx, service)
		if errors.Is(err, errKeychainCredentialsNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		o, _, err := parseCredentials(data)
		if err != nil {
			if parseErr == nil {
				parseErr = err
			}
			continue
		}
		if !o.expired(now) {
			return o, nil
		}
		if firstExpired == nil {
			firstExpired = o
		}
	}
	if firstExpired != nil {
		return firstExpired, nil
	}
	return nil, parseErr
}

// parseCredentials accepts both the historical file envelope and a bare OAuth
// object, which lets the Keychain backend read whichever representation the
// installed Claude Code version uses.
func parseCredentials(data []byte) (*oauth, bool, error) {
	var cf credentialsFile
	if err := json.Unmarshal(data, &cf); err == nil && cf.ClaudeAiOauth.AccessToken != "" {
		return &cf.ClaudeAiOauth, false, nil
	}

	var o oauth
	if err := json.Unmarshal(data, &o); err != nil {
		return nil, false, err
	}
	if o.AccessToken == "" {
		return nil, false, fmt.Errorf("no OAuth access token")
	}
	return &o, true, nil
}
