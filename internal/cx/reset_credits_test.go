package cx

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDashboardRedeemsTheReviewedCodexResetAndRefreshesItsAccount(t *testing.T) {
	p := makeTestPaths(t)
	a := Account{ID: "reviewed", Name: "reviewed", AccountID: "acct"}
	other := Account{ID: "other", Name: "other"}
	writeTestAccount(t, p, a)
	record := filepath.Join(t.TempDir(), "request.json")
	t.Setenv("CX_TEST_RESET_REQUEST", record)
	t.Setenv("CX_TEST_RESET_ACCOUNT", p.accountDir(a.ID))
	bin := t.TempDir()
	script := `#!/bin/sh
[ "$1" = app-server ] && [ "$CODEX_HOME" = "$CX_TEST_RESET_ACCOUNT" ] || exit 1
IFS= read -r initialize
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r initialized
IFS= read -r request
printf '%s\n' "$request" > "$CX_TEST_RESET_REQUEST"
printf '%s\n' '{"id":2,"result":{"outcome":"reset"}}'
`
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	resetAt := time.Now().Add(3 * 24 * time.Hour).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("ChatGPT-Account-Id") != a.AccountID {
			t.Errorf("unexpected refresh: %s %s", r.Method, r.URL.Path)
		}
		if _, err := os.Stat(record); err != nil {
			t.Errorf("refresh started before redemption: %v", err)
		}
		switch r.URL.Path {
		case "/usage":
			fmt.Fprintf(w, `{"rate_limit":{"secondary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_at":%d}}}`, resetAt)
		case "/banked":
			fmt.Fprint(w, `{"available_count":0,"credits":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldUsage, oldCredits, oldClient := directUsageEndpoint, directResetCreditsEndpoint, directUsageHTTPClient
	directUsageEndpoint, directResetCreditsEndpoint, directUsageHTTPClient = server.URL+"/usage", server.URL+"/banked", server.Client()
	t.Cleanup(func() {
		directUsageEndpoint, directResetCreditsEndpoint, directUsageHTTPClient = oldUsage, oldCredits, oldClient
	})

	reset := BankedReset{ID: "reviewed-reset", ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339)}
	v := newDashboardView(p, []Account{other, a}, []UsageResult{
		{Account: other, Usage: WeeklyUsage{UsedPercent: 80}},
		{Account: a, Usage: WeeklyUsage{UsedPercent: 90}, BankedLoaded: true, BankedResets: []BankedReset{reset}},
	}, 0)
	v.redeem = bankedChoice{account: a, reset: reset}
	out := captureStdout(t, func() { redeemDashboardReset(p, &v) })
	if !strings.Contains(out, "Banked reset used") || v.results[1].Usage.ResetsAt != resetAt || len(v.results[1].BankedResets) != 0 || v.results[0].Usage.UsedPercent != 80 {
		t.Fatalf("the review should refresh only the account whose reset was used: %+v\n%s", v.results, out)
	}
	var request struct {
		Method string `json:"method"`
		Params struct {
			CreditID       string `json:"creditId"`
			IdempotencyKey string `json:"idempotencyKey"`
		} `json:"params"`
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &request); err != nil {
		t.Fatal(err)
	}
	if request.Method != "account/rateLimitResetCredit/consume" || request.Params.CreditID != reset.ID || request.Params.IdempotencyKey == "" {
		t.Fatalf("unexpected redemption request: %+v", request)
	}
}

func TestFetchBankedResetsDirectUsesCodexBackendContract(t *testing.T) {
	p := makeTestPaths(t)
	a := Account{ID: "a", Name: "primary", AccountID: "acct"}
	writeTestAccount(t, p, a)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer access" {
			t.Errorf("Authorization=%q", got)
		}
		if got := r.Header.Get("ChatGPT-Account-Id"); got != "acct" {
			t.Errorf("ChatGPT-Account-Id=%q", got)
		}
		if got := r.Header.Get("User-Agent"); got != "codex-cli" {
			t.Errorf("User-Agent=%q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"available_count": 2,
			"credits": [
				{"id":"later","reset_type":"codex_rate_limits","status":"available","granted_at":"2026-08-01T00:00:00Z","expires_at":"2026-09-01T00:00:00Z","title":"Later reset"},
				{"id":"used","reset_type":"codex_rate_limits","status":"redeemed","granted_at":"2026-08-01T00:00:00Z","expires_at":"2026-08-25T00:00:00Z","title":"Used reset"},
				{"id":"soon","reset_type":"codex_rate_limits","status":"available","granted_at":"2026-08-01T00:00:00Z","expires_at":"2026-08-24T00:00:00Z","title":"Soon reset"}
			]
		}`))
	}))
	defer server.Close()

	oldEndpoint, oldClient := directResetCreditsEndpoint, directUsageHTTPClient
	directResetCreditsEndpoint, directUsageHTTPClient = server.URL, server.Client()
	defer func() {
		directResetCreditsEndpoint, directUsageHTTPClient = oldEndpoint, oldClient
	}()

	resets, err := fetchBankedResetsDirect(p, a)
	if err != nil {
		t.Fatal(err)
	}
	if len(resets) != 2 {
		t.Fatalf("resets=%+v", resets)
	}
	if resets[0].ID != "soon" || resets[1].ID != "later" {
		t.Fatalf("banked resets should be sorted by expiry: %+v", resets)
	}
}

