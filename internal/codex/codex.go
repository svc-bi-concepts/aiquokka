package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/McKean/aiquokka/internal/httpx"
	"github.com/McKean/aiquokka/internal/usage"
)

// usageEndpoint is the ChatGPT backend on-demand usage endpoint (the same data
// Codex shows as "5h limit" / "weekly limit"). A variable so tests can point it
// at a local server.
var usageEndpoint = "https://chatgpt.com/backend-api/wham/usage"

// window mirrors rate_limit.{primary,secondary}_window from /wham/usage.
type window struct {
	UsedPercent        *float64 `json:"used_percent"`
	LimitWindowSeconds int64    `json:"limit_window_seconds"`
	ResetAt            *int64   `json:"reset_at"`
	ResetAfterSeconds  *int64   `json:"reset_after_seconds"`
}

type credits struct {
	HasCredits bool   `json:"has_credits"`
	Unlimited  bool   `json:"unlimited"`
	Balance    string `json:"balance"`
}

type usageResponse struct {
	PlanType  string `json:"plan_type"`
	RateLimit struct {
		Primary   *window `json:"primary_window"`
		Secondary *window `json:"secondary_window"`
	} `json:"rate_limit"`
	Credits               *credits `json:"credits"`
	RateLimitResetCredits *struct {
		AvailableCount           *int64 `json:"available_count"`
		ApplicableAvailableCount *int64 `json:"applicable_available_count"`
	} `json:"rate_limit_reset_credits"`
}

// Fetch reads local Codex credentials and returns the current usage windows.
// A rejected ChatGPT access token is reported as stale.
func Fetch(ctx context.Context) (*usage.Report, error) {
	resp, account, err := fetchUsage(ctx)
	if err != nil {
		return nil, err
	}

	// The window that is "primary" vs "secondary" depends on the plan (a Plus
	// plan reports only the weekly window as primary), so label each by its
	// actual duration rather than by position.
	report := &usage.Report{Provider: "Codex", Plan: resp.PlanType, Account: account}
	now := time.Now()
	for i, w := range []*window{resp.RateLimit.Primary, resp.RateLimit.Secondary} {
		if win := toWindow(w, now); win != nil {
			// The ID follows the length for the same reason as the label; the
			// position names a window only when the length is not reported.
			if win.ID = usage.LengthID(win.Duration); win.ID == "" {
				win.ID = []string{"primary", "secondary"}[i]
			}
			report.Windows = append(report.Windows, *win)
		}
	}
	report.Extra = extras(resp)
	return report, nil
}

// fetchUsage reads the usage from auth.json, with the account it names. Without
// one, the login is in codex itself (hardened, see appserver.go), so codex is
// asked and no account is named; if it cannot answer either, the login is
// missing.
func fetchUsage(ctx context.Context) (*usageResponse, *usage.Account, error) {
	auth, err := loadAuth()
	if errors.Is(err, errNoAuthFile) {
		resp, aerr := appServerUsage(ctx)
		if aerr != nil {
			// authPath cannot fail here: loadAuth just resolved the same path.
			path, _ := authPath()
			return nil, nil, usage.NotConfigured("no Codex credentials at %s, and codex app-server did not answer — run `codex login`", path)
		}
		return resp, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	resp, err := getUsage(ctx, auth)
	if err != nil {
		return nil, nil, err
	}
	return resp, auth.account(), nil
}

// getUsage performs the authed GET. A 401 is reported as stale rather than
// refreshed: aiquokka reads usage and never writes Codex's auth.json.
func getUsage(ctx context.Context, auth *authFile) (*usageResponse, error) {
	resp, status, err := doUsage(ctx, auth.Tokens.AccessToken, auth.Tokens.AccountID)
	if err == nil {
		return resp, nil
	}
	if status == http.StatusUnauthorized {
		return nil, errStale
	}
	return nil, err
}

// doUsage issues the raw request and returns the parsed body plus HTTP status.
func doUsage(ctx context.Context, accessToken, accountID string) (*usageResponse, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, usageEndpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if accountID != "" {
		req.Header.Set("ChatGPT-Account-Id", accountID)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "aiquokka")
	req.Header.Set("originator", "codex_cli_rs")

	httpResp, err := httpx.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer httpResp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, httpResp.StatusCode, fmt.Errorf("%s: %s", httpResp.Status, string(body))
	}
	var out usageResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, httpResp.StatusCode, fmt.Errorf("decoding usage: %w", err)
	}
	return &out, httpResp.StatusCode, nil
}

// toWindow converts a /wham/usage window to the shared model, deriving the
// label from the window's duration.
func toWindow(w *window, now time.Time) *usage.Window {
	if w == nil || w.UsedPercent == nil {
		return nil
	}
	out := usage.Window{Label: windowLabel(w.LimitWindowSeconds), UsedPercent: w.UsedPercent}
	if w.LimitWindowSeconds > 0 {
		out.Duration = time.Duration(w.LimitWindowSeconds) * time.Second
	}
	switch {
	case w.ResetAt != nil && *w.ResetAt > 0:
		out.ResetsAt = time.Unix(*w.ResetAt, 0)
	case w.ResetAfterSeconds != nil && *w.ResetAfterSeconds > 0:
		out.ResetsAt = now.Add(time.Duration(*w.ResetAfterSeconds) * time.Second)
	}
	return &out
}

// windowLabel names a window by its length in seconds.
func windowLabel(seconds int64) string {
	switch seconds {
	case 0:
		return "window"
	case 18000:
		return "5h"
	case 604800:
		return "Weekly"
	}
	switch {
	case seconds%86400 == 0:
		return fmt.Sprintf("%dd", seconds/86400)
	case seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	case seconds%60 == 0:
		return fmt.Sprintf("%dm", seconds/60)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}

// extras surfaces Codex-specific facts: reset credits ("amount of resets") and
// pay-as-you-go credit balance.
func extras(r *usageResponse) []usage.Fact {
	var facts []usage.Fact
	if rc := r.RateLimitResetCredits; rc != nil && rc.AvailableCount != nil {
		v := strconv.FormatInt(*rc.AvailableCount, 10)
		if rc.ApplicableAvailableCount != nil && *rc.ApplicableAvailableCount != *rc.AvailableCount {
			v = fmt.Sprintf("%d (%d usable now)", *rc.AvailableCount, *rc.ApplicableAvailableCount)
		}
		facts = append(facts, usage.Fact{Label: "Resets", Value: v})
	}
	if c := r.Credits; c != nil {
		switch {
		case c.Unlimited:
			facts = append(facts, usage.Fact{Label: "Credits", Value: "unlimited"})
		case c.HasCredits && c.Balance != "":
			facts = append(facts, usage.Fact{Label: "Credits", Value: c.Balance})
		}
	}
	return facts
}
