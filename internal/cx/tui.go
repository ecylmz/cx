package cx

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

const (
	altScreenEnter   = "\x1b[?1049h"
	altScreenExit    = "\x1b[?1049l"
	hideCursor       = "\x1b[?25l"
	showCursor       = "\x1b[?25h"
	disableWrap      = "\x1b[?7l"
	enableWrap       = "\x1b[?7h"
	syncOutputBegin  = "\x1b[?2026h"
	syncOutputEnd    = "\x1b[?2026l"
	clearScreenHome  = "\x1b[2J\x1b[H"
	eraseCurrentLine = "\x1b[2K"
)

// dashboardLayout records where the last frame put things. headerRows is the
// absolute terminal row of each account header, or -1 when the account is
// scrolled out of view; fits reports whether the frame stayed inside the screen,
// because absolute-row updates are only valid while nothing has scrolled. A
// cursor repaint uses the same widths and reset times as the rest of the frame.
type dashboardLayout struct {
	headerRows                []int
	fits                      bool
	cards                     cardLayout
	cardOffset, cardMaxOffset int
	banked                    []bankedChoice
	bankedSel                 int
	canRedeem                 bool
}

type termSize struct{ rows, cols int }

// terminalSize reads the window size through stty, the same mechanism the raw
// mode switch already uses, so measuring the terminal adds no dependency. A zero
// size means unknown, and every caller then treats the frame as unbounded.
func terminalSize() termSize {
	if rows, err := strconv.Atoi(os.Getenv("LINES")); err == nil && rows > 0 {
		if cols, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && cols > 0 {
			return termSize{rows: rows, cols: cols}
		}
	}
	cmd := exec.Command("stty", "size")
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	if err != nil {
		return termSize{}
	}
	var rows, cols int
	if _, err := fmt.Sscan(strings.TrimSpace(string(out)), &rows, &cols); err != nil {
		return termSize{}
	}
	return termSize{rows: rows, cols: cols}
}

// dashboardView holds the account data, selection, and terminal size.
type dashboardView struct {
	state          State
	accounts       []Account
	results        []UsageResult
	sel            int
	cardOffset     int
	footer         string
	size           termSize
	refreshedAt    time.Time
	dateLayout     string
	overlay        overlay
	tierSel        int
	foldedGroups   map[subscription]bool
	expandedModels map[string]bool
	bankedSel      int
	redeem         bankedChoice
	resetNotice    string
}

func (v *dashboardView) selectAccount(sel int) {
	if sel != v.sel {
		v.sel = sel
		v.cardOffset = 0
		v.resetNotice = ""
	}
}

func (v dashboardView) folded(s subscription) bool {
	return v.hasSubscriptionGroups() && v.foldedGroups[s]
}

func (v dashboardView) showDefaultHint(sel int) bool {
	return sel >= 0 && sel < len(v.accounts) && v.folded(v.accounts[sel].subscription())
}

func (v dashboardView) groupStart(i int) bool {
	return i == 0 || v.accounts[i-1].subscription() != v.accounts[i].subscription()
}

func (v dashboardView) hasSubscriptionGroups() bool {
	return len(v.accounts) > 1 && v.accounts[0].subscription() != v.accounts[len(v.accounts)-1].subscription()
}

func (v dashboardView) visibleAccounts() []int {
	visible := make([]int, 0, len(v.accounts))
	for i, a := range v.accounts {
		if !v.folded(a.subscription()) || v.groupStart(i) {
			visible = append(visible, i)
		}
	}
	return visible
}

func dashboardAccounts(p paths) ([]Account, error) {
	accounts, err := listAllAccounts(p)
	if err != nil {
		return nil, err
	}
	for i, account := range accounts {
		if account.provider() == providerAgy && account.Email == "" {
			accounts[i].Email = agyAccountEmail(p, account)
		}
	}
	slices.SortStableFunc(accounts, func(a, b Account) int {
		return cmp.Compare(a.subscription().label(), b.subscription().label())
	})
	return accounts, nil
}

// overlay identifies which screen takes the place of the account list.
type overlay int

const (
	overlayNone overlay = iota
	overlayKeys
	overlayBanked
	overlayRedeemReset
	overlaySubscription
)

func newDashboardView(p paths, accounts []Account, results []UsageResult, sel int) dashboardView {
	st, _ := loadState(p)
	return dashboardView{
		state: st, accounts: accounts, results: results, sel: sel,
		size: terminalSize(), dateLayout: localDateLayout(localeName()),
	}
}

func runDashboard(p paths) error {
	accounts, err := dashboardAccounts(p)
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		return errors.New("no accounts; add one with: cx add NAME")
	}

	if !isTerminal() {
		results := fetchAllUsageWithPriming(p, accounts)
		applyCachedUsageFallback(p, results)
		saveFreshCache(p, results)
		printStatus(p, results)
		return nil
	}

	old, err := beginTerminalSession()
	if err != nil {
		return err
	}
	defer endTerminalSession(old)
	stopSignals := watchTerminalSignals(old)
	defer stopSignals()
	resize, stopResize := watchResize()
	defer stopResize()
	keys := newKeyStream()

	sel := 0
	var v dashboardView
	for {
		next := newDashboardView(p, accounts, initialRefreshingResults(p, accounts), sel)
		next.foldedGroups = v.foldedGroups
		next.expandedModels = v.expandedModels
		for next.sel > 0 && next.folded(accounts[next.sel].subscription()) && !next.groupStart(next.sel) {
			next.sel--
		}
		v = next
		v.footer = refreshFooter(0, len(accounts))
		layout := drawDashboardFrame(v)
		cache, _ := loadCache(p)
		completed := 0
		updates := fetchUsageUpdatesWithPriming(p, accounts)
		ticker := time.NewTicker(countdownInterval)

		// One select serves results, input, resizes and the countdown together.
		// Draining the result channel on its own is what used to make the whole
		// screen deaf for a full round of network reads: no cursor, no quit.
		action := ""
		for action == "" {
			select {
			case update, ok := <-updates:
				if !ok {
					updates = nil
					saveFreshCache(p, v.results)
					v.refreshedAt = time.Now()
					v.footer = ""
					layout = drawDashboardFrame(v)
					continue
				}
				r := update.Result
				if update.Final {
					completed++
					applyCachedUsageFallbackResult(cache, &r)
				}
				v.results[update.Index] = r
				v.accounts[update.Index] = r.Account
				v.footer = refreshFooter(completed, len(accounts))
				layout = drawDashboardFrame(v)
			case <-resize:
				v.size = terminalSize()
				layout = drawDashboardFrame(v)
			case <-ticker.C:
				// Every reset time on screen is relative, so a frame that is
				// never redrawn quietly ages into a wrong one.
				layout = drawDashboardFrame(v)
			case ev := <-keys.ch:
				if ev.err != nil {
					// The terminal went away. That is how the session ends, not
					// an error to report back to a shell that is no longer there.
					action = "quit"
					continue
				}
				var next string
				next, layout = applyKey(&v, ev.key, layout, updates != nil)
				if next == "redeem reset" {
					layout = redeemDashboardReset(p, &v)
					keys.drain()
					continue
				}
				if next == "default" {
					if err := applyDefaultSubscription(p, &v); err != nil {
						ticker.Stop()
						return err
					}
					layout = drawDashboardFrame(v)
					continue
				}
				if next != "switch" && next != "subscription" {
					action = next
					continue
				}
				// Account and subscription changes carry the existing quota results forward.
				keys.drain()
				var rescan bool
				var err error
				if next == "subscription" {
					rescan, err = applySubscription(p, &v)
				} else {
					rescan, err = applySwitch(p, &v)
				}
				if err != nil {
					ticker.Stop()
					return err
				}
				accounts = v.accounts
				if len(accounts) == 0 {
					ticker.Stop()
					return nil
				}
				if rescan {
					// The account list itself changed under us, so the carried
					// results no longer line up with it.
					action = "refresh"
					continue
				}
				layout = drawDashboardFrame(v)
			}
		}
		ticker.Stop()
		keys.drain()
		sel = v.sel

		switch action {
		case "quit":
			return nil
		case "refresh":
			accounts, err = dashboardAccounts(p)
			if err != nil || len(accounts) == 0 {
				return err
			}
			if v.sel < len(v.accounts) {
				sel = accountIndex(accounts, v.accounts[v.sel].ID)
			}
		}
	}
}