func TestFetchAllUsageReadsUsageAndBankedResetsWithoutCodex(t *testing.T) {
	p := makeTestPaths(t)
	a := Account{ID: "a", Name: "primary", AccountID: "acct"}
	writeTestAccount(t, p, a)

	usageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rate_limit":{"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_at":321}}}`))
	}))
	defer usageServer.Close()
	creditsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"available_count":1,"credits":[{"id":"credit-1","status":"available","expires_at":"2026-09-01T00:00:00Z"}]}`))
	}))
	defer creditsServer.Close()

	oldUsageEndpoint, oldCreditsEndpoint, oldClient := directUsageEndpoint, directResetCreditsEndpoint, directUsageHTTPClient
	directUsageEndpoint, directResetCreditsEndpoint, directUsageHTTPClient = usageServer.URL, creditsServer.URL, usageServer.Client()
	defer func() {
		directUsageEndpoint, directResetCreditsEndpoint, directUsageHTTPClient = oldUsageEndpoint, oldCreditsEndpoint, oldClient
	}()
	t.Setenv("PATH", t.TempDir())

	rs := fetchAllUsage(p, []Account{a})
	if len(rs) != 1 || rs[0].Err != "" || rs[0].BankedErr != "" || !rs[0].BankedLoaded {
		t.Fatalf("result=%+v", rs)
	}
	if rs[0].Usage.UsedPercent != 10 || len(rs[0].BankedResets) != 1 || rs[0].BankedResets[0].ID != "credit-1" {
		t.Fatalf("result=%+v", rs[0])
	}
}

func TestFetchAllUsageNamesReloginWhenTheSignInExpired(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell helper")
	}
	p := makeTestPaths(t)
	a := Account{ID: "a", Name: "primary", AccountID: "acct"}
	writeTestAccount(t, p, a)

	expired := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Provided authentication token is expired. Please try signing in again.","code":"token_expired"}}`))
	}))
	defer expired.Close()
	oldUsageEndpoint, oldCreditsEndpoint, oldClient := directUsageEndpoint, directResetCreditsEndpoint, directUsageHTTPClient
	directUsageEndpoint, directResetCreditsEndpoint, directUsageHTTPClient = expired.URL, expired.URL, expired.Client()
	defer func() {
		directUsageEndpoint, directResetCreditsEndpoint, directUsageHTTPClient = oldUsageEndpoint, oldCreditsEndpoint, oldClient
	}()

	// Codex fails to refresh a reused refresh token and reports the 401 it got.
	bin := t.TempDir()
	script := `#!/bin/sh
IFS= read -r init
echo '{"id":1,"result":{}}'
IFS= read -r initialized
IFS= read -r request
echo '{"id":2,"error":{"code":-32603,"message":"failed to fetch codex rate limits: GET https://chatgpt.com/backend-api/wham/usage failed: 401 Unauthorized"}}'
`
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	r := fetchAllUsage(p, []Account{a})[0]
	if !r.SignInExpired || r.Err != "sign-in expired · run cx relogin primary" || r.BankedErr != "sign-in expired" {
		t.Fatalf("result=%+v", r)
	}
}

