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

// configDir is $CLAUDE_CONFIG_DIR when set, as Claude Code does, else ~/.claude.
func configDir() (string, error) {
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude"), nil
}

// credentialsPath is .credentials.json in the Claude config dir.
func credentialsPath() (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ".credentials.json"), nil
}

// accountPath is where Claude Code records the account: .claude.json inside
// $CLAUDE_CONFIG_DIR when set, otherwise ~/.claude.json.
func accountPath() (string, error) {
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" {
		return filepath.Join(v, ".claude.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude.json"), nil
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
	if dir, err := configDir(); err == nil {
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

// loadCredentials returns the live credential across both stores: the file in
// the Claude config dir when it holds a live OAuth access token, else the
// Keychain item when one is live. The Keychain is only read when the file is
// missing, unparseable, or expired. When neither store is live, the file keeps
// its place, so the caller reports it as stale.
func loadCredentials(ctx context.Context) (*oauth, error) {
	path, err := credentialsPath()
	if err != nil {
		return nil, err
	}

	var fileCreds *oauth
	var fileErr error
	if data, err := os.ReadFile(path); err == nil {
		if o, _, perr := parseCredentials(data); perr == nil {
			fileCreds = o
		} else {
			fileErr = fmt.Errorf("parsing %s: %w", path, perr)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	} else {
		fileErr = err
	}

	if fileCreds != nil && !fileCreds.expired(time.Now()) {
		return fileCreds, nil
	}

	o, err := loadKeychainOAuth(ctx)
	switch {
	case errors.Is(err, context.Canceled):
		return nil, err
	case err == nil && o != nil && !o.expired(time.Now()):
		return o, nil
	case fileCreds != nil:
		return fileCreds, nil
	case err != nil:
		return nil, err
	case o != nil:
		return o, nil
	case fileErr != nil && !os.IsNotExist(fileErr):
		return nil, fileErr
	default:
		return nil, usage.NotConfigured("no Claude credentials at %s — run `claude` to log in", path)
	}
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

// loadAccount reads who is logged in from the account file, where Claude Code
// records the account at login (the credential itself, file or Keychain,
// holds only tokens). It returns nil when the file or the entry is missing.
func loadAccount() *usage.Account {
	path, err := accountPath()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg struct {
		OAuthAccount struct {
			AccountUUID  string `json:"accountUuid"`
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return nil
	}
	return usage.NewAccount(cfg.OAuthAccount.AccountUUID, cfg.OAuthAccount.EmailAddress)
}