func applyDefaultSubscription(p paths, v *dashboardView) error {
	target := v.accounts[v.sel]
	st, err := loadState(p)
	if err != nil {
		return err
	}
	activeID := st.activeAccountID(target.provider())
	current := slices.IndexFunc(v.accounts, func(a Account) bool { return a.ID == activeID })
	if current >= 0 && v.accounts[current].subscription() == target.subscription() {
		target = v.accounts[current]
	}
	if err := switchAccount(p, target); err != nil {
		return err
	}
	v.state, err = loadState(p)
	return err
}

// applySwitch makes the selected account active and folds the result back into
// the view without refetching. It reports rescan when the account list changed
// under it, which is the one case where the carried-over results no longer line
// up with the accounts they belong to.
func applySwitch(p paths, v *dashboardView) (rescan bool, err error) {
	if v.sel < 0 || v.sel >= len(v.accounts) {
		return false, nil
	}
	target := v.accounts[v.sel]
	if err := activateAccount(p, target, false); err != nil {
		return false, err
	}
	return reloadDashboardAccounts(p, v, target.ID)
}

func applySubscription(p paths, v *dashboardView) (bool, error) {
	target := v.accounts[v.sel]
	tier := subscriptionTiers[target.provider()][v.tierSel]
	if err := changeSubscription(p, target, tier.id); err != nil {
		return false, err
	}
	delete(v.foldedGroups, newSubscription(target.provider(), tier.id))
	return reloadDashboardAccounts(p, v, target.ID)
}

func reloadDashboardAccounts(p paths, v *dashboardView, id string) (rescan bool, err error) {
	accounts, err := dashboardAccounts(p)
	if err != nil {
		return false, err
	}
	byID := make(map[string]UsageResult, len(v.results))
	for _, r := range v.results {
		byID[r.Account.ID] = r
	}
	results := make([]UsageResult, len(accounts))
	for i, a := range accounts {
		r, ok := byID[a.ID]
		if !ok {
			rescan = true
		}
		// The reload carries the account's new last-used time with it.
		r.Account = a
		results[i] = r
	}
	v.state, _ = loadState(p)
	v.accounts = accounts
	v.results = results
	v.sel = accountIndex(accounts, id)
	return rescan || len(accounts) != len(byID), nil
}

// countdownInterval redraws the frame often enough that the relative reset times
// stay honest, without costing a network round trip to do it.
const countdownInterval = 30 * time.Second

func refreshFooter(done, total int) string {
	if total <= 0 {
		return "refreshing live quota + banked resets…"
	}
	return fmt.Sprintf("refreshing %d/%d accounts…", done, total)
}

const refreshingErrPrefix = "__cx_refreshing__:"

func refreshingError(note string) string {
	return refreshingErrPrefix + note
}

func refreshingStatus(errText string) (bool, string) {
	if !strings.HasPrefix(errText, refreshingErrPrefix) {
		return false, ""
	}
	note := strings.TrimPrefix(errText, refreshingErrPrefix)
	if note == "" {
		note = "refreshing…"
	}
	return true, note
}

func initialRefreshingResults(p paths, accounts []Account) []UsageResult {
	cache, _ := loadCache(p)
	results := make([]UsageResult, len(accounts))
	for i, a := range accounts {
		results[i] = UsageResult{Account: a, Err: refreshingError("refreshing…")}
		if old, ok := cache[a.ID]; ok {
			old.Fresh = false
			results[i].Usage = old
		}
	}
	return results
}

func applyCachedUsageFallbackResult(cache map[string]WeeklyUsage, r *UsageResult) {
	if r == nil || r.Err == "" {
		return
	}
	if old, ok := cache[r.Account.ID]; ok {
		old.Fresh = false
		old.Err = r.Err
		r.Usage = old
	}
}

func applyCachedUsageFallback(p paths, results []UsageResult) {
	cache, _ := loadCache(p)
	for i := range results {
		applyCachedUsageFallbackResult(cache, &results[i])
	}
}