func TestBankedDetailRowShowsExpiry(t *testing.T) {
	t.Setenv("LC_TIME", "tr_TR.UTF-8")
	oldColor := useColor
	useColor = false
	defer func() { useColor = oldColor }()

	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	reset := BankedReset{ID: "a", ExpiresAt: "2026-08-24T14:03:00Z"}
	row := bankedDetailRow(reset, now, 0)
	expiry := time.Date(2026, 8, 24, 14, 3, 0, 0, time.UTC).Local()
	if !strings.Contains(row, expiry.Format("02.01.2006 15:04")) {
		t.Fatalf("detail row=%q", row)
	}
	if !strings.HasSuffix(row, " · 3d 2h 3m") {
		t.Fatalf("detail row=%q", row)
	}
	if narrow := bankedDetailRow(reset, now, 14); narrow != "●  3d 2h 3m" {
		t.Fatalf("narrow detail row=%q", narrow)
	}
	if past := bankedDetailRow(BankedReset{ID: "a", ExpiresAt: "2026-08-20T12:00:00Z"}, now, 0); !strings.Contains(past, "expired") {
		t.Fatalf("a reset already gone should say so: %q", past)
	}
	if undated := bankedDetailRow(BankedReset{ID: "a"}, now, 0); !strings.Contains(undated, "expires unknown") {
		t.Fatalf("undated row=%q", undated)
	}
}

// The banked count fits in the quota row even with many resets.
func TestBankedDashboardLineStaysOneLine(t *testing.T) {
	oldColor := useColor
	useColor = false
	defer func() { useColor = oldColor }()

	now := time.Now()
	const offset = 3*time.Hour + 15*time.Minute + 30*time.Second
	resets := []BankedReset{{ID: "expired", ExpiresAt: now.Add(-time.Hour).Format(time.RFC3339)}}
	for i := 12; i > 0; i-- {
		resets = append(resets, BankedReset{
			ID:        fmt.Sprint(i),
			ExpiresAt: now.Add(time.Duration(i)*48*time.Hour + offset).Format(time.RFC3339),
		})
	}
	v := layoutTestView(t, 2, 0, termSize{cols: 130})
	v.dateLayout = "2006-01-02 15:04"
	v.results[0].BankedLoaded = true
	v.results[0].BankedResets = resets
	v.results[1].BankedLoaded = true
	v.results[1].BankedResets = resets[len(resets)-1:]
	frame, layout := renderDashboardFrame(v)
	lines := strings.Split(frame, "\n")
	line := lines[layout.headerRows[0]+2]
	expiry := now.Add(48*time.Hour + offset).Local()
	date := expiry.Format(v.dateLayout)
	if !strings.Contains(line, "12 left") || !strings.Contains(line, date+" · 2d 3h 15m") {
		t.Fatalf("expected the banked count, first future expiry, and countdown on the banked row: %q", line)
	}
	if got, want := cellIndex(lines[layout.headerRows[1]+2], date), cellIndex(line, date); got != want {
		t.Fatalf("the expiry dates should align across different counts:\n%s", frame)
	}
	v.size.cols = 70
	frame, layout = renderDashboardFrame(v)
	line = strings.Split(frame, "\n")[layout.headerRows[0]+2]
	if !strings.Contains(line, "12 left") || !strings.Contains(line, "2d 3h 15m") {
		t.Fatalf("expected the count and full countdown in a narrow terminal: %q", line)
	}
}

