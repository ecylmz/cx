package cx

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

var ansiPattern = regexp.MustCompile("\x1b\\[[0-9;?]*[a-zA-Z]")

func plain(s string) string { return ansiPattern.ReplaceAllString(s, "") }

func layoutTestView(t *testing.T, n int, sel int, size termSize) dashboardView {
	t.Helper()
	p := makeTestPaths(t)
	if err := saveState(p, State{CodexAccountID: "id0"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	accounts := make([]Account, n)
	results := make([]UsageResult, n)
	for i := range accounts {
		accounts[i] = Account{
			ID:           "id" + string(rune('0'+i)),
			Name:         "account" + string(rune('0'+i)),
			Subscription: codexPlus,
			Email:        fmt.Sprintf("user%d@example.com", i),
		}
		results[i] = UsageResult{
			Account: accounts[i],
			Usage:   WeeklyUsage{UsedPercent: 10, WindowMinutes: 10080, ResetsAt: now.Add(time.Hour).Unix(), FetchedAt: now, WindowStarted: true},
		}
	}
	v := newDashboardView(p, accounts, results, sel)
	v.size = size
	return v
}

// A width verb applied to an already colored string counts its escape bytes as
// characters, which used to shrink the name column by exactly the eight bytes
// of the bold sequence as soon as color was on.
func TestAccountHeaderColumnsAlignWhateverTheColorSetting(t *testing.T) {
	old := useColor
	defer func() { useColor = old }()

	st := State{CodexAccountID: "a"}
	accounts := []Account{
		{ID: "a", Name: "primary", Subscription: codexPlus, Email: "one@example.com"},
		{ID: "b", Subscription: agyPro, Name: "a-much-longer-account-name", Email: "two@example.com"},
		{ID: "c", Name: "noplan", Email: "three@example.com"},
	}
	var withColor, withoutColor []string
	for _, on := range []bool{false, true} {
		useColor = on
		for _, a := range accounts {
			for _, selected := range []bool{false, true} {
				styled := dashboardAccountHeader(st, a, selected)
				local, domain, _ := strings.Cut(a.Email, "@")
				if on && (!strings.Contains(styled, bold(local)) || !strings.Contains(styled, dim("@"+domain))) {
					t.Fatalf("email does not distinguish its local part and domain: %q", styled)
				}
				line := plain(styled)
				if strings.Contains(line, a.Name) {
					t.Fatalf("the row includes the account name: %q", line)
				}
				if on {
					withColor = append(withColor, line)
				} else {
					withoutColor = append(withoutColor, line)
				}
			}
		}
	}
	for i := range withColor {
		if withColor[i] != withoutColor[i] {
			t.Fatalf("color changed the layout:\n plain %q\n color %q", withoutColor[i], withColor[i])
		}
	}
	if got, want := cellIndex(withoutColor[4], "three@"), cellIndex(withoutColor[0], "one@"); got != want {
		t.Fatalf("email column moved: %d vs %d\n%q\n%q", got, want, withoutColor[0], withoutColor[4])
	}
	if got, want := cellIndex(withoutColor[2], "two@"), cellIndex(withoutColor[0], "one@"); got != want {
		t.Fatalf("email column moved for a long account name: %d vs %d\n%q\n%q", got, want, withoutColor[0], withoutColor[2])
	}
	// The cursor bar takes the place of the leading spaces, so selecting an
	// account must not shift the columns to its right.
	if got, want := cellIndex(withoutColor[1], "one@"), cellIndex(withoutColor[0], "one@"); got != want {
		t.Fatalf("the cursor bar moved the email column: %d vs %d\n%q\n%q", got, want, withoutColor[0], withoutColor[1])
	}
}

// cellIndex reports the display column a substring starts at, which is not its
// byte offset once a line carries a multi-byte glyph such as the cursor bar.
func cellIndex(line, sub string) int {
	i := strings.Index(line, sub)
	if i < 0 {
		return -1
	}
	return visibleCells(line[:i])
}

func TestMoveSelectionCoversEveryNavigationKey(t *testing.T) {
	const n = 12
	tests := []struct {
		from, want int
		key        string
	}{
		{0, 0, "up"},
		{0, 1, "down"},
		{5, 4, "k"},
		{5, 6, "j"},
		{7, 7 - pageJump, "pgup"},
		{0, 0, "pgup"},
		{0, pageJump, "pgdn"},
		{n - 1, n - 1, "pgdn"},
		{5, 0, "home"},
		{5, 0, "g"},
		{5, n - 1, "end"},
		{5, n - 1, "G"},
		// Keys the dashboard does not navigate with must leave the cursor alone
		// rather than being read as something else.
		{5, 5, "right"},
		{5, 5, "left"},
		{5, 5, ""},
		{5, 5, "x"},
	}
	for _, tt := range tests {
		if got := moveSelection(tt.from, n, tt.key); got != tt.want {
			t.Fatalf("moveSelection(%d, %q)=%d want %d", tt.from, tt.key, got, tt.want)
		}
	}
	if got := moveSelection(0, 0, "end"); got != 0 {
		t.Fatalf("empty list end=%d", got)
	}
}

func TestAccountIndexKeepsTheCursorOnTheSameAccount(t *testing.T) {
	accounts := []Account{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	if got := accountIndex(accounts, "c"); got != 2 {
		t.Fatalf("accountIndex=%d want 2", got)
	}
	if got := accountIndex(accounts, "gone"); got != 0 {
		t.Fatalf("removed account should fall back to the first, got %d", got)
	}
}

// A frame taller than the terminal scrolls the alternate screen, which makes the
// absolute rows the cursor update writes to point at the wrong lines.
func TestFrameKeepsTheSelectedAccountOnScreen(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	for _, sel := range []int{0, 3, 7} {
		v := layoutTestView(t, 8, sel, termSize{rows: 11, cols: 100})
		frame, layout := renderDashboardFrame(v)
		if !layout.fits {
			t.Fatalf("sel=%d: frame does not fit its own terminal:\n%s", sel, frame)
		}
		if lines := strings.Count(frame, "\n"); lines >= v.size.rows {
			t.Fatalf("sel=%d: frame is %d rows on a %d row terminal:\n%s", sel, lines, v.size.rows, frame)
		}
		if layout.headerRows[sel] <= 0 {
			t.Fatalf("sel=%d: selected account scrolled out of view: %v", sel, layout.headerRows)
		}
		if !strings.Contains(frame, "more") {
			t.Fatalf("sel=%d: a windowed list must say what it is hiding:\n%s", sel, frame)
		}
		if !strings.Contains(frame, "\n\n ↑/↓ select") {
			t.Fatalf("sel=%d: the shortcuts need a blank line above them:\n%s", sel, frame)
		}
		if got := strings.Count(frame, "5 hour"); got != 1 {
			t.Fatalf("sel=%d: the selected card needs one 5-hour field, got %d:\n%s", sel, got, frame)
		}
	}
}

func TestScrolledCardsKeepSubscriptionContextWhenItFits(t *testing.T) {
	v := layoutTestView(t, 8, 7, termSize{rows: 11, cols: 100})
	for i := 4; i < len(v.accounts); i++ {
		v.accounts[i].Subscription = agyPro
		v.results[i].Account = v.accounts[i]
	}
	frame, layout := renderDashboardFrame(v)
	if !layout.fits || layout.headerRows[0] >= 0 || layout.headerRows[v.sel] < 1 {
		t.Fatalf("the viewport should scroll to the selected account:\n%s", frame)
	}
	if strings.Count(frame, "5 hour") != 1 || !strings.Contains(plain(frame), "Antigravity") {
		t.Fatalf("the visible card should keep its subscription and quota labels:\n%s", frame)
	}
}

func TestFrameFitsTheTerminalWidth(t *testing.T) {
	old := useColor
	defer func() { useColor = old }()
	for _, on := range []bool{false, true} {
		useColor = on
		for _, cols := range []int{40, 60, 100} {
			v := layoutTestView(t, 3, 0, termSize{rows: 40, cols: cols})
			frame, _ := renderDashboardFrame(v)
			for _, line := range strings.Split(frame, "\n") {
				if w := len([]rune(plain(line))); w > cols {
					t.Fatalf("color=%v cols=%d: line is %d cells: %q", on, cols, w, plain(line))
				}
			}
		}
	}
}

// The cheap two-row cursor update is only correct while the frame sits still.
func TestSelectionUpdateRefusesRowsItCannotTrust(t *testing.T) {
	v := layoutTestView(t, 3, 0, termSize{rows: 40, cols: 100})
	_, fitting := renderDashboardFrame(v)
	if selectionUpdateString(v, 0, 1, fitting) == "" {
		t.Fatal("a fitting frame should update in place")
	}
	if got := selectionUpdateString(v, 0, 1, dashboardLayout{headerRows: []int{3, 9, 15}}); got != "" {
		t.Fatalf("a scrolled frame must be redrawn in full, got %q", got)
	}
	scrolledOut := dashboardLayout{headerRows: []int{-1, 9, 15}, fits: true}
	if got := selectionUpdateString(v, 0, 1, scrolledOut); got != "" {
		t.Fatalf("an off-screen account has no row to update, got %q", got)
	}
}

func TestApplyKeyDefersActionsUntilTheRefreshIsDone(t *testing.T) {
	v := layoutTestView(t, 3, 0, termSize{rows: 40, cols: 100})
	captureStdout(t, func() {
		// While results are still streaming, only navigation and quit apply:
		// switching and refreshing would act on half-fetched data.
		for _, key := range []string{"enter", "r"} {
			if action, _ := applyKey(&v, key, dashboardLayout{}, true); action != "" {
				t.Fatalf("key %q acted mid-refresh: %q", key, action)
			}
		}
		if action, _ := applyKey(&v, "down", dashboardLayout{}, true); action != "" || v.sel != 1 {
			t.Fatalf("navigation must work mid-refresh: action=%q sel=%d", action, v.sel)
		}
		if action, _ := applyKey(&v, "ctrl-c", dashboardLayout{}, true); action != "quit" {
			t.Fatalf("Ctrl+C mid-refresh=%q", action)
		}
		for _, key := range []string{"enter", "r", "q"} {
			want := map[string]string{"enter": "switch", "r": "refresh", "q": "quit"}[key]
			if action, _ := applyKey(&v, key, dashboardLayout{}, false); action != want {
				t.Fatalf("key %q=%q want %q", key, action, want)
			}
		}
	})
}

func TestHelpScreenOpensAndAnyKeyCloses(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	v := layoutTestView(t, 2, 0, termSize{rows: 40, cols: 100})
	out := captureStdout(t, func() {
		if action, _ := applyKey(&v, "?", dashboardLayout{}, false); action != "" || v.overlay != overlayKeys {
			t.Fatalf("? should open help: action=%q overlay=%v", action, v.overlay)
		}
	})
	for _, want := range []string{"cx", "keys", "PgUp", "Ctrl+C", "press any key"} {
		if !strings.Contains(out, want) {
			t.Fatalf("help screen missing %q:\n%s", want, out)
		}
	}
	captureStdout(t, func() {
		// Every key leaves help, including one that would otherwise quit.
		if action, _ := applyKey(&v, "q", dashboardLayout{}, false); action != "" || v.overlay != overlayNone {
			t.Fatalf("any key should close help: action=%q overlay=%v", action, v.overlay)
		}
	})
}

func TestBankedScreenListsAccountsAndCloses(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	now := time.Now()
	v := layoutTestView(t, 3, 1, termSize{rows: 40, cols: 100})
	v.results[0].BankedLoaded = true
	v.results[0].BankedResets = []BankedReset{
		{ID: "a", ExpiresAt: now.Add(2 * time.Hour).Format(time.RFC3339)},
		{ID: "b", ExpiresAt: now.Add(20 * 24 * time.Hour).Format(time.RFC3339)},
	}
	v.results[1].BankedLoaded = true
	v.results[2].BankedLoaded = true
	v.results[2].BankedErr = "401 unauthorized"

	out := captureStdout(t, func() {
		if action, _ := applyKey(&v, "b", dashboardLayout{}, false); action != "" || v.overlay != overlayBanked {
			t.Fatalf("b should open the banked screen: action=%q overlay=%v", action, v.overlay)
		}
	})
	// Every account is listed, whether it has resets, none, or a failed read.
	for _, want := range []string{"banked resets", "user0@example.com", "2 left", "user1@example.com", "none", "user2@example.com", "unavailable", "enter review"} {
		if !strings.Contains(out, want) {
			t.Fatalf("banked screen missing %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, bankedPip); n != 2 {
		t.Fatalf("want one row per reset, got %d pips:\n%s", n, out)
	}

	captureStdout(t, func() {
		if action, _ := applyKey(&v, "q", dashboardLayout{}, false); action != "" || v.overlay != overlayNone {
			t.Fatalf("q should close the banked screen: action=%q overlay=%v", action, v.overlay)
		}
	})
}

func TestCardsShowDatesAndHighlightTheNextResetInEachWindow(t *testing.T) {
	old := useColor
	useColor = true
	defer func() { useColor = old }()

	v := layoutTestView(t, 5, 0, termSize{rows: 40, cols: 150})
	v.dateLayout = "2006-01-02 15:04"
	now := time.Now()
	const day = 24 * time.Hour
	for i, at := range []struct{ fiveHour, weekly time.Duration }{
		{2*time.Hour + 30*time.Minute, 4 * day},
		{40*time.Minute + 30*time.Second, 3 * day},
		{40*time.Minute + 30*time.Second, 2*day + 4*time.Hour + 3*time.Minute + 30*time.Second},
		{-time.Minute, -time.Minute},
		{20 * time.Minute, time.Hour},
	} {
		v.results[i].FiveHour = &WeeklyUsage{WindowMinutes: 300, WindowStarted: true, ResetsAt: now.Add(at.fiveHour).Unix()}
		v.results[i].Usage.ResetsAt = now.Add(at.weekly).Unix()
	}
	v.results[4].Err = "offline"
	v.results[0].BankedLoaded = true
	v.results[0].BankedResets = []BankedReset{{ExpiresAt: now.Add(9 * day).Format(time.RFC3339)}}

	frame, layout := renderDashboardFrame(v)
	rows := strings.Split(frame, "\n")
	for i, wanted := range [][2]string{{}, {"40m"}, {"40m", "2d 4h 3m"}, {}, {}} {
		for offset, want := range wanted {
			row := rows[layout.headerRows[i]+offset]
			if want == "" {
				if strings.Contains(row, "\x1b[33m") {
					t.Fatalf("account %d has an unexpected reset highlight: %q", i, row)
				}
			} else if !strings.Contains(row, yellow(want)) {
				t.Fatalf("account %d missing highlighted %q: %q", i, want, row)
			}
		}
	}
	for offset, sample := range []struct {
		at        int64
		countdown string
	}{{v.results[2].FiveHour.ResetsAt, "40m"}, {v.results[2].Usage.ResetsAt, "2d 4h 3m"}} {
		date := time.Unix(sample.at, 0).Local().Format(v.dateLayout)
		if !strings.Contains(plain(rows[layout.headerRows[2]+offset]), date+" · "+sample.countdown) {
			t.Fatalf("the date and countdown must appear together:\n%s", frame)
		}
	}
	if update := selectionUpdateString(v, 0, 2, layout); !strings.Contains(update, yellow("2d 4h 3m")) {
		t.Fatalf("repainting the selection lost the highlight: %q", update)
	}
	date := time.Unix(v.results[2].Usage.ResetsAt, 0).Local().Format("01-02 15:04")
	for _, sample := range []struct {
		cols int
		want string
	}{{48, date + " 2d 4h 3m"}, {34, "2d 4h 3m"}} {
		v.size.cols = sample.cols
		frame, layout = renderDashboardFrame(v)
		row := plain(strings.Split(frame, "\n")[layout.headerRows[2]+1])
		if !strings.Contains(row, sample.want) || visibleCells(row) > v.size.cols {
			t.Fatalf("%d columns: the countdown must fit without losing units: %q", sample.cols, row)
		}
	}
}

func TestCardsSeparateAccountsAndFitShortTerminals(t *testing.T) {
	v := layoutTestView(t, 2, 0, termSize{rows: 18, cols: 85})
	frame, layout := renderDashboardFrame(v)
	rows := strings.Split(plain(frame), "\n")
	first, second := layout.headerRows[0], layout.headerRows[1]
	if first < 1 || second != first+4 || rows[second-2] != "" {
		t.Fatalf("cards should have one empty row between accounts:\n%s", frame)
	}
	v.size.rows = 8
	v.sel = 1
	short, shortLayout := renderDashboardFrame(v)
	if strings.Count(short, "\n") >= v.size.rows || shortLayout.headerRows[v.sel] < 1 || !strings.Contains(short, "q quit") {
		t.Fatalf("cards on a short screen must keep the cursor and footer:\n%s", short)
	}
	if !strings.Contains(plain(short), "↑ 1 more\n ▌  "+v.accounts[1].Email) {
		t.Fatalf("the first visible card should start just after the scroll hint:\n%s", short)
	}
}

func TestCardsScrollToAllExpandedModelsOnShortTerminals(t *testing.T) {
	for _, height := range []int{8, 12} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			v := layoutTestView(t, 2, 0, termSize{rows: height, cols: 100})
			for i := range v.accounts {
				v.accounts[i].Subscription = agyPro
				v.results[i].Account = v.accounts[i]
			}
			weekly := v.results[0].Usage
			first, last := weekly, weekly
			first.UsedPercent, last.UsedPercent = 52, 39
			v.results[0].QuotaGroups = []quotaGroup{
				{Name: "Gemini Models", Weekly: weekly},
				{Name: "Claude and GPT models", Weekly: first},
				{Name: "Gemini 4 Argon", Weekly: last},
			}
			_, layout := renderDashboardFrame(v)
			press := func(key string) string {
				t.Helper()
				out := plain(captureStdout(t, func() {
					_, layout = applyKey(&v, key, layout, false)
				}))
				if out != "" && (!strings.Contains(out, "▌  "+v.accounts[0].Email) || strings.Count(out, "\n") >= height) {
					t.Fatalf("the selected card should stay in bounds while scrolling:\n%s", out)
				}
				return out
			}
			out := press("m")
			if strings.Contains(out, "61%") {
				t.Fatalf("the last quota should initially be below the fold:\n%s", out)
			}
			var visited strings.Builder
			for it := 0; it < 8 && !strings.Contains(out, "61%"); it++ {
				visited.WriteString(out)
				out = press("down")
			}
			visited.WriteString(out)
			for _, want := range []string{"Claude and GPT models", "48%", "Gemini 4 Argon", "61%"} {
				if !strings.Contains(visited.String(), want) {
					t.Fatalf("scrolling did not reveal %q:\n%s", want, visited.String())
				}
			}
			if out := press("up"); !strings.Contains(out, "Gemini 4 Argon") {
				t.Fatalf("up should scroll back within the card:\n%s", out)
			}
			press("down")
			out = plain(captureStdout(t, func() { applyKey(&v, "down", layout, false) }))
			if !strings.Contains(out, "▌  "+v.accounts[1].Email) {
				t.Fatalf("down should select the next account at the end of the card:\n%s", out)
			}
		})
	}
}

func TestCardsAlignBankedResetsWithQuotaWindows(t *testing.T) {
	old := useColor
	useColor = true
	defer func() { useColor = old }()

	v := layoutTestView(t, 1, 0, termSize{rows: 20})
	v.dateLayout = "2006-01-02 15:04"
	now := time.Now()
	v.results[0].FiveHour = &WeeklyUsage{
		UsedPercent: 20, WindowMinutes: 300, WindowStarted: true, ResetsAt: now.Add(time.Hour).Unix(),
	}
	expiry := now.Add(26*time.Hour + 3*time.Minute + 30*time.Second)
	v.results[0].BankedLoaded = true
	v.results[0].BankedResets = []BankedReset{
		{ExpiresAt: now.Add(14 * 24 * time.Hour).Format(time.RFC3339)},
		{ExpiresAt: expiry.Format(time.RFC3339)},
		{ExpiresAt: now.Add(-time.Hour).Format(time.RFC3339)},
	}

	for _, sample := range []struct {
		cols      int
		layout    string
		separator string
	}{{120, v.dateLayout, " · "}, {48, "01-02 15:04", " "}} {
		v.size.cols = sample.cols
		frame, layout := renderDashboardFrame(v)
		rows := strings.Split(plain(frame), "\n")
		at := layout.headerRows[0]
		fiveHour, weekly, banked := rows[at], rows[at+1], rows[at+2]
		col := cellIndex(banked, "2 left")
		if col < 0 || cellIndex(fiveHour, "80%") != col || cellIndex(weekly, "90%") != col {
			t.Fatalf("%d columns: banked count must align with the percentages:\n%s", sample.cols, frame)
		}
		mark := cellIndex(banked, "↻")
		if mark < 0 || cellIndex(fiveHour, "↻") != mark || cellIndex(weekly, "↻") != mark {
			t.Fatalf("%d columns: reset markers must align:\n%s", sample.cols, frame)
		}
		want := "↻  " + expiry.Local().Format(sample.layout) + sample.separator + "1d 2h 3m"
		if !strings.Contains(banked, want) || visibleCells(banked) > sample.cols {
			t.Fatalf("%d columns: banked row must show %q: %q", sample.cols, want, banked)
		}
		if sample.cols == 120 {
			if strings.Count(banked, bankedPip) != 2 || !strings.Contains(banked, bankedTick) ||
				cellIndex(banked, bankedPip) != cellIndex(fiveHour, "█") {
				t.Fatalf("the banked axis must occupy the meter column and show both live expiries:\n%s", frame)
			}
			if !strings.Contains(strings.Split(frame, "\n")[at+2], yellow(bankedPip)) {
				t.Fatalf("the banked axis must retain the near-expiry color:\n%s", frame)
			}
		}
	}
}

func TestCardsSubscriptionHeadingsStayPutOnTab(t *testing.T) {
	old := useColor
	defer func() { useColor = old }()

	v := layoutTestView(t, 2, 0, termSize{rows: 25, cols: 90})
	v.accounts[0].Subscription = agyPro
	v.results[0].Account = v.accounts[0]
	brackets := strings.NewReplacer("[", " ", "]", " ")
	headings := func(frame string) []string {
		var rows []string
		for _, row := range strings.Split(plain(frame), "\n") {
			if strings.HasPrefix(row, " ▾ ") {
				rows = append(rows, brackets.Replace(row))
			}
		}
		return rows
	}
	for _, color := range []bool{true, false} {
		useColor = color
		v.sel = 0
		before, layout := renderDashboardFrame(v)
		after := captureStdout(t, func() {
			applyKey(&v, "tab", layout, false)
		})
		if v.sel != 1 {
			t.Fatal("Tab did not focus the second subscription")
		}
		from, to := headings(before), headings(after)
		if len(from) != 2 || len(to) != 2 || from[0] != to[0] || from[1] != to[1] {
			t.Fatalf("color=%v: subscription headings moved from %q to %q", color, from, to)
		}
	}
}

func TestCardsCursorSpansTheSelectedAccountBlock(t *testing.T) {
	old := useColor
	useColor = true
	defer func() { useColor = old }()

	v := layoutTestView(t, 2, 0, termSize{rows: 26, cols: 100})
	v.results[0].BankedLoaded = true
	v.accounts[1].Subscription = agyPro
	v.results[1].Account = v.accounts[1]
	v.results[1].QuotaGroups = []quotaGroup{
		{Name: "Gemini Models", Weekly: v.results[1].Usage},
		{Name: "Claude and GPT models", Weekly: v.results[1].Usage},
	}
	v.expandedModels = map[string]bool{v.accounts[1].ID: true}
	fields := [][]string{
		{"5 hour", "weekly", "banked"},
		{"5 hour", "weekly", "Claude and GPT models", "5 hour", "weekly"},
	}

	for selected := range v.accounts {
		v.sel = selected
		frame, layout := renderDashboardFrame(v)
		rows := strings.Split(frame, "\n")
		for account, labels := range fields {
			start := layout.headerRows[account] - 1
			if start < 0 || start+len(labels) >= len(rows) {
				t.Fatalf("account %d is missing from the frame:\n%s", account, frame)
			}
			want := -1
			if account == selected {
				want = 3 // the same column as the account's selection gutter
			}
			for _, line := range rows[start : start+len(labels)+1] {
				if got := cellIndex(line, cyan("▌")); got != want {
					t.Fatalf("sel=%d, account=%d: cursor column %d, want %d: %q", selected, account, got, want, line)
				}
			}
			for offset, label := range labels {
				if line := rows[start+offset+1]; cellIndex(line, label) != 8 {
					t.Fatalf("sel=%d: card field %q moved: %q", selected, label, line)
				}
			}
		}
	}
}

func TestCardsMarkAccountsWithAResetDueWithin24Hours(t *testing.T) {
	old := useColor
	useColor = true
	defer func() { useColor = old }()

	v := layoutTestView(t, 7, 1, termSize{rows: 55, cols: 120})
	now := time.Now()
	bankedAt := func(after time.Duration) BankedReset {
		return BankedReset{ExpiresAt: now.Add(after).Format(time.RFC3339)}
	}
	for i := range v.results {
		v.results[i].Usage.ResetsAt = now.Add(25 * time.Hour).Unix()
		v.results[i].FiveHour = &WeeklyUsage{WindowMinutes: 300, WindowStarted: true, ResetsAt: now.Add(time.Hour).Unix()}
	}
	v.results[0].Usage.ResetsAt = now.Add(23 * time.Hour).Unix()
	v.results[1].BankedLoaded = true
	v.results[1].BankedResets = []BankedReset{bankedAt(2 * time.Hour)}
	v.results[2].Usage.ResetsAt = now.Add(3 * time.Hour).Unix()
	v.results[2].BankedLoaded = true
	v.results[2].BankedResets = []BankedReset{bankedAt(7 * time.Hour)}
	v.results[3].BankedLoaded = true
	v.results[3].BankedResets = []BankedReset{bankedAt(25 * time.Hour)}
	v.results[4].Usage.ResetsAt = now.Add(-time.Hour).Unix()
	v.results[4].BankedLoaded = true
	v.results[4].BankedResets = []BankedReset{bankedAt(-time.Hour), {}}
	v.results[5].Usage.ResetsAt = now.Add(3 * time.Hour).Unix()
	v.results[5].Err = "offline"
	v.results[5].BankedLoaded = true
	v.results[5].BankedErr = "offline"
	v.results[5].BankedResets = []BankedReset{bankedAt(2 * time.Hour)}
	v.accounts[6].Subscription = agyPro
	v.results[6].Account = v.accounts[6]
	v.results[6].QuotaGroups = []quotaGroup{{Name: "Gemini Models", Weekly: v.results[0].Usage}}

	frame, layout := renderDashboardFrame(v)
	rows := strings.Split(frame, "\n")
	for i, want := range []int{1, 1, 1, 0, 0, 0, 1} {
		row := rows[layout.headerRows[i]-1]
		if got := strings.Count(row, yellow("◷")); got != want {
			t.Fatalf("account %d: got %d reset marks, want %d: %q", i, got, want, row)
		}
	}

	v.size.cols = 42
	v.accounts[1].Email = strings.Repeat("abcd", 20) + "@example.com"
	v.results[1].Account = v.accounts[1]
	frame, layout = renderDashboardFrame(v)
	row := strings.Split(frame, "\n")[layout.headerRows[1]-1]
	if !strings.HasSuffix(plain(row), "…  ◷") || visibleCells(row) > v.size.cols {
		t.Fatalf("a long account label displaced the marker: %q", row)
	}
}

// The banked screen does not scroll, so a listing too tall for the terminal has
// to be cut deliberately — and the note has to count resets, not rendered lines.
// With no banked resets anywhere, b would open a screen listing nothing, so the
// key is inert and neither the footer nor the help screen mentions it.
func TestBankedKeyIsInertWithoutAnyBankedResets(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	v := layoutTestView(t, 3, 0, termSize{rows: 40, cols: 100})
	for i := range v.results {
		v.results[i].BankedLoaded = true // Fetched, and there is nothing to show.
	}
	captureStdout(t, func() {
		if action, _ := applyKey(&v, "b", dashboardLayout{}, false); action != "" || v.overlay != overlayNone {
			t.Fatalf("b should do nothing: action=%q overlay=%v", action, v.overlay)
		}
	})
	frame, _ := renderDashboardFrame(v)
	if strings.Contains(frame, "b banked") {
		t.Fatalf("the footer should not offer a key that does nothing:\n%s", frame)
	}
	if help := renderHelpScreen(v.size, bankedUIActive(v.results), false, false); strings.Contains(help, "banked reset dates") {
		t.Fatalf("the help screen should not list it either:\n%s", help)
	}

	// One reset on one account is enough to bring the whole thing back.
	v.results[2].BankedResets = []BankedReset{
		{ID: "a", ExpiresAt: time.Now().Add(9 * 24 * time.Hour).Format(time.RFC3339)},
	}
	captureStdout(t, func() {
		if action, _ := applyKey(&v, "b", dashboardLayout{}, false); action != "" || v.overlay != overlayBanked {
			t.Fatalf("b should open: action=%q overlay=%v", action, v.overlay)
		}
	})
	v.overlay = overlayNone
	if frame, _ = renderDashboardFrame(v); !strings.Contains(frame, "b banked") {
		t.Fatalf("the footer should offer the key again:\n%s", frame)
	}
}

func TestBankedResetReviewUsesTheSelectedCreditOnlyAfterConfirmation(t *testing.T) {
	v := layoutTestView(t, 3, 1, termSize{rows: 10, cols: 100})
	now := time.Now()
	for i := range v.results {
		v.results[i].BankedLoaded = true
		v.results[i].BankedResets = []BankedReset{
			{ID: fmt.Sprintf("first-%d", i), ExpiresAt: now.Add(time.Hour).Format(time.RFC3339), Title: "First reset"},
			{ID: fmt.Sprintf("second-%d", i), ExpiresAt: now.Add(2 * time.Hour).Format(time.RFC3339), Title: "Second reset"},
		}
	}
	var layout dashboardLayout
	press := func(key string, refreshing bool) (action, out string) {
		t.Helper()
		out = captureStdout(t, func() { action, layout = applyKey(&v, key, layout, refreshing) })
		return action, plain(out)
	}
	if action, view := press("b", false); action != "" || !strings.Contains(view, "3/6") {
		t.Fatalf("open at the selected account: %q, %q", action, view)
	}
	if action, _ := press("y", false); action != "" {
		t.Fatalf("using a reset requires review, got %q", action)
	}
	if action, view := press("G", false); action != "" || !strings.Contains(view, "6/6") {
		t.Fatalf("scroll to the last reset: %q, %q", action, view)
	}
	if action, _ := press("enter", true); action != "" || v.overlay != overlayBanked {
		t.Fatal("the banked screen must wait for the current refresh")
	}
	if action, review := press("enter", false); action != "" || !strings.Contains(review, v.accounts[2].Email) || !strings.Contains(review, "Second reset") || !strings.Contains(review, "y use this reset") {
		t.Fatalf("review must identify the account and credit: %q, %q", action, review)
	}
	if action, _ := press("esc", false); action != "" || v.overlay != overlayBanked {
		t.Fatal("escape must return to the banked list")
	}
	press("enter", false)
	if action, _ := press("enter", false); action != "" {
		t.Fatalf("Enter must only open the review, got %q", action)
	}
	if action, _ := press("y", false); action != "redeem reset" || v.redeem.account.ID != v.accounts[2].ID || v.redeem.reset.ID != "second-2" {
		t.Fatalf("use the reviewed reset exactly: %q, %+v", action, v.redeem)
	}
}

func TestBankedResetConfirmationRequiresVisibleDetails(t *testing.T) {
	for _, size := range []termSize{{rows: 5, cols: 100}, {rows: 6, cols: 27}, {rows: 6, cols: 100}} {
		t.Run(fmt.Sprintf("%dx%d", size.cols, size.rows), func(t *testing.T) {
			v := layoutTestView(t, 1, 0, size)
			expiry := time.Now().Add(2 * time.Hour)
			const title = "Full quota reset"
			v.results[0].BankedLoaded = true
			v.results[0].BankedResets = []BankedReset{{ID: "credit", Title: title, ExpiresAt: expiry.Format(time.RFC3339)}}
			var layout dashboardLayout
			out := captureStdout(t, func() {
				_, layout = applyKey(&v, "b", layout, false)
				_, layout = applyKey(&v, "enter", layout, false)
			})
			if v.overlay != overlayRedeemReset {
				t.Fatalf("Enter should open the review:\n%s", out)
			}
			want := ""
			if size.rows == 6 && size.cols == 100 {
				want = "redeem reset"
				for _, detail := range []string{v.accounts[0].Email, title, expiry.Local().Format(localDateLayout(localeName())), "y use this reset"} {
					if !strings.Contains(plain(out), detail) {
						t.Errorf("compact review is missing %q:\n%s", detail, out)
					}
				}
			} else if strings.Contains(plain(out), "y use this reset") {
				t.Errorf("review should hide the confirmation key if any detail is cut:\n%s", out)
			}
			if action, _ := applyKey(&v, "y", layout, false); action != want {
				t.Fatalf("confirmation action = %q, want %q", action, want)
			}
		})
	}
}

// The help screen does not scroll either, and it grows every time a key is
// added, so it has to be cut to the terminal the same way.
func TestHelpScreenCutsToFit(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	full := renderHelpScreen(termSize{rows: 40, cols: 100}, true, false, false)
	if !strings.Contains(full, "b ") || !strings.Contains(full, "q  ·  Esc") {
		t.Fatalf("a tall terminal should list every key:\n%s", full)
	}

	for _, rows := range []int{13, 8, 4} {
		size := termSize{rows: rows, cols: 100}
		screen := renderHelpScreen(size, true, false, false)
		if got := strings.Count(screen, "\n"); got > size.rows-1 {
			t.Fatalf("help screen is %d rows on a %d-row terminal:\n%s", got, size.rows, screen)
		}
		if !strings.Contains(screen, "more keys") {
			t.Fatalf("a cut help screen owes the count of what it dropped:\n%s", screen)
		}
		if !strings.Contains(screen, "cx") || !strings.Contains(screen, "press any key") {
			t.Fatalf("the frame should survive the cut:\n%s", screen)
		}
	}
}

// fitCells trims the tail of the footer, which is where the key that gets you
// out lives, so a narrow terminal has to give up hints deliberately instead.
func TestFooterGivesUpHintsRatherThanTheQuitKey(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	v := layoutTestView(t, 2, 0, termSize{rows: 40, cols: 100})
	v.results[0].BankedLoaded = true
	v.results[0].BankedResets = []BankedReset{
		{ID: "a", ExpiresAt: time.Now().Add(9 * 24 * time.Hour).Format(time.RFC3339)},
	}

	for _, cols := range []int{100, 74, 73, 64, 50, 30, 20} {
		line := dashboardKeys(v.results, cols, false)
		if got := visibleCells(line); cols >= 20 && got > cols {
			t.Fatalf("cols=%d: footer is %d cells and would be cut: %q", cols, got, line)
		}
		if !strings.Contains(line, "q quit") || !strings.Contains(line, "? keys") {
			t.Fatalf("cols=%d: the way out and the full key list must survive: %q", cols, line)
		}
	}
	// The niche screen is the first hint given up, not the last.
	if wide, tight := dashboardKeys(v.results, 100, false), dashboardKeys(v.results, 73, false); !strings.Contains(wide, "b banked") || strings.Contains(tight, "b banked") {
		t.Fatalf("wide=%q tight=%q", wide, tight)
	}
}

// Both overlays keep the row of headroom they document, however short the
// terminal — the frame's last newline would otherwise scroll the screen.
func TestOverlaysKeepTheirHeadroomOnAShortTerminal(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	now := time.Now()
	v := layoutTestView(t, 3, 0, termSize{cols: 100})
	for i := range v.results {
		v.results[i].BankedLoaded = true
		v.results[i].BankedResets = []BankedReset{
			{ID: "x", ExpiresAt: now.Add(5 * 24 * time.Hour).Format(time.RFC3339)},
		}
	}
	for _, rows := range []int{3, 4, 5, 6, 8, 13, 40} {
		v.size = termSize{rows: rows, cols: 100}
		banked, _ := renderBankedScreen(v)
		for name, screen := range map[string]string{
			"keys":   renderHelpScreen(v.size, true, false, false),
			"banked": banked,
		} {
			if got := strings.Count(screen, "\n"); got > rows-1 {
				t.Fatalf("%s screen is %d rows on a %d-row terminal:\n%s", name, got, rows, screen)
			}
		}
	}
}

func TestTitleNamesTheActiveAccountAndTheDataAge(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	v := layoutTestView(t, 2, 0, termSize{rows: 40, cols: 100})
	if got := dashboardTitle(v); !strings.Contains(got, "user0@example.com") {
		t.Fatalf("title should show the active email: %q", got)
	}
	v.refreshedAt = time.Now().Add(-90 * time.Second)
	if got := dashboardTitle(v); !strings.Contains(got, "updated 1m ago") {
		t.Fatalf("title should date the numbers: %q", got)
	}
	v.state = State{}
	if got := dashboardTitle(v); !strings.Contains(got, "no active account") {
		t.Fatalf("title with no active account: %q", got)
	}
}

// The footer row stays present when it is empty, so the frame does not lose a
// line and jump the moment a refresh finishes.
func TestFrameHeightIsStableAcrossTheEndOfARefresh(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	v := layoutTestView(t, 2, 0, termSize{rows: 40, cols: 100})
	v.footer = refreshFooter(1, 2)
	during, _ := renderDashboardFrame(v)
	v.footer = ""
	after, _ := renderDashboardFrame(v)
	if a, b := strings.Count(during, "\n"), strings.Count(after, "\n"); a != b {
		t.Fatalf("frame height changed from %d to %d rows when the refresh ended", a, b)
	}
}

// A key typed while the dashboard is busy must survive until the dashboard asks
// for it, and the bytes of one keypress must not be split across two reads.
func TestKeyStreamDeliversKeysTypedWhileBusy(t *testing.T) {
	withPipeStdin(t, "j\x1b[Bq", func() {
		keys := newKeyStream()
		for _, want := range []string{"j", "down", "q"} {
			ev := <-keys.ch
			if ev.err != nil || ev.key != want {
				t.Fatalf("key=%q err=%v want %q", ev.key, ev.err, want)
			}
		}
	})
}

// Switching rewrites the auth.json symlink and refreshing costs a full round of
// network reads, so keys typed ahead of an action are dropped, not replayed.
func TestKeyStreamDrainsTypeAhead(t *testing.T) {
	withPipeStdin(t, "jjjjjjjj", func() {
		keys := newKeyStream()
		if ev := <-keys.ch; ev.key != "j" {
			t.Fatalf("first key=%q", ev.key)
		}
		// Let the reader pull the rest off the terminal before draining.
		deadline := time.Now().Add(2 * time.Second)
		for len(keys.ch) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		keys.drain()
		select {
		case ev := <-keys.ch:
			t.Fatalf("type-ahead survived the drain: %q", ev.key)
		case <-time.After(50 * time.Millisecond):
		}
	})
}

// A wait that gives up on the byte after Esc must not eat the next keypress.
func TestBareEscKeepsTheKeyThatFollowsIt(t *testing.T) {
	r, w, err := osPipeForTest()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = r
	defer func() {
		os.Stdin = old
		_ = w.Close()
		_ = r.Close()
	}()

	if _, err := w.Write([]byte{27}); err != nil {
		t.Fatal(err)
	}
	keys := keyBytes()
	if key, err := readKeyFrom(keys); err != nil || key != "esc" {
		t.Fatalf("readKey=%q err=%v want esc", key, err)
	}
	if _, err := w.WriteString("q"); err != nil {
		t.Fatal(err)
	}
	if key, err := readKeyFrom(keys); err != nil || key != "q" {
		t.Fatalf("the keypress after a bare Esc was swallowed: %q err=%v", key, err)
	}
}

func osPipeForTest() (*os.File, *os.File, error) { return os.Pipe() }

func TestDashboardAlignsSelectedAndUnselectedQuotaRows(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	v := layoutTestView(t, 2, 1, termSize{rows: 40})
	for _, cols := range []int{40, 120} {
		v.size.cols = cols
		frame, layout := renderDashboardFrame(v)
		rows := strings.Split(frame, "\n")
		valueColumn := cellIndex(rows[layout.headerRows[0]+1], "90%")
		for _, row := range layout.headerRows {
			line := rows[row+1]
			if got := cellIndex(line, "90%"); got < 0 || got != valueColumn || cellIndex(line, "weekly") != 8 {
				t.Fatalf("%d cells: quota fields should align:\n%s", cols, frame)
			}
		}
		if !strings.HasPrefix(rows[layout.headerRows[v.sel]-1], " ▌") {
			t.Fatalf("missing selection cursor:\n%s", frame)
		}
	}
}

func TestCardsUseAccountNamesWhenEmailIsMissing(t *testing.T) {
	v := layoutTestView(t, 2, 0, termSize{rows: 40, cols: 100})
	v.accounts[0].Email = ""
	v.accounts[1].Email = ""
	v.accounts[1].Name = "long-managed-account-name"
	for i, a := range v.accounts {
		v.results[i].Account = a
	}
	frame, layout := renderDashboardFrame(v)
	rows := strings.Split(plain(frame), "\n")
	for i, a := range v.accounts {
		line := rows[layout.headerRows[i]-1]
		if !strings.Contains(line, a.Name) {
			t.Fatalf("card header missing the account name:\n%s", frame)
		}
	}
}

func TestDashboardShowsTheOtherActiveAccountWithADot(t *testing.T) {
	old := useColor
	useColor = false
	defer func() { useColor = old }()

	v := layoutTestView(t, 2, 0, termSize{rows: 40, cols: 120})
	v.results[0].Primed = true
	v.accounts[1].Subscription = agyPro
	v.state.setActiveAccount(v.accounts[1])
	v.results[1].Account = v.accounts[1]
	v.results[1].QuotaGroups = []quotaGroup{
		{Name: "Gemini Models", Weekly: v.results[1].Usage},
		{Name: "Claude and GPT models", Weekly: v.results[1].Usage},
	}
	for i, a := range v.accounts {
		v.sel = i
		frame, layout := renderDashboardFrame(v)
		rows := strings.Split(frame, "\n")
		if got := rows[layout.headerRows[i]-1]; !strings.Contains(got, "▌  "+a.Email) {
			t.Fatalf("the selected account header should carry the cursor:\n%s", frame)
		}
		if got := rows[layout.headerRows[1-i]-1]; !strings.Contains(got, "● "+v.accounts[1-i].Email) {
			t.Fatalf("the other active account should carry a green dot:\n%s", frame)
		}
	}
}

// Switching rewrites the auth.json symlink and reorders the most-recently-used
// list. No account's quota changes, so the numbers already on screen are carried
// over instead of being fetched again.
func TestSwitchCarriesTheQuotaNumbersInsteadOfRefetching(t *testing.T) {
	p := makeTestPaths(t)
	accounts := []Account{
		{ID: "id1", Name: "primary", AccountID: "acct1", Email: "x@example.com"},
		{ID: "id2", Name: "backup", AccountID: "acct2", Email: "x@example.com"},
	}
	for _, a := range accounts {
		writeTestAccount(t, p, a)
	}
	if err := saveState(p, State{CodexAccountID: "id1"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	results := []UsageResult{
		{Account: accounts[0], Usage: WeeklyUsage{UsedPercent: 11, WindowMinutes: 10080, ResetsAt: now.Add(time.Hour).Unix(), FetchedAt: now, WindowStarted: true}},
		{Account: accounts[1], Usage: WeeklyUsage{UsedPercent: 77, WindowMinutes: 10080, ResetsAt: now.Add(time.Hour).Unix(), FetchedAt: now, WindowStarted: true}},
	}
	v := newDashboardView(p, accounts, results, 1) // cursor on "backup"

	rescan, err := applySwitch(p, &v)
	if err != nil {
		t.Fatal(err)
	}
	if rescan {
		t.Fatal("an unchanged account list must not force a refetch")
	}
	if v.state.CodexAccountID != "id2" {
		t.Fatalf("active account=%q want id2", v.state.CodexAccountID)
	}
	// Most-recently-used ordering puts the switched account first, and the
	// cursor stays on it rather than snapping back to the top of the list.
	if v.accounts[0].ID != "id2" || v.sel != 0 {
		t.Fatalf("order=%v sel=%d", []string{v.accounts[0].ID, v.accounts[1].ID}, v.sel)
	}
	for i, r := range v.results {
		if r.Account.ID != v.accounts[i].ID {
			t.Fatalf("result %d belongs to %q but sits under %q", i, r.Account.ID, v.accounts[i].ID)
		}
	}
	want := map[string]float64{"id1": 11, "id2": 77}
	for _, r := range v.results {
		if r.Usage.UsedPercent != want[r.Account.ID] {
			t.Fatalf("%s carried %.0f%% want %.0f%%", r.Account.ID, r.Usage.UsedPercent, want[r.Account.ID])
		}
		if r.Usage.FetchedAt.IsZero() {
			t.Fatalf("%s lost its fetch time, which is what marks the data as real", r.Account.ID)
		}
	}
}