// applyKey folds one keypress into the view and reports the action it asks for,
// redrawing whatever the key changed. While a refresh is still streaming, the
// keys that would act on half-fetched data are ignored rather than queued.
func applyKey(v *dashboardView, key string, layout dashboardLayout, refreshing bool) (string, dashboardLayout) {
	if v.overlay == overlayRedeemReset {
		switch key {
		case "y":
			if !refreshing && layout.canRedeem {
				v.overlay = overlayNone
				return "redeem reset", layout
			}
		case "esc", "q", "b", "n", "ctrl-c", "ctrl-d":
			v.overlay = overlayBanked
			return "", drawDashboardFrame(*v)
		}
		return "", layout
	}
	if v.overlay == overlayBanked {
		switch key {
		case "enter":
			if !refreshing && len(layout.banked) > 0 {
				v.bankedSel = layout.bankedSel
				v.redeem = layout.banked[v.bankedSel]
				v.overlay = overlayRedeemReset
				return "", drawDashboardFrame(*v)
			}
		case "esc", "q", "b", "ctrl-c", "ctrl-d":
			v.overlay = overlayNone
			return "", drawDashboardFrame(*v)
		default:
			if next := moveSelection(layout.bankedSel, len(layout.banked), key); next != layout.bankedSel {
				v.bankedSel = next
				return "", drawDashboardFrame(*v)
			}
		}
		return "", layout
	}
	if v.overlay == overlaySubscription {
		switch key {
		case "enter":
			v.overlay = overlayNone
			return "subscription", layout
		case "esc", "q", "ctrl-c", "ctrl-d":
			v.overlay = overlayNone
		default:
			tiers := subscriptionTiers[v.accounts[v.sel].provider()]
			v.tierSel = moveSelection(v.tierSel, len(tiers), key)
		}
		return "", drawDashboardFrame(*v)
	}
	if v.overlay != overlayNone {
		v.overlay = overlayNone
		return "", drawDashboardFrame(*v)
	}
	switch key {
	case "tab":
		if next := nextSubscriptionAccount(v.accounts, v.sel); next != v.sel {
			v.selectAccount(next)
			return "", drawDashboardFrame(*v)
		}
		return "", layout
	case "d":
		if !refreshing && v.hasSubscriptionGroups() && v.sel >= 0 && v.sel < len(v.accounts) {
			return "default", layout
		}
		return "", layout
	case "s":
		if !refreshing && v.sel >= 0 && v.sel < len(v.accounts) && !v.folded(v.accounts[v.sel].subscription()) {
			account := v.accounts[v.sel]
			tiers := subscriptionTiers[account.provider()]
			if len(tiers) != 0 {
				v.tierSel = max(0, slices.IndexFunc(tiers, func(t subscriptionTier) bool { return t.id == account.subscription().tier() }))
				v.overlay = overlaySubscription
				return "", drawDashboardFrame(*v)
			}
		}
		return "", layout
	case "m":
		if v.sel < 0 || v.sel >= len(v.results) || !hasModelDetails(v.results[v.sel]) || v.folded(v.accounts[v.sel].subscription()) {
			return "", layout
		}
		id := v.accounts[v.sel].ID
		v.cardOffset = 0
		if v.expandedModels[id] {
			delete(v.expandedModels, id)
		} else {
			if v.expandedModels == nil {
				v.expandedModels = make(map[string]bool)
			}
			v.expandedModels[id] = true
		}
		return "", drawDashboardFrame(*v)
	case "left", "right", "enter":
		if v.hasSubscriptionGroups() && v.sel >= 0 && v.sel < len(v.accounts) {
			p := v.accounts[v.sel].subscription()
			open := key != "left"
			if open == v.folded(p) {
				if v.foldedGroups == nil {
					v.foldedGroups = make(map[subscription]bool)
				}
				v.foldedGroups[p] = !open
				sel := v.sel
				for !open && !v.groupStart(sel) {
					sel--
				}
				v.selectAccount(sel)
				v.cardOffset = 0
				return "", drawDashboardFrame(*v)
			}
		}
		if key == "enter" && !refreshing {
			return "switch", layout
		}
		return "", layout
	case "r":
		if refreshing {
			return "", layout
		}
		return "refresh", layout
	case "q", "esc", "ctrl-c", "ctrl-d":
		return "quit", layout
	case "b":
		if !bankedUIActive(v.results) {
			return "", layout
		}
		v.overlay = overlayBanked
		v.bankedSel = -1
		return "", drawDashboardFrame(*v)
	case "?":
		v.overlay = overlayKeys
		return "", drawDashboardFrame(*v)
	}
	// Up and down visit the hidden rows of a tall card before leaving it.
	offset := layout.cardOffset
	switch key {
	case "up", "k":
		offset = max(0, offset-1)
	case "down", "j":
		offset = min(layout.cardMaxOffset, offset+1)
	}
	if offset != layout.cardOffset {
		v.cardOffset = offset
		return "", drawDashboardFrame(*v)
	}
	oldSel := v.sel
	visible := v.visibleAccounts()
	if len(visible) == 0 {
		return "", layout
	}
	next := visible[moveSelection(max(slices.Index(visible, oldSel), 0), len(visible), key)]
	if next == oldSel {
		return "", layout
	}
	hadResetNotice := v.resetNotice != ""
	v.selectAccount(next)
	if hadResetNotice {
		return "", drawDashboardFrame(*v)
	}
	if update := selectionUpdateString(*v, oldSel, v.sel, layout); update != "" {
		_, _ = os.Stdout.WriteString(update)
		return "", layout
	}
	return "", drawDashboardFrame(*v)
}

// moveSelection maps a navigation key to a new cursor position, and returns sel
// unchanged for every key that is not navigation.
func moveSelection(sel, n int, key string) int {
	last := max(n-1, 0)
	switch key {
	case "up", "k":
		return max(sel-1, 0)
	case "down", "j":
		return min(sel+1, last)
	case "pgup":
		return max(sel-pageJump, 0)
	case "pgdn":
		return min(sel+pageJump, last)
	case "home", "g":
		return 0
	case "end", "G":
		return last
	}
	return sel
}

const pageJump = 5

func nextSubscriptionAccount(accounts []Account, sel int) int {
	if sel < 0 || sel >= len(accounts) {
		return sel
	}
	current := accounts[sel].subscription()
	if next := slices.IndexFunc(accounts[sel+1:], func(a Account) bool { return a.subscription() != current }); next >= 0 {
		return sel + 1 + next
	}
	if accounts[0].subscription() != current {
		return 0
	}
	return sel
}

// accountIndex keeps the cursor on one account across a reload of the account
// list, so an action that rewrites the list does not move the selection.
func accountIndex(accounts []Account, id string) int {
	for i, a := range accounts {
		if a.ID == id {
			return i
		}
	}
	return 0
}

func drawDashboardFrame(v dashboardView) dashboardLayout {
	frame, layout := renderDashboardFrame(v)
	writeFullFrame(frame)
	return layout
}