// cx status is the full record: the same axis line, then every date under it.
func TestBankedStatusLinesListEveryReset(t *testing.T) {
	oldColor := useColor
	useColor = false
	defer func() { useColor = oldColor }()

	now := time.Now()
	resets := []BankedReset{
		{ID: "a", ExpiresAt: now.Add(6 * 24 * time.Hour).Format(time.RFC3339)},
		{ID: "b", ExpiresAt: now.Add(13 * 24 * time.Hour).Format(time.RFC3339)},
		{ID: "c", ExpiresAt: now.Add(20 * 24 * time.Hour).Format(time.RFC3339)},
	}
	lines := bankedStatusLines(UsageResult{BankedLoaded: true, BankedResets: resets}, "  ")
	if len(lines) != 1+len(resets) {
		t.Fatalf("status should list every reset, got %d lines: %q", len(lines), lines)
	}
	// Each date lands on its own row, in the order the resets will be spent.
	for i, reset := range resets {
		at, _ := bankedExpiry(reset.ExpiresAt)
		want := at.Local().Format(localDateLayout(localeName()))
		if !strings.Contains(lines[i+1], want) {
			t.Fatalf("line %d = %q, want %q", i+1, lines[i+1], want)
		}
	}
}

// A pip's column is a date, so the same expiry has to land in the same cell on
// every account's line rather than being scaled to that account's own spread.
func TestBankedAxisIsAFixedThirtyDayScale(t *testing.T) {
	oldColor := useColor
	useColor = false
	defer func() { useColor = oldColor }()

	now := time.Now()
	at := func(d time.Duration) BankedReset {
		return BankedReset{ID: d.String(), ExpiresAt: now.Add(d).Format(time.RFC3339)}
	}
	day := 24 * time.Hour

	_, lone := bankedAxis([]BankedReset{at(15 * day)}, now, defaultBarCells)
	_, spread := bankedAxis([]BankedReset{at(15 * day), at(29 * day)}, now, defaultBarCells)
	if strings.IndexRune(lone, []rune(bankedPip)[0]) != strings.IndexRune(spread, []rune(bankedPip)[0]) {
		t.Fatalf("the 15-day pip moved when a later reset was added:\n%q\n%q", lone, spread)
	}

	_, near := bankedAxis([]BankedReset{at(time.Hour)}, now, defaultBarCells)
	if !strings.HasPrefix(near, bankedPip) {
		t.Fatalf("a reset about to go belongs in the first cell: %q", near)
	}
	_, far := bankedAxis([]BankedReset{at(29 * day)}, now, defaultBarCells)
	if !strings.HasSuffix(far, bankedPip) {
		t.Fatalf("a reset at the horizon belongs in the last cell: %q", far)
	}
	if n := strings.Count(far, bankedTick); n != 4 {
		t.Fatalf("want week ticks at day 7, 14, 21 and 28, got %d: %q", n, far)
	}
}

// Two resets in one cell are drawn filled, so the axis cannot be counted to a
// different total than the number printed beside it.
func TestBankedAxisMarksCrowdedCells(t *testing.T) {
	oldColor := useColor
	useColor = false
	defer func() { useColor = oldColor }()

	now := time.Now()
	resets := []BankedReset{
		{ID: "a", ExpiresAt: now.Add(25 * 24 * time.Hour).Format(time.RFC3339)},
		{ID: "b", ExpiresAt: now.Add(25*24*time.Hour + 2*time.Hour).Format(time.RFC3339)},
	}
	_, axis := bankedAxis(resets, now, defaultBarCells)
	if !strings.Contains(axis, bankedPipStack) {
		t.Fatalf("two resets in one cell should be drawn filled: %q", axis)
	}
	if strings.Contains(axis, bankedPip) {
		t.Fatalf("the crowded cell should not also render as a single pip: %q", axis)
	}
}

