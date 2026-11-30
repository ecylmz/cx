package cx

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	cardFieldIndent     = 8
	quotaColumnGap      = "  "
	bankedCountWidth    = len("99 left")
	quotaWindowMinWidth = len("7d 23h 59m")
)

// cardLayout is shared by all cards in a frame, including cursor-only repaints.
type cardLayout struct {
	barWidth, valueWidth, windowWidth int
	now                               time.Time
	nextFiveHour, nextWeekly          int64
}

func newCardLayout(cols int, results []UsageResult, now time.Time) cardLayout {
	if cols <= 0 {
		cols = 136
	}
	c := cardLayout{now: now, valueWidth: bankedCountWidth}
	for _, r := range results {
		if r.BankedLoaded && r.BankedErr == "" {
			count := bankedCount(bankedAvailable(r.BankedResets, c.now))
			c.valueWidth = max(c.valueWidth, visibleCells(count))
		}
	}
	room := cols - cardFieldIndent - len("5 hour") - len(quotaColumnGap)
	// Reserve room for the value, reset marker, shortened date and countdown.
	windowWithDate := c.valueWidth + len("    01-02 15:04 ") + quotaWindowMinWidth
	if spare := room - windowWithDate - len(quotaColumnGap); spare >= 6 {
		c.barWidth = min(defaultBarCells, spare)
		room -= c.barWidth + len(quotaColumnGap)
	}
	c.windowWidth = max(quotaWindowMinWidth, room)
	return c
}

func cardBlock(header, fieldPrefix string, r UsageResult, quota dashboardQuotaRow, details []dashboardQuotaRow) []string {
	field := func(label, value string) string {
		return fieldPrefix + padCell(label, len("5 hour")) + quotaColumnGap + value
	}
	rows := []string{header, field("5 hour", quota.fiveHour), field("weekly", quota.weekly)}
	if r.BankedLoaded || r.BankedErr != "" {
		rows = append(rows, field("banked", quota.banked))
	}
	for _, detail := range details {
		rows = append(rows, fieldPrefix+bold(detail.label), field("5 hour", detail.fiveHour), field("weekly", detail.weekly))
	}
	return rows
}

func cardResetDue(r UsageResult, now time.Time) bool {
	cutoff := now.Add(24 * time.Hour)
	if r.Err == "" {
		quota, _ := dashboardQuotaGroups(r, false)
		if at := futureQuotaReset(&quota.Weekly, now); at != 0 && at <= cutoff.Unix() {
			return true
		}
	}
	if !r.BankedLoaded || r.BankedErr != "" {
		return false
	}
	expiry := nextBankedExpiry(r.BankedResets, now)
	return !expiry.IsZero() && !expiry.After(cutoff)
}

func isGeminiModels(group quotaGroup) bool {
	return strings.EqualFold(group.Name, "Gemini Models")
}

func hasModelDetails(r UsageResult) bool {
	return r.Account.provider() == providerAgy && slices.ContainsFunc(r.QuotaGroups, func(group quotaGroup) bool {
		return !isGeminiModels(group)
	})
}

func dashboardQuotaGroups(r UsageResult, expanded bool) (account quotaGroup, details []quotaGroup) {
	if len(r.QuotaGroups) == 0 {
		return quotaGroup{Weekly: r.Usage, FiveHour: r.FiveHour}, nil
	}
	for _, group := range r.QuotaGroups {
		if group.Name == "" || r.Account.provider() == providerAgy && isGeminiModels(group) {
			account = group
		} else if expanded {
			details = append(details, group)
		}
	}
	return account, details
}

func futureQuotaReset(u *WeeklyUsage, now time.Time) int64 {
	if u == nil || u.WindowMinutes <= 0 && u.FetchedAt.IsZero() || u.ResetsAt <= max(0, now.Unix()) || looksLikeUnstartedWindow(*u, now) {
		return 0
	}
	return u.ResetsAt
}

func (c *cardLayout) includeResets(group quotaGroup) {
	if at := futureQuotaReset(group.FiveHour, c.now); at > 0 && (c.nextFiveHour == 0 || at < c.nextFiveHour) {
		c.nextFiveHour = at
	}
	if at := futureQuotaReset(&group.Weekly, c.now); at > 0 && (c.nextWeekly == 0 || at < c.nextWeekly) {
		c.nextWeekly = at
	}
}

type dashboardQuotaRow struct {
	label, fiveHour, weekly, banked string
}