func renderDashboardFrame(v dashboardView) (string, dashboardLayout) {
	switch v.overlay {
	case overlayKeys:
		return renderHelpScreen(v.size, bankedUIActive(v.results), v.hasSubscriptionGroups(), slices.ContainsFunc(v.results, hasModelDetails)), dashboardLayout{}
	case overlayBanked:
		return renderBankedScreen(v)
	case overlayRedeemReset:
		return renderRedeemReset(v)
	case overlaySubscription:
		return renderSubscriptionMenu(v), dashboardLayout{}
	}
	visible := v.visibleAccounts()
	cards := newCardLayout(v.size.cols, v.results, time.Now())
	for _, index := range visible {
		r := v.results[index]
		if r.Err != "" || v.folded(v.accounts[index].subscription()) {
			continue
		}
		account, details := dashboardQuotaGroups(r, v.expandedModels[r.Account.ID])
		cards.includeWeeklyReset(account)
		for _, group := range details {
			cards.includeWeeklyReset(group)
		}
	}
	grouped := v.hasSubscriptionGroups()
	blocks := make([][]string, len(visible))
	headings := make([]int, len(visible))
	total := 0

	for i, index := range visible {
		a := v.accounts[index]
		var prefix []string
		if i > 0 {
			prefix = append(prefix, "")
		}
		if grouped && v.groupStart(index) && !v.folded(a.subscription()) {
			prefix = append(prefix, v.subscriptionHeading(a.subscription(), "▾"), "")
		}
		headings[i] = len(prefix)
		blocks[i] = append(prefix, dashboardBlock(v, index, cards)...)
		total += len(blocks[i])
	}

	head := []string{dashboardTitle(v), ""}
	// Keep the status row even when it is empty so refreshes do not move the cards.
	foot := []string{
		"",
		dim(dashboardKeys(v.results, v.size.cols, v.showDefaultHint(v.sel))),
		" " + v.footerNote(),
	}
	compact := v.size.rows > 0 && v.size.rows < 10
	if compact {
		head = head[:1]
		foot = foot[1:]
	}

	start, end := 0, len(blocks)
	showScrollHints := false
	var groupHeading string
	if v.size.rows > 0 {
		// One row of headroom: the frame's last newline would otherwise push
		// the screen up by one and invalidate every absolute row below.
		avail := v.size.rows - len(head) - len(foot) - 1
		if showScrollHints = total > avail && avail >= 4; showScrollHints {
			avail -= 2 // the two scroll hints
		}
		selected := slices.Index(visible, v.sel)
		start, end = blockWindow(blocks, selected, avail)
		if showScrollHints && grouped && start > 0 && !v.groupStart(visible[start]) {
			used := 0 // the first block's spacer is replaced by the heading
			for _, block := range blocks[start:end] {
				used += len(block)
			}
			room := v.size.rows - len(head) - len(foot) - 2 // headroom and the up hint
			if end < len(blocks) {
				room--
			}
			if used <= room {
				groupHeading = v.subscriptionHeading(v.accounts[visible[start]].subscription(), "▾")
			}
		}
	}

	var b strings.Builder
	layout := dashboardLayout{headerRows: make([]int, len(v.results)), cards: cards}
	for i := range layout.headerRows {
		layout.headerRows[i] = -1
	}
	row := 1
	write := func(line string) {
		b.WriteString(fitCells(line, v.size.cols))
		b.WriteByte('\n')
		row++
	}
	for _, line := range head {
		write(line)
	}
	if showScrollHints && start > 0 {
		write(scrollHint("↑", start))
	}
	if groupHeading != "" {
		write(groupHeading)
	}
	cardsClipped := false
	for i := start; i < end; i++ {
		lines, headingRows := blocks[i], headings[i]
		if i == start && start > 0 {
			lines = lines[1:]
			headingRows--
		}
		if v.size.rows > 0 {
			room := v.size.rows - len(foot) - row
			if showScrollHints && end < len(blocks) {
				room--
			}
			if room < len(lines) {
				cardsClipped = true
				if room-headingRows < 2 {
					lines = lines[headingRows:]
					headingRows = 0
				}
				if visible[i] == v.sel && room > headingRows+1 && len(lines) > room {
					headerEnd := headingRows + 1
					count := room - headerEnd
					layout.cardMaxOffset = len(lines) - room
					layout.cardOffset = min(v.cardOffset, layout.cardMaxOffset)
					bodyStart := headerEnd + layout.cardOffset
					lines = append(slices.Clone(lines[:headerEnd]), lines[bodyStart:bodyStart+count]...)
					if !compact {
						foot[0] = dim(fmt.Sprintf(" ↑/↓ scroll card · %d–%d of %d", layout.cardOffset+1, layout.cardOffset+count, layout.cardMaxOffset+count))
					}
				} else {
					lines = lines[:min(len(lines), max(0, room))]
				}
			}
		}
		if len(lines) == 0 {
			continue
		}
		layout.headerRows[visible[i]] = row + headingRows
		for _, line := range lines {
			write(line)
		}
	}
	if showScrollHints && end < len(blocks) {
		write(scrollHint("↓", len(blocks)-end))
	}
	for _, line := range foot {
		write(line)
	}
	layout.fits = !cardsClipped && (v.size.rows <= 0 || row-1 < v.size.rows)
	return b.String(), layout
}

// blockWindow picks the run of account blocks to show. The selected account is
// always inside it, which is what keeps the cursor on screen and the absolute
// rows in dashboardLayout meaningful when the list is taller than the terminal.
func blockWindow(blocks [][]string, sel, avail int) (start, end int) {
	if len(blocks) == 0 {
		return 0, 0
	}
	sel = min(max(sel, 0), len(blocks)-1)
	start, end = sel, sel+1
	used := len(blocks[sel])
	for {
		grew := false
		if end < len(blocks) && used+len(blocks[end]) <= avail {
			used += len(blocks[end])
			end++
			grew = true
		}
		if start > 0 && used+len(blocks[start-1]) <= avail {
			used += len(blocks[start-1])
			start--
			grew = true
		}
		if !grew {
			return start, end
		}
	}
}

func scrollHint(arrow string, n int) string {
	if n <= 0 {
		return ""
	}
	return dim(fmt.Sprintf(" %s %d more", arrow, n))
}

func dashboardTitle(v dashboardView) string {
	line := " " + bold("cx")
	if !v.hasSubscriptionGroups() {
		label := "no active account"
		for _, a := range v.accounts {
			if a.ID == v.state.activeAccountID(a.provider()) {
				label = styledAccountLabel(dashboardAccountLabel(a), false, true)
				break
			}
		}
		if len(v.accounts) != 0 {
			line += "  " + subscriptionLabel(v.accounts[0].subscription()) + " ·"
		}
		line += "  " + label
	}
	if !v.refreshedAt.IsZero() {
		line += "  " + dim("· updated "+shortDuration(time.Since(v.refreshedAt))+" ago")
	}
	return line
}

func dashboardBlock(v dashboardView, i int, cards cardLayout) []string {
	a := v.accounts[i]
	if !v.folded(a.subscription()) {
		return accountBlock(v, i, cards)
	}
	activeID := v.state.activeAccountID(a.provider())
	active := ""
	count := 0
	for j := i; j < len(v.accounts) && v.accounts[j].subscription() == a.subscription(); j++ {
		if v.accounts[j].ID == activeID {
			active = dashboardAccountLabel(v.accounts[j])
		}
		count++
	}
	noun := "accounts"
	if count == 1 {
		noun = "account"
	}
	line := v.subscriptionHeading(a.subscription(), "▸")
	if active != "" {
		line += " · " + styledAccountLabel(active, false, true)
	}
	line += fmt.Sprintf(" · %d %s", count, noun)
	return []string{line}
}