// Urgency reads off the pips, which is what lets the dashboard drop the dates.
func TestBankedPipCarriesUrgency(t *testing.T) {
	oldColor := useColor
	useColor = true
	defer func() { useColor = oldColor }()

	now := time.Now()
	urgent := []BankedReset{{ID: "a", ExpiresAt: now.Add(3 * time.Hour).Format(time.RFC3339)}}
	styled, _ := bankedAxis(urgent, now, defaultBarCells)
	if !strings.Contains(styled, red(bankedPip)) {
		t.Fatalf("a reset going within the day should be red: %q", styled)
	}
	soon := []BankedReset{{ID: "a", ExpiresAt: now.Add(3 * 24 * time.Hour).Format(time.RFC3339)}}
	styled, _ = bankedAxis(soon, now, defaultBarCells)
	if !strings.Contains(styled, yellow(bankedPip)) {
		t.Fatalf("a reset going within the week should be yellow: %q", styled)
	}
}

// The clock on screen keeps running between refetches, so the soonest reset can
// pass while later ones are still live. Calling the line expired then would
// contradict the count printed right beside it.
func TestBankedCountdownSkipsResetsAlreadyGone(t *testing.T) {
	// RFC3339 carries no sub-second part, so the reference has none either and
	// the round trip lands on exactly the durations below.
	now := time.Now().Truncate(time.Second)
	at := func(d time.Duration) BankedReset {
		return BankedReset{ID: d.String(), ExpiresAt: now.Add(d).Format(time.RFC3339)}
	}
	if got := bankedCountdown([]BankedReset{at(-2 * time.Hour), at(10 * 24 * time.Hour)}, now); got != "next in 10d" {
		t.Fatalf("countdown should name the next live reset, got %q", got)
	}
	if got := bankedCountdown([]BankedReset{at(-2 * time.Hour), at(-time.Minute)}, now); got != "expired" {
		t.Fatalf("with nothing left in the future the line should say so, got %q", got)
	}
	if got := bankedCountdown(nil, now); got != "" {
		t.Fatalf("no resets, no countdown: %q", got)
	}
}

// A reset the backend gave no expiry for never reaches the axis, so the count
// cell has to name it or the pips and the count beside them cannot be reconciled.
func TestBankedLineNamesUndatedResets(t *testing.T) {
	oldColor := useColor
	useColor = false
	defer func() { useColor = oldColor }()

	now := time.Now()
	resets := []BankedReset{
		{ID: "a", ExpiresAt: now.Add(9 * 24 * time.Hour).Format(time.RFC3339)},
		{ID: "b"},
	}
	line := bankedLine(resets, now, defaultBarCells)
	if !strings.Contains(line, "2 left · 1?") {
		t.Fatalf("line=%q", line)
	}
}

// A reset whose expiry has passed is gone: the dashboard's ticker keeps redrawing
// with a fresh clock between fetches, and the pips and count show the same resets.
func TestExpiredResetsLeaveTheWholeBankedLine(t *testing.T) {
	oldColor := useColor
	useColor = false
	defer func() { useColor = oldColor }()

	now := time.Now().Truncate(time.Second)
	at := func(d time.Duration) BankedReset {
		return BankedReset{ID: d.String(), ExpiresAt: now.Add(d).Format(time.RFC3339)}
	}
	r := UsageResult{BankedLoaded: true, BankedResets: []BankedReset{at(-2 * time.Hour), at(10 * 24 * time.Hour)}}

	if lines := bankedStatusLines(r, "  "); len(lines) != 2 || strings.Count(lines[0], bankedPip) != 1 {
		t.Fatalf("status should list the axis and the one live reset: %q", lines)
	}
	gone := UsageResult{BankedLoaded: true, BankedResets: []BankedReset{at(-2 * time.Hour)}}
	if lines := bankedStatusLines(gone, "  "); len(lines) != 0 {
		t.Fatalf("nothing left should render nothing in status: %q", lines)
	}
}