func shortDateLayout(layout string) string {
	return strings.NewReplacer("2006/", "", "2006-", "", "/2006", "", ".2006", "").Replace(layout)
}

func (c cardLayout) rows(r UsageResult, dateLayout string, expanded, active, selected bool) (dashboardQuotaRow, []dashboardQuotaRow) {
	now := c.now
	if dateLayout == "" {
		dateLayout = localDateLayout(localeName())
	}
	shortLayout := shortDateLayout(dateLayout)
	style := func(s string) string {
		if active {
			return s
		}
		return neutralLine(s, !selected)
	}
	muted := func(s string) string { return style(dim(s)) }
	var emptyBar string
	if c.barWidth > 0 {
		emptyBar = strings.Repeat(" ", c.barWidth+len(quotaColumnGap))
	}
	valueWithReset := func(value, styled string, reset time.Time, highlight bool) string {
		if reset.IsZero() {
			return styled
		}
		const resetMark = " ↻  "
		reset = reset.Local()
		countdown := resetCountdown(reset.Sub(now))
		full := reset.Format(dateLayout)
		short := reset.Format(shortLayout)
		countdownStyle := muted
		if highlight {
			countdownStyle = yellow
		}
		for _, prefix := range []string{resetMark + full + " · ", resetMark + short + " · ", resetMark + short + " ", resetMark} {
			if c.valueWidth+visibleCells(prefix)+len(countdown) <= c.windowWidth {
				return padStyled(styled, value, c.valueWidth) + muted(prefix) + countdownStyle(countdown)
			}
		}
		if visibleCells(value)+1+len(countdown) <= c.windowWidth {
			return styled + " " + countdownStyle(countdown)
		}
		if len(countdown) <= c.windowWidth {
			return countdownStyle(countdown)
		}
		return styled
	}
	window := func(u *WeeklyUsage, next int64) string {
		if u == nil || u.WindowMinutes <= 0 && u.FetchedAt.IsZero() {
			return emptyBar + muted("—")
		}
		left := clamp(100-u.UsedPercent, 0, 100)
		value := fmt.Sprintf("%.0f%%", left)
		pct := style(quotaColor(left, value))
		var bar string
		if looksLikeUnstartedWindow(*u, now) {
			if r.PrimeSkipped != "" {
				for _, status := range []string{"Starts after reset", "After reset", "Wait"} {
					if len(status) <= c.windowWidth {
						return emptyBar + muted(status)
					}
				}
			}
			if c.windowWidth-len(value) >= visibleCells(" · not started") {
				return emptyBar + pct + muted(" · not started")
			}
			return emptyBar + pct
		}
		if c.barWidth > 0 {
			filled, empty := barCells(left, c.barWidth)
			bar = style(quotaColor(left, filled)) + muted(empty) + quotaColumnGap
		}
		if u.ResetsAt <= 0 {
			return bar + pct
		}
		return bar + valueWithReset(value, pct, time.Unix(u.ResetsAt, 0), r.Err == "" && u.ResetsAt == next)
	}

	var banked string
	switch {
	case r.BankedErr != "":
		banked = emptyBar + style(yellow("error"))
	case r.BankedLoaded:
		resets := bankedAvailable(r.BankedResets, now)
		if c.barWidth > 0 {
			axis, _ := bankedAxis(resets, now, c.barWidth)
			banked = axis + quotaColumnGap
		}
		count := bankedCount(resets)
		banked += valueWithReset(count, style(count), nextBankedExpiry(resets, now), false)
	}
	if r.Err != "" && len(r.QuotaGroups) == 0 && r.FiveHour == nil {
		status := red("Unavailable")
		if refreshing, _ := refreshingStatus(r.Err); refreshing {
			status = cyan("Loading")
		} else if !r.Usage.FetchedAt.IsZero() {
			status = yellow("Stale")
		}
		return dashboardQuotaRow{fiveHour: emptyBar + style(status), weekly: window(&r.Usage, c.nextWeekly), banked: banked}, nil
	}
	account, details := dashboardQuotaGroups(r, expanded)
	quota := func(group quotaGroup) dashboardQuotaRow {
		return dashboardQuotaRow{
			label: group.Name, fiveHour: window(group.FiveHour, c.nextFiveHour), weekly: window(&group.Weekly, c.nextWeekly),
		}
	}
	var rows []dashboardQuotaRow
	for _, group := range details {
		rows = append(rows, quota(group))
	}
	row := quota(account)
	row.banked = banked
	return row, rows
}