func subscriptionLabel(s subscription) string {
	return bold(s.provider().label()) + " " + dim(s.tierLabel())
}

func (v dashboardView) subscriptionHeading(s subscription, marker string) string {
	provider := s.provider().label()
	name := " " + bold(provider) + " "
	if v.sel >= 0 && v.sel < len(v.accounts) && v.accounts[v.sel].subscription() == s {
		if useColor {
			name = ansi("7", name)
		} else {
			name = "[" + provider + "]"
		}
	}
	line := " " + marker + " " + name + " " + dim(s.tierLabel())
	if slices.ContainsFunc(v.accounts, func(a Account) bool {
		return a.ID == v.state.defaultAccountID() && a.subscription() == s
	}) {
		line += dim(" · default")
	}
	return line
}

// accountBlock renders one card, including the selection gutter on each row.
func accountBlock(v dashboardView, i int, cards cardLayout) []string {
	selected := i == v.sel
	r := v.results[i]
	active := r.Account.ID == v.state.activeAccountID(r.Account.provider())
	padding := ""
	if v.hasSubscriptionGroups() {
		padding = "  "
	}
	quota, details := cards.rows(r, v.dateLayout, v.expandedModels[r.Account.ID], active, selected)
	header := padding + gutter(selected, 2) + dashboardAccountHeader(v.state, r.Account, selected)
	if cardResetDue(r, cards.now) {
		mark := quotaColumnGap + yellow("◷")
		if room := v.size.cols - visibleCells(mark); room > 0 {
			header = fitCells(header, room)
		}
		header += mark
	}
	fieldPrefix := padding + gutter(selected, cardFieldIndent-len(padding))
	return cardBlock(header, fieldPrefix, r, quota, details)
}

func (v dashboardView) footerNote() string {
	if v.resetNotice != "" {
		return v.resetNotice
	}
	progress := dim(v.footer)
	if v.sel < 0 || v.sel >= len(v.results) || v.folded(v.results[v.sel].Account.subscription()) {
		return progress
	}
	note := accountNote(v.results[v.sel])
	if note == "" {
		return progress
	}
	if v.footer != "" {
		return progress + dim(" · ") + note
	}
	return note
}

func accountNote(r UsageResult) string {
	if refreshing, note := refreshingStatus(r.Err); refreshing {
		if !r.Usage.FetchedAt.IsZero() && !r.Usage.Fresh {
			note += " · cached " + shortDuration(time.Since(r.Usage.FetchedAt)) + " ago"
		}
		return cyan(note)
	} else if r.Err == "" {
		switch {
		case r.PrimeErr != "":
			return red("window start failed") + " " + r.PrimeErr
		case r.Primed:
			return dim("quota windows started just now")
		}
	} else if !r.Usage.FetchedAt.IsZero() {
		note := yellow("stale") + " · cached " + shortDuration(time.Since(r.Usage.FetchedAt)) + " ago"
		if r.SignInExpired {
			note += " · " + red(r.Err)
		}
		return note
	} else {
		return red("unavailable") + " " + r.Err
	}
	return ""
}

// keyHint is one entry of the footer. rank orders which hints are given up on a
// terminal too narrow for the whole line; rank 0 is never given up.
type keyHint struct {
	text string
	rank int
}

// dashboardKeys builds the footer. Letting fitCells trim it would cut the tail,
// which is where the key that gets you out lives, so hints are dropped from the
// line deliberately: the niche screen first, then the keys a terminal user tries
// anyway. What survives always ends with the full key list and quit.
func dashboardKeys(results []UsageResult, cols int, showDefaultHint bool) string {
	hints := []keyHint{
		{"↑/↓ select", 2},
		{"enter switch", 1},
		{"r refresh", 3},
		{"s subscription", 2},
	}
	// No banked resets anywhere, no key advertised — the same gate the key itself
	// and the help screen use.
	if bankedUIActive(results) {
		hints = append(hints, keyHint{"b banked", 4})
	}
	if slices.ContainsFunc(results, hasModelDetails) {
		hints = append(hints, keyHint{"m models", 2})
	}
	if len(results) > 1 && results[0].Account.subscription() != results[len(results)-1].Account.subscription() {
		hints[1].text = "enter open/activate"
		hints = slices.Insert(hints, 1, keyHint{"←/→ fold/unfold", 3})
		if showDefaultHint {
			hints = append(hints, keyHint{"d set default", 1})
		}
	}
	hints = append(hints, keyHint{"? keys", 0}, keyHint{"q quit", 0})

	render := func() string {
		parts := make([]string, len(hints))
		for i, h := range hints {
			parts[i] = h.text
		}
		return " " + strings.Join(parts, "   ")
	}
	line := render()
	for cols > 0 && visibleCells(line) > cols {
		worst, at := 0, -1
		for i, h := range hints {
			if h.rank > worst {
				worst, at = h.rank, i
			}
		}
		if at < 0 {
			break // Only the hints that never go are left; fitCells takes it from here.
		}
		hints = append(hints[:at], hints[at+1:]...)
		line = render()
	}
	return line
}

func renderHelpScreen(size termSize, banked, grouped, models bool) string {
	keys := [][2]string{
		{"↑ ↓  ·  k j", "scroll card rows or select an account"},
		{"PgUp PgDn", "jump " + fmt.Sprint(pageJump) + " accounts"},
		{"g  ·  Home", "first account"},
		{"G  ·  End", "last account"},
		{"enter", "switch to the selected account"},
		{"r", "refresh quota and banked resets"},
		{"s", "choose a tier for the selected account"},
	}
	if grouped {
		keys[1][1] = "jump " + fmt.Sprint(pageJump) + " entries"
		keys[4][1] = "open a group or activate an account"
		keys = append(keys,
			[2]string{"Tab", "go to the next subscription"},
			[2]string{"← / →", "fold or unfold the subscription group"},
			[2]string{"d", "set the subscription under the cursor as default"},
		)
	}
	if banked {
		keys = append(keys, [2]string{"b", "show or use Codex banked resets"})
	}
	if models {
		keys = append(keys, [2]string{"m", "show / hide extra models for the selected account"})
	}
	keys = append(keys,
		[2]string{"?", "this screen"},
		[2]string{"q  ·  Esc  ·  Ctrl+C", "quit"},
	)
	rows := make([]string, 0, len(keys)+1)
	for _, key := range keys {
		rows = append(rows, "   "+padCell(key[0], 22)+dim(key[1]))
	}
	fit, spacing := overlayFit(len(rows), size.rows)
	if fit < len(rows) {
		kept := max(fit-1, 0)
		hidden := len(rows) - kept
		rows = rows[:kept:kept]
		// A budget of no rows has no room for the note about them either.
		if fit > 0 {
			rows = append(rows, dim(fmt.Sprintf("   … %d more keys", hidden)))
		}
	}
	return overlayFrame(" "+bold("cx")+"  keys", rows, size, spacing, "press any key to go back")
}

func renderSubscriptionMenu(v dashboardView) string {
	account := v.accounts[v.sel]
	tiers := subscriptionTiers[account.provider()]
	fit, spacing := overlayFit(len(tiers), v.size.rows)
	offset := max(0, v.tierSel-fit+1)
	rows := make([]string, 0, fit)
	for i, tier := range tiers[offset : offset+fit] {
		selected := i+offset == v.tierSel
		marker := "○"
		if tier.id == account.subscription().tier() {
			marker = green("●")
		}
		label := tier.label
		if selected {
			label = cyan(bold(label))
		}
		rows = append(rows, gutter(selected, 4)+marker+" "+label)
	}
	return overlayFrame(" "+bold(account.provider().label())+"  subscription · "+styledAccountLabel(dashboardAccountLabel(account), false, false), rows, v.size, spacing, "↑/↓ choose · enter save · esc cancel")
}

// overlayFit reports how many listing rows an overlay screen can show and
// whether the blank lines around the listing still fit. Neither overlay
// scrolls, so what does not fit has to be cut deliberately. The frame spends
// four rows on its title, its footer and those two blanks, and one more is left
// as the same headroom the dashboard keeps: the frame's last newline would
// otherwise push the screen up by one. A terminal too short even for that gives
// the blanks up first — they are spacing, and the listing is the screen.
func overlayFit(rowCount, termRows int) (fit int, spacing bool) {
	if termRows <= 0 {
		return rowCount, true
	}
	if avail := termRows - 5; avail >= 1 {
		return min(avail, rowCount), true
	}
	return min(max(termRows-3, 0), rowCount), false
}

// overlayFrame draws an overlay screen: a title, the listing, and the footer
// every overlay shares, spaced apart when overlayFit says there is room.
func overlayFrame(title string, rows []string, size termSize, spacing bool, hint string) string {
	var b strings.Builder
	b.WriteString(fitCells(title, size.cols) + "\n")
	if spacing {
		b.WriteString("\n")
	}
	for _, row := range rows {
		b.WriteString(fitCells(row, size.cols) + "\n")
	}
	if spacing {
		b.WriteString("\n")
	}
	b.WriteString(fitCells(dim(" "+hint), size.cols) + "\n")
	return b.String()
}

// bankedUIActive reports whether banked resets are worth a key at all. With none
// anywhere, `b` opens a screen that says "none" five times over, so the key does
// nothing and neither the footer nor the help screen offers it.
func bankedUIActive(results []UsageResult) bool {
	now := time.Now()
	for _, r := range results {
		if r.BankedLoaded && r.BankedErr == "" && len(bankedAvailable(r.BankedResets, now)) > 0 {
			return true
		}
	}
	return false
}

type bankedChoice struct {
	account Account
	reset   BankedReset
	row     int
}

func renderBankedScreen(v dashboardView) (string, dashboardLayout) {
	now := time.Now()
	var rows []string
	var choices []bankedChoice
	preferred := 0
	const indent = 5
	width := 0
	if v.size.cols > 0 {
		width = max(1, v.size.cols-indent)
	}
	for i, r := range v.results {
		if r.Account.provider() != providerCodex {
			continue
		}
		label := styledAccountLabel(dashboardAccountLabel(r.Account), i == v.sel, false)
		head := "   " + label + quotaColumnGap
		switch {
		case r.BankedErr != "":
			rows = append(rows, head+yellow("unavailable"))
		case !r.BankedLoaded:
			rows = append(rows, head+dim("not loaded"))
		default:
			resets := bankedAvailable(r.BankedResets, now)
			if len(resets) == 0 {
				rows = append(rows, head+dim("none"))
				continue
			}
			rows = append(rows, head+dim(bankedCount(resets)))
			for _, reset := range resets {
				if strings.TrimSpace(reset.ID) != "" {
					if i == v.sel && (len(choices) == 0 || choices[len(choices)-1].account.ID != r.Account.ID) {
						preferred = len(choices)
					}
					choices = append(choices, bankedChoice{r.Account, reset, len(rows)})
				}
				rows = append(rows, strings.Repeat(" ", indent)+bankedDetailRow(reset, now, width))
			}
		}
	}
	fit, spacing := overlayFit(len(rows), v.size.rows)
	selected := v.bankedSel
	if selected < 0 {
		selected = preferred
	}
	selected = min(selected, len(choices)-1)
	hint := "esc back"
	offset := 0
	if selected >= 0 && fit > 0 {
		choice := choices[selected]
		offset = min(max(0, choice.row-fit/2), len(rows)-fit)
		rows[choice.row] = gutter(true, indent) + bankedDetailRow(choice.reset, now, width)
		hint = "↑/↓ select · enter review · esc back"
	} else {
		choices = nil
		selected = 0
	}
	title := " " + bold("cx") + "  banked resets"
	if fit < len(rows) && len(choices) > 0 {
		title += dim(fmt.Sprintf(" · %d/%d · ", selected+1, len(choices))) + styledAccountLabel(dashboardAccountLabel(choices[selected].account), false, false)
	}
	return overlayFrame(title, rows[offset:offset+fit], v.size, spacing, hint), dashboardLayout{banked: choices, bankedSel: selected}
}

func renderRedeemReset(v dashboardView) (string, dashboardLayout) {
	choice := v.redeem
	account := "   " + styledAccountLabel(dashboardAccountLabel(choice.account), false, false)
	title := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, choice.reset.Title)
	label := cmp.Or(strings.TrimSpace(title), "Banked reset")
	rows := []string{account, "   " + bankedDetailRow(choice.reset, time.Now(), 0), "   " + label}
	fit, spacing := overlayFit(len(rows), v.size.rows)
	if fit < len(rows) && v.size.rows > 0 {
		fit, spacing = min(len(rows), max(0, v.size.rows-3)), false
	}
	canRedeem := fit == len(rows) && !slices.ContainsFunc(rows, func(row string) bool {
		return v.size.cols > 0 && visibleCells(row) > v.size.cols
	})
	hint := "esc back · enlarge terminal to use reset"
	if canRedeem {
		hint = "y use this reset · esc back"
	}
	return overlayFrame(" "+bold("cx")+"  Use a Codex reset?", rows[:fit], v.size, spacing, hint), dashboardLayout{canRedeem: canRedeem}
}

func redeemDashboardReset(p paths, v *dashboardView) dashboardLayout {
	choice := v.redeem
	v.redeem = bankedChoice{}
	v.resetNotice = cyan("Using banked reset…")
	drawDashboardFrame(*v)
	message, err := redeemCodexReset(p, choice.account, choice.reset)
	// Read the actual balance after every outcome, including a lost response.
	results := fetchAllUsage(p, []Account{choice.account})
	r := results[0]
	if r.Err == "" {
		annotateWindowState(p, &r)
		annotateFiveHourWindowState(p, &r)
		saveFreshCache(p, []UsageResult{r})
	} else {
		applyCachedUsageFallback(p, results)
		r = results[0]
	}
	i := accountIndex(v.accounts, choice.account.ID)
	v.results[i], v.accounts[i] = r, r.Account
	v.refreshedAt = time.Now()
	v.resetNotice = message
	if err != nil {
		// Keep process output out of the terminal notice.
		v.resetNotice = yellow("Could not confirm reset use")
	}
	if r.Err != "" || r.BankedErr != "" {
		v.resetNotice += dim(" · press r to refresh")
	}
	return drawDashboardFrame(*v)
}

// gutter reserves the same leading cells whether or not a row has a cursor.
func gutter(selected bool, width int) string {
	if !selected {
		return strings.Repeat(" ", width)
	}
	return " " + cyan("▌") + strings.Repeat(" ", max(width-2, 0))
}

func dashboardAccountHeader(st State, a Account, selected bool) string {
	active := a.ID == st.activeAccountID(a.provider())
	label := styledAccountLabel(dashboardAccountLabel(a), selected, active)
	if selected {
		return "  " + label
	}
	marker := dim("○")
	if active {
		marker = green("●")
	}
	return marker + " " + label
}

func dashboardAccountLabel(a Account) string {
	return cmp.Or(a.Email, a.Name)
}

func styledAccountLabel(label string, selected, active bool) string {
	if label == "" {
		return dim("—")
	}
	local, domain, hasDomain := strings.Cut(label, "@")
	name := bold(local)
	if active {
		name = green(name)
	} else if selected {
		name = cyan(name)
	}
	if hasDomain {
		name += dim("@" + domain)
	}
	return name
}

func writeFullFrame(frame string) {
	var b strings.Builder
	b.Grow(len(frame) + 64)
	b.WriteString(syncOutputBegin)
	b.WriteString(clearScreenHome)
	b.WriteString(frame)
	b.WriteString(syncOutputEnd)
	_, _ = os.Stdout.WriteString(b.String())
}

// selectionUpdateString repaints just the two account blocks a cursor move
// touched — the one that lost the gutter bar and the one that gained it. A block
// keeps its line count whichever way it is drawn, so the rows below it do not
// move. The caller redraws the full frame if either row is off screen, the
// frame has scrolled, or the move changes a subscription heading or the footer.
func selectionUpdateString(v dashboardView, oldSel, newSel int, layout dashboardLayout) string {
	rows := layout.headerRows
	if !layout.fits || oldSel < 0 || newSel < 0 ||
		oldSel >= len(v.results) || newSel >= len(v.results) ||
		oldSel >= len(rows) || newSel >= len(rows) ||
		rows[oldSel] < 0 || rows[newSel] < 0 ||
		v.results[oldSel].Account.subscription() != v.results[newSel].Account.subscription() ||
		v.showDefaultHint(oldSel) != v.showDefaultHint(newSel) {
		return ""
	}
	v.sel = oldSel
	note := v.footerNote()
	v.sel = newSel
	if note != v.footerNote() {
		return ""
	}
	var b strings.Builder
	b.WriteString(syncOutputBegin)
	for _, idx := range []int{oldSel, newSel} {
		row := rows[idx]
		for _, line := range dashboardBlock(v, idx, layout.cards) {
			fmt.Fprintf(&b, "\x1b[%d;1H%s%s", row, eraseCurrentLine, fitCells(line, v.size.cols))
			row++
		}
	}
	b.WriteString(syncOutputEnd)
	return b.String()
}

func pickAccount(p paths, which *provider, tier string) (Account, error) {
	accounts, err := dashboardAccounts(p)
	if err != nil {
		return Account{}, err
	}
	if which != nil {
		accounts = slices.DeleteFunc(accounts, func(a Account) bool { return a.provider() != *which })
	}
	accounts = accountsByTier(accounts, tier)
	if len(accounts) == 0 {
		return Account{}, errors.New("no accounts")
	}
	if !isTerminal() {
		return Account{}, errors.New("interactive selection requires a terminal; pass an account name")
	}
	old, err := beginTerminalSession()
	if err != nil {
		return Account{}, err
	}
	defer endTerminalSession(old)
	bytes := keyBytes()
	defer discardPendingKeys(bytes)
	sel := 0
	for {
		writeFullFrame(renderAccountPicker(accounts, sel))
		k, e := readKeyFrom(bytes)
		if e != nil {
			return Account{}, e
		}
		switch k {
		case "enter":
			return accounts[sel], nil
		case "esc", "q", "ctrl-c", "ctrl-d":
			return Account{}, errors.New("cancelled")
		case "tab":
			sel = nextSubscriptionAccount(accounts, sel)
		default:
			sel = moveSelection(sel, len(accounts), k)
		}
	}
}

func renderAccountPicker(accounts []Account, sel int) string {
	var b strings.Builder
	b.WriteString(bold(" Switch account"))
	b.WriteString("\n\n")
	for i, a := range accounts {
		if i == 0 || accounts[i-1].subscription() != a.subscription() {
			fmt.Fprintf(&b, "    %s\n", subscriptionLabel(a.subscription()))
		}
		selected := i == sel
		name := a.Name
		if selected {
			name = cyan(bold(a.Name))
		}
		fmt.Fprintf(&b, "%s%s %s\n", gutter(selected, 4), padStyled(name, a.Name, 18), dim(a.Email))
	}
	b.WriteString("\n")
	keys := " ↑/↓ or j/k"
	if accounts[0].subscription() != accounts[len(accounts)-1].subscription() {
		keys += " · Tab subscription"
	}
	b.WriteString(dim(keys + " · enter switch · esc cancel"))
	b.WriteByte('\n')
	return b.String()
}

func isTerminal() bool { s, _ := os.Stdin.Stat(); return s != nil && (s.Mode()&os.ModeCharDevice) != 0 }

func beginTerminalSession() (string, error) {
	old, err := rawMode()
	if err != nil {
		return "", err
	}
	_, _ = os.Stdout.WriteString(altScreenEnter + hideCursor + disableWrap + clearScreenHome)
	return old, nil
}

func endTerminalSession(old string) {
	_, _ = os.Stdout.WriteString("\x1b[0m" + enableWrap + showCursor + altScreenExit)
	restoreMode(old)
}

func rawMode() (string, error) {
	get := exec.Command("stty", "-g")
	get.Stdin = os.Stdin
	b, err := get.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(b))
		if msg != "" {
			return "", fmt.Errorf("read terminal mode: %w: %s", err, msg)
		}
		return "", fmt.Errorf("read terminal mode: %w", err)
	}
	old := strings.TrimSpace(string(b))
	cmd := exec.Command("stty", rawModeArgs()...)
	cmd.Stdin = os.Stdin
	b, err = cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(b))
		if msg != "" {
			return "", fmt.Errorf("enable terminal raw mode: %w: %s", err, msg)
		}
		return "", fmt.Errorf("enable terminal raw mode: %w", err)
	}
	return old, nil
}

func rawModeArgs() []string {
	// `stty raw` disables output post-processing, which makes `\n` move the
	// cursor down without returning it to column zero. Keep raw input while
	// restoring normal terminal line endings for buffered frame output.
	return []string{"raw", "-echo", "opost", "onlcr"}
}

func restoreMode(old string) {
	if old == "" {
		return
	}
	cmd := exec.Command("stty", old)
	cmd.Stdin = os.Stdin
	_ = cmd.Run()
}

// watchTerminalSignals restores the terminal when the process is killed. A
// signal skips the deferred cleanup, which would hand the user back a shell
// still in raw mode, on the alternate screen, with no cursor.
func watchTerminalSignals(old string) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			endTerminalSession(old)
			os.Exit(1)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}

// watchResize reports terminal size changes. Without it a resized window leaves
// both the frame and the absolute rows the cursor writes to describing a screen
// that no longer exists.
func watchResize() (<-chan struct{}, func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	out := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
				select {
				case out <- struct{}{}:
				default: // A redraw is already pending; one is enough.
				}
			case <-done:
				return
			}
		}
	}()
	return out, func() {
		signal.Stop(ch)
		close(done)
	}
}

type keyEvent struct {
	key string
	err error
}

// keyStream reads keys on a goroutine so a screen can serve input while it is
// still waiting on something else. The reader outlives any single wait, so a key
// it has already pulled off the terminal is delivered to the next receive
// instead of being lost between them.
type keyStream struct {
	ch    chan keyEvent
	bytes chan byteRead
}

func newKeyStream() *keyStream {
	// Resolved here, on the caller's goroutine: the reader below then never
	// touches os.Stdin or the stream globals.
	bytes := keyBytes()
	s := &keyStream{ch: make(chan keyEvent, 16), bytes: bytes}
	go func() {
		for {
			key, err := readKeyFrom(bytes)
			s.ch <- keyEvent{key: key, err: err}
			if err != nil {
				return
			}
		}
	}()
	return s
}

// drain drops the keys typed ahead of an action, so that holding a key down
// cannot replay it: switching rewrites the auth.json symlink and refreshing
// costs a full round of network reads.
func (s *keyStream) drain() {
	discardPendingKeys(s.bytes)
	for {
		select {
		case <-s.ch:
		default:
			return
		}
	}
}

// Terminal bytes are read by exactly one goroutine, whose channel every reader
// then shares. A single owner is what makes a bounded wait safe: the byte the
// wait gave up on stays queued for the next read instead of being lost, and no
// second reader is left racing on the buffer.
type byteRead struct {
	b   byte
	err error
}

var (
	byteMu     sync.Mutex
	byteSource *os.File
	byteChan   chan byteRead
)

// keyBytes returns the channel of terminal bytes, starting the reader on first
// use and rebinding it when os.Stdin itself changes. Callers resolve the channel
// once and then work with it directly, so the globals here are only ever touched
// from the goroutine that asked for the stream.
func keyBytes() chan byteRead {
	byteMu.Lock()
	defer byteMu.Unlock()
	if byteChan == nil || byteSource != os.Stdin {
		byteSource = os.Stdin
		ch := make(chan byteRead, 64)
		byteChan = ch
		r := bufio.NewReader(os.Stdin)
		go func() {
			for {
				b, err := r.ReadByte()
				ch <- byteRead{b: b, err: err}
				if err != nil {
					return
				}
			}
		}()
	}
	return byteChan
}

func nextByte(ch chan byteRead) (byte, error) {
	got := <-ch
	return got.b, got.err
}

// nextByteWithin waits a bounded time for the next byte. A wait that expires
// leaves the byte queued, so giving up costs nothing.
func nextByteWithin(ch chan byteRead, d time.Duration) (byte, bool) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case got := <-ch:
		return got.b, got.err == nil
	case <-timer.C:
		return 0, false
	}
}

// discardPendingKeys drops terminal input that arrived but has not been read
// yet. It is called when leaving an input loop, so that keys typed ahead of an
// action cannot replay it — switching writes the auth.json symlink and
// refreshing costs a full round of network reads.
func discardPendingKeys(ch chan byteRead) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// escContinuationWait bounds the wait for the byte after Esc. It has to outlast
// a fragmented arrow-key sequence without making a bare Esc keypress feel slow.
// Over a high-latency link the two halves of an arrow key can land tens of
// milliseconds apart, and a window that expires first reads the arrow as Esc.
const escContinuationWait = 150 * time.Millisecond

func readEscapeSequence(ch chan byteRead) (string, error) {
	// A terminal sends a whole sequence in one burst, so only a bare Esc
	// actually waits here, and only briefly.
	intro, ok := nextByteWithin(ch, escContinuationWait)
	if !ok {
		return "esc", nil
	}
	if intro != '[' && intro != 'O' {
		return "", nil // Alt+key: consumed, not acted on.
	}
	// CSI and SS3 both run parameter and intermediate bytes up to one final
	// byte in 0x40-0x7e.
	var params []byte
	var final byte
	for {
		c, err := nextByte(ch)
		if err != nil {
			return "", err
		}
		if c >= 0x40 && c <= 0x7e {
			final = c
			break
		}
		if len(params) >= 16 {
			return "", nil // Malformed; stop rather than read without bound.
		}
		params = append(params, c)
	}
	switch final {
	case 'A':
		return "up", nil
	case 'B':
		return "down", nil
	case 'C':
		return "right", nil
	case 'D':
		return "left", nil
	case 'H':
		return "home", nil
	case 'F':
		return "end", nil
	case '~':
		switch string(params) {
		case "1", "7":
			return "home", nil
		case "4", "8":
			return "end", nil
		case "5":
			return "pgup", nil
		case "6":
			return "pgdn", nil
		}
	}
	return "", nil
}

func readKeyFrom(ch chan byteRead) (string, error) {
	b, err := nextByte(ch)
	if err != nil {
		return "", err
	}
	switch b {
	case '\r', '\n':
		return "enter", nil
	case '\t':
		return "tab", nil
	case 3:
		// Raw mode clears ISIG, so Ctrl+C arrives as a byte and never as a
		// signal. Left unnamed it matched no case and did nothing at all.
		return "ctrl-c", nil
	case 4:
		return "ctrl-d", nil
	case 27:
		return readEscapeSequence(ch)
	default:
		return string([]byte{b}), nil
	}
}
