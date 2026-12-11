package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

// UsageReport holds parsed account quota groups and buckets returned by `agy usage --json`.
type UsageReport struct {
	Status      string
	Description string
	Groups      []UsageGroup
	Fallback    string
}

// UsageGroup represents one shared quota family (e.g. "Gemini Models", "Claude and GPT models").
type UsageGroup struct {
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Buckets     []UsageBucket `json:"buckets"`
}

// UsageBucket represents one rate-limit window (e.g. "weekly", "5h") within a UsageGroup.
type UsageBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Description       string  `json:"description"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         string  `json:"reset_time"`
}

type rawUsageEnvelope struct {
	Status   string `json:"status"`
	Response string `json:"response"`
	Error    string `json:"error"`
	Command  struct {
		Name string `json:"name"`
		Data struct {
			Description string       `json:"description"`
			Groups      []UsageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
	// Direct data fallback if future versions flatten the envelope.
	Description string       `json:"description"`
	Groups      []UsageGroup `json:"groups"`
}

// ParseUsageJSON decodes the JSON output of `agy usage --json`, extracting all
// quota groups, buckets, and graceful text fallbacks.
func ParseUsageJSON(raw []byte) (*UsageReport, error) {
	cleaned := bytes.TrimSpace(raw)
	if len(cleaned) == 0 {
		return nil, errors.New("empty quota response")
	}

	jsonSlice := cleaned
	if start, end := bytes.IndexByte(cleaned, '{'), bytes.LastIndexByte(cleaned, '}'); start >= 0 && end > start {
		jsonSlice = cleaned[start : end+1]
	}

	var env rawUsageEnvelope
	if err := json.Unmarshal(jsonSlice, &env); err != nil {
		text := strings.TrimSpace(stripANSICodes(string(cleaned)))
		if text == "" {
			return nil, err
		}
		return &UsageReport{Fallback: text}, nil
	}

	groups := env.Command.Data.Groups
	desc := strings.TrimSpace(env.Command.Data.Description)
	if len(groups) == 0 && len(env.Groups) > 0 {
		groups = env.Groups
	}
	if desc == "" {
		desc = strings.TrimSpace(env.Description)
	}

	fallback := strings.TrimSpace(stripANSICodes(firstNonEmptyStr(env.Error, env.Response)))
	return &UsageReport{
		Status:      strings.TrimSpace(env.Status),
		Description: desc,
		Groups:      groups,
		Fallback:    fallback,
	}, nil
}

// FormatQuotaResetWindow formats a bucket's `window` and `reset_time` into a concise
// status label and tooltip, suppressing Unix-epoch placeholder timestamps (`<= 1971`)
// emitted by `agy usage --json` for unused 5-hour quota buckets.
func FormatQuotaResetWindow(window, resetISO string, now time.Time) (shortLabel string, detailTip string) {
	win := strings.TrimSpace(window)
	iso := strings.TrimSpace(resetISO)
	if iso == "" {
		return win, ""
	}

	parsed, err := time.Parse(time.RFC3339Nano, iso)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339, iso)
	}
	if err != nil || parsed.Year() <= 1971 {
		if win != "" {
			return win + " · unused", "Quota window has not been consumed yet"
		}
		return "unused", "Quota window has not been consumed yet"
	}

	localStamp := parsed.Local().Format("2006-01-02 15:04 MST")
	if !parsed.After(now) {
		return "refreshing soon", "Scheduled reset: " + localStamp
	}

	rem := parsed.Sub(now)
	totalMinutes := int(rem.Minutes())
	days := totalMinutes / (60 * 24)
	hours := (totalMinutes % (60 * 24)) / 60
	mins := totalMinutes % 60

	var countdown string
	switch {
	case days > 0:
		countdown = fmt.Sprintf("resets in %dd %dh", days, hours)
	case hours > 0:
		countdown = fmt.Sprintf("resets in %dh %dm", hours, mins)
	case mins > 0:
		countdown = fmt.Sprintf("resets in %dm", mins)
	default:
		countdown = "resets <1m"
	}
	return countdown, "Resets at " + localStamp
}

func quotaRemainingTone(remaining float64) ui.Tone {
	switch {
	case remaining < 0.10:
		return ui.ToneError
	case remaining < 0.25:
		return ui.ToneWarning
	default:
		return ui.ToneSuccess
	}
}

func cleanBucketTitle(name, window string) string {
	trimmed := strings.TrimSpace(name)
	for _, sfx := range []string{" Remaining", " remaining"} {
		if strings.HasSuffix(trimmed, sfx) {
			trimmed = strings.TrimSpace(trimmed[:len(trimmed)-len(sfx)])
			break
		}
	}
	if trimmed != "" {
		return trimmed
	}
	switch strings.ToLower(strings.TrimSpace(window)) {
	case "5h":
		return "Five Hour Limit"
	case "weekly":
		return "Weekly Limit"
	default:
		return firstNonEmptyStr(window, "Quota")
	}
}

// BuildUsageCard constructs a native `tern-sdk` `ui.Card` with explicit-tone
// `ui.Meter` bars for each quota group and bucket.
func BuildUsageCard(cardKey string, report *UsageReport, tierName string, now time.Time, onRefresh func()) tern.Element {
	return buildUsageCardWithState(cardKey, report, tierName, now, false, onRefresh)
}

func buildUsageCardWithState(cardKey string, report *UsageReport, tierName string, now time.Time, refreshing bool, onRefresh func()) tern.Element {
	var body []tern.Element

	if report != nil && len(report.Groups) > 0 {
		for gi, grp := range report.Groups {
			if gi > 0 {
				body = append(body, ui.Rule{Common: ui.Common{Key: fmt.Sprintf("rule_%d", gi)}})
			}
			var grpKids []tern.Element
			grpKids = append(grpKids, ui.Text{
				Common: ui.Common{Key: "title"},
				Spans:  []ui.Span{{T: firstNonEmptyStr(strings.TrimSpace(grp.Name), fmt.Sprintf("Group %d", gi+1)), S: "strong"}},
			})
			if desc := strings.TrimSpace(grp.Description); desc != "" {
				grpKids = append(grpKids, ui.Text{
					Common: ui.Common{Key: "models"},
					Spans:  []ui.Span{{T: desc, S: "dim"}},
					Wrap:   ui.WrapWord,
				})
			}

			for bi, b := range grp.Buckets {
				bKey := firstNonEmptyStr(sanitizeKey(b.ID), fmt.Sprintf("b%d", bi))
				rem := max(0.0, min(1.0, b.RemainingFraction))
				pctText := fmt.Sprintf("%.0f%% left", rem*100)
				resetShort, resetTip := FormatQuotaResetWindow(b.Window, b.ResetTime, now)
				tip := joinNonEmptyStr(" · ", strings.TrimSpace(b.Description), resetTip)

				grpKids = append(grpKids, ui.Col{
					Common: ui.Common{Key: "bucket_" + bKey},
					Gap:    ui.GapXS,
					Children: ui.Nodes(
						ui.Row{
							Common: ui.Common{Key: "head"},
							Align:  ui.AlignCenter,
							Gap:    ui.GapSM,
							Children: ui.Nodes(
								ui.Text{
									Common: ui.Common{Key: "name", Grow: 1},
									Spans:  []ui.Span{{T: cleanBucketTitle(b.Name, b.Window)}},
								},
								ui.Text{
									Common: ui.Common{Key: "reset", Title: resetTip},
									Spans:  []ui.Span{{T: resetShort, S: "muted mono"}},
									Wrap:   ui.WrapNone,
								},
							),
						},
						ui.Meter{
							Common: ui.Common{
								Key:   "meter",
								Tone:  quotaRemainingTone(rem),
								Title: tip,
							},
							Value: &rem,
							Size:  ui.SizeMD,
							Label: ui.Spans(ui.Span{T: pctText, S: "mono strong"}),
						},
					),
				})
			}

			body = append(body, ui.Col{
				Common:   ui.Common{Key: fmt.Sprintf("grp_%d", gi)},
				Gap:      ui.GapSM,
				Children: grpKids,
			})
		}
		if note := strings.TrimSpace(report.Description); note != "" {
			body = append(body,
				ui.Rule{Common: ui.Common{Key: "foot_rule"}},
				ui.Text{
					Common: ui.Common{Key: "foot_note"},
					Spans:  []ui.Span{{T: note, S: "dim"}},
					Wrap:   ui.WrapWord,
				},
			)
		}
	} else {
		msg := "No account quota information available (API-key sessions do not use account quota buckets)."
		if report != nil && report.Fallback != "" {
			msg = report.Fallback
		}
		if strings.Contains(msg, "\t") || strings.Count(msg, "\n") >= 2 {
			body = append(body, ui.Code{
				Common: ui.Common{Key: "fallback_code"},
				Lang:   "text",
				Text:   limitLines(msg, 60),
				Wrap:   true,
			})
		} else {
			body = append(body, ui.Text{
				Common: ui.Common{Key: "fallback_txt"},
				Spans:  []ui.Span{{T: msg, S: "muted"}},
				Wrap:   ui.WrapWord,
			})
		}
	}

	var metaRich ui.Rich
	if strings.TrimSpace(tierName) != "" {
		metaRich = ui.Spans(ui.Span{T: strings.TrimSpace(tierName), S: "muted"})
	}

	return ui.Card{
		Common:   ui.Common{Key: cardKey, Role: "tagy.notice.usage"},
		Icon:     ui.IconGauge,
		Head:     ui.Spans(ui.Span{T: "Account Quota Usage", S: "strong"}),
		Meta:     metaRich,
		End:      buildRefreshNoticeButton("Refresh account quota", refreshing, refreshing, onRefresh),
		Children: body,
	}
}

func buildLoadingNoticeCard(cardKey, role string, icon ui.IconName, title, meta, loadingMsg string) tern.Element {
	var metaRich ui.Rich
	if strings.TrimSpace(meta) != "" {
		metaRich = ui.Spans(ui.Span{T: strings.TrimSpace(meta), S: "muted"})
	}
	return ui.Card{
		Common: ui.Common{Key: cardKey, Role: role},
		Icon:   icon,
		Head:   ui.Spans(ui.Span{T: title, S: "strong"}),
		Meta:   metaRich,
		End: ui.Button{
			Common:   ui.Common{Key: "busy"},
			Text:     "Loading",
			Variant:  ui.ButtonQuiet,
			Size:     ui.SizeSM,
			Busy:     true,
			Disabled: ui.Off,
		},
		Children: ui.Nodes(
			ui.Row{
				Common: ui.Common{Key: "loading_row"},
				Align:  ui.AlignCenter,
				Gap:    ui.GapSM,
				Children: ui.Nodes(
					ui.Spinner{Common: ui.Common{Key: "sp", Tone: ui.ToneAccent}, Style: ui.SpinnerDots},
					ui.Shimmer{Common: ui.Common{Key: "msg"}, Text: loadingMsg},
				),
			},
		),
	}
}

func buildErrorNoticeCard(cardKey, role string, icon ui.IconName, title, errMsg string, onRetry func()) tern.Element {
	var endEl tern.Element
	if onRetry != nil {
		endEl = ui.Button{
			Common: ui.Common{
				Key:   "retry",
				Title: "Retry command",
				OnClick: func(*tern.Action) {
					onRetry()
				},
			},
			Text:    "Retry",
			Icon:    ui.IconRepeat,
			Variant: ui.ButtonQuiet,
			Size:    ui.SizeSM,
		}
	}
	return ui.Card{
		Common: ui.Common{Key: cardKey, Role: role, Tone: ui.ToneError},
		Icon:   icon,
		Head:   ui.Spans(ui.Span{T: title, S: "strong"}),
		End:    endEl,
		Children: ui.Nodes(
			ui.Text{
				Common: ui.Common{Key: "err_txt"},
				Spans:  []ui.Span{{T: errMsg, S: "error"}},
				Wrap:   ui.WrapWord,
			},
		),
	}
}

func (a *App) beginNoticeRefreshLocked(replaceItemID string, build func(itemID string) tern.Element) (string, bool) {
	if a.refreshingNotices == nil {
		a.refreshingNotices = make(map[string]bool)
	}
	if replaceItemID != "" && a.refreshingNotices[replaceItemID] {
		return "", false
	}
	itemID := a.appendOrReplaceNoticeLocked(replaceItemID, build)
	a.refreshingNotices[itemID] = true
	return itemID, true
}

func (a *App) finishNoticeRefreshLocked(itemID string, build func(itemID string) tern.Element) {
	if a.refreshingNotices != nil {
		delete(a.refreshingNotices, itemID)
	}
	for _, turn := range a.turns {
		for _, it := range turn.Items {
			if it.Kind == ItemNotice && it.ID == itemID {
				it.Notice = build(itemID)
				a.bumpViewCacheLocked()
				return
			}
		}
	}
}

// appendOrReplaceNoticeLocked inserts a rich native `tern-sdk` card directly into
// the transcript stream (zero modal bloat) or updates `replaceItemID` in place.
func (a *App) appendOrReplaceNoticeLocked(replaceItemID string, build func(itemID string) tern.Element) string {
	if replaceItemID != "" {
		for _, turn := range a.turns {
			for _, it := range turn.Items {
				if it.Kind == ItemNotice && it.ID == replaceItemID {
					it.Notice = build(replaceItemID)
					a.bumpViewCacheLocked()
					return replaceItemID
				}
			}
		}
	}

	a.seqCounter++
	itemID := fmt.Sprintf("notice_%d", a.seqCounter)
	item := &TurnItem{
		ID:        itemID,
		Kind:      ItemNotice,
		StartedAt: time.Now(),
		EndedAt:   time.Now(),
		Notice:    build(itemID),
	}

	if a.running && len(a.turns) > 0 {
		cur := a.turns[len(a.turns)-1]
		a.closeStreamingItemsLocked(cur, time.Now())
		cur.Items = append(cur.Items, item)
		a.pendingRevealID = "main." + cur.ID + "_r." + itemID
	} else {
		a.seqCounter++
		tid := fmt.Sprintf("t%d", a.seqCounter)
		a.turns = append(a.turns, &ConversationTurn{
			ID:    tid,
			Items: []*TurnItem{item},
		})
		a.pendingRevealID = "main." + tid + "_r." + itemID
	}
	a.bumpViewCacheLocked()
	return itemID
}

// execAgyCLI invokes a non-interactive `agy` subcommand through `Options.RunAgyCLI`
// (when provided by tests) or `pathutil`'s zero-window-flash hidden runner.
func (a *App) execAgyCLI(ctx context.Context, stdoutOnly bool, args ...string) ([]byte, error) {
	a.mu.Lock()
	runner := a.opts.RunAgyCLI
	bin := a.opts.AgyBinary
	cwd := a.cwd
	a.mu.Unlock()

	if runner != nil {
		return runner(ctx, cwd, args...)
	}
	if bin == "" {
		found, err := pathutil.FindAgy()
		if err != nil {
			return nil, err
		}
		bin = found
	}
	if stdoutOnly {
		out, err := pathutil.RunHiddenOutput(ctx, cwd, bin, args...)
		if err != nil && len(bytes.TrimSpace(out)) == 0 {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
				return exitErr.Stderr, err
			}
		}
		return out, err
	}
	return pathutil.RunHiddenCombinedOutput(ctx, cwd, bin, args...)
}

// StartAccountUsageLocked immediately mounts an inline loading (or busy-refreshing)
// `Account Quota Usage` card in 0ms under `a.mu` and fetches `agy usage --json`
// asynchronously, replacing the exact same notice item in place when complete.
func (a *App) StartAccountUsageLocked(replaceItemID string) string {
	tier := a.tierName
	var existing *UsageReport
	if replaceItemID != "" && a.usageReports != nil {
		existing = a.usageReports[replaceItemID]
	}
	now := time.Now()
	itemID, ok := a.beginNoticeRefreshLocked(replaceItemID, func(id string) tern.Element {
		if existing != nil {
			return buildUsageCardWithState(id, existing, tier, now, true, nil)
		}
		return buildLoadingNoticeCard(id, "tagy.notice.usage", ui.IconGauge, "Account Quota Usage", tier, "Fetching account quota…")
	})
	if !ok {
		return ""
	}
	go a.fetchAndReplaceAccountUsage(itemID)
	return itemID
}

const quotaCacheTTL = 60 * time.Second

func (a *App) storeLatestUsageLocked(report *UsageReport, now time.Time) {
	a.latestUsageAt = now
	if report == nil || len(report.Groups) == 0 {
		return
	}
	a.latestUsage = report
	if a.picker != nil && a.picker.ConfigID == "model" && !a.picker.Loading {
		selID := a.picker.selectedIDLocked(a.picker.VisibleIndices())
		a.picker.Columns = a.buildModelPickerColumnsLocked()
		a.picker.Items = a.buildConfigChoicesLocked("model")
		if selID != "" {
			for vi, idx := range a.picker.VisibleIndices() {
				if a.picker.Items[idx].ID == selID {
					a.picker.Sel = vi
					break
				}
			}
		}
	}
}

func (a *App) scheduleQuotaRefreshLocked(force bool) {
	now := time.Now()
	if a.exitRequested || a.authRequired || a.quotaInFlight || a.sessionID == "" {
		return
	}
	// Avoid shelling out to the host's live `agy usage --json` in synthetic ACP
	// unit tests that inject a fake backend without wiring `RunAgyCLI`.
	if a.opts.StartBackend != nil && a.opts.RunAgyCLI == nil {
		return
	}
	if !force && !a.latestUsageAt.IsZero() && now.Sub(a.latestUsageAt) < quotaCacheTTL {
		return
	}
	a.quotaInFlight = true
	go a.refreshQuotaCacheWorker()
}

// RefreshQuotaCacheAsync quietly updates `latestUsage` from `agy usage --json`,
// bounded by `quotaCacheTTL` unless force is true.
func (a *App) RefreshQuotaCacheAsync(force bool) {
	a.mu.Lock()
	a.scheduleQuotaRefreshLocked(force)
	a.mu.Unlock()
}

func (a *App) refreshQuotaCacheWorker() {
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()

	out, _ := a.execAgyCLI(ctx, true, "usage", "--json")
	report, parseErr := ParseUsageJSON(out)

	a.mu.Lock()
	a.quotaInFlight = false
	now := time.Now()
	updated := false
	if parseErr == nil && report != nil && len(report.Groups) > 0 && !a.exitRequested && !a.authRequired {
		a.storeLatestUsageLocked(report, now)
		updated = true
	} else {
		a.latestUsageAt = now
	}
	a.mu.Unlock()
	if updated {
		a.requestRedraw()
	}
}

func matchUsageGroupForModel(report *UsageReport, modelID, modelLabel string) *UsageGroup {
	if report == nil || len(report.Groups) == 0 {
		return nil
	}
	lowerModel := strings.ToLower(strings.TrimSpace(modelID + " " + modelLabel))
	cleanLabel := strings.ToLower(strings.TrimSpace(modelLabel))
	isThirdParty := strings.Contains(lowerModel, "claude") ||
		strings.Contains(lowerModel, "gpt") ||
		strings.Contains(lowerModel, "openai")
	isGeminiFamily := strings.Contains(lowerModel, "gemini") ||
		strings.Contains(lowerModel, "orchestrator")

	for i := range report.Groups {
		g := &report.Groups[i]
		hay := strings.ToLower(g.Name + " " + g.Description)
		switch {
		case isThirdParty:
			if strings.Contains(hay, "claude") || strings.Contains(hay, "gpt") || strings.Contains(hay, "3p") {
				return g
			}
		case isGeminiFamily:
			if strings.Contains(hay, "gemini") || strings.Contains(hay, "orchestrator") {
				return g
			}
		}
	}
	if cleanLabel != "" {
		for i := range report.Groups {
			g := &report.Groups[i]
			if strings.Contains(strings.ToLower(g.Description), cleanLabel) {
				return g
			}
		}
	}
	if lowerModel == "" || lowerModel == "auto" {
		return &report.Groups[0]
	}
	return nil
}

func extractQuotaWindowBuckets(g *UsageGroup) (fiveH, weekly *UsageBucket) {
	if g == nil {
		return nil, nil
	}
	for i := range g.Buckets {
		b := &g.Buckets[i]
		key := strings.ToLower(strings.TrimSpace(b.Window + " " + b.ID + " " + b.Name))
		switch {
		case fiveH == nil && (strings.Contains(key, "5h") || strings.Contains(key, "five hour") || strings.Contains(key, "5-hour")):
			fiveH = b
		case weekly == nil && strings.Contains(key, "week"):
			weekly = b
		}
	}
	return fiveH, weekly
}

func quotaPctInt(rem float64) int {
	clamped := max(0.0, min(1.0, rem))
	return int(math.Round(clamped * 100))
}

func quotaCompactTone(buckets ...*UsageBucket) ui.Tone {
	lowest := 1.0
	seen := false
	for _, b := range buckets {
		if b == nil {
			continue
		}
		rem := max(0.0, min(1.0, b.RemainingFraction))
		if !seen || rem < lowest {
			lowest = rem
			seen = true
		}
	}
	if !seen || lowest >= 0.25 {
		return ""
	}
	if lowest < 0.10 {
		return ui.ToneError
	}
	return ui.ToneWarning
}

func quotaFactRich(b *UsageBucket) ui.Rich {
	if b == nil {
		return ui.Spans(ui.Span{T: "—", S: "dim"})
	}
	rem := max(0.0, min(1.0, b.RemainingFraction))
	style := "muted"
	switch {
	case rem < 0.10:
		style = "error"
	case rem < 0.25:
		style = "warning"
	}
	return ui.Spans(ui.Span{T: fmt.Sprintf("%d%%", quotaPctInt(rem)), S: style})
}

func formatQuotaGroupSummary(g *UsageGroup, now time.Time) string {
	if g == nil {
		return ""
	}
	fiveH, weekly := extractQuotaWindowBuckets(g)
	var parts []string
	if fiveH != nil {
		s := fmt.Sprintf("5h %d%%", quotaPctInt(fiveH.RemainingFraction))
		if resetShort, _ := FormatQuotaResetWindow(fiveH.Window, fiveH.ResetTime, now); resetShort != "" && !strings.Contains(resetShort, "unused") {
			s += " (" + resetShort + ")"
		}
		parts = append(parts, s)
	}
	if weekly != nil {
		s := fmt.Sprintf("week %d%%", quotaPctInt(weekly.RemainingFraction))
		if resetShort, _ := FormatQuotaResetWindow(weekly.Window, weekly.ResetTime, now); resetShort != "" && !strings.Contains(resetShort, "unused") {
			s += " (" + resetShort + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " · ")
}

func (a *App) buildQuotaTooltipLocked(now time.Time) string {
	if a.latestUsage == nil || len(a.latestUsage.Groups) == 0 {
		return ""
	}
	var lines []string
	for i := range a.latestUsage.Groups {
		g := &a.latestUsage.Groups[i]
		summary := formatQuotaGroupSummary(g, now)
		if summary != "" {
			lines = append(lines, firstNonEmptyStr(g.Name, "Quota")+": "+summary)
		}
	}
	lines = append(lines, "Click to open & refresh /usage")
	return strings.Join(lines, "\n")
}

// ShowAccountUsage triggers an immediate inline loading state and asynchronously
// fetches `agy usage --json` without flashing any console window.
func (a *App) ShowAccountUsage(replaceItemID string) {
	a.mu.Lock()
	_, started := a.StartAccountUsageLocked(replaceItemID), true
	_ = started
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) fetchAndReplaceAccountUsage(itemID string) {
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()

	out, err := a.execAgyCLI(ctx, true, "usage", "--json")
	report, parseErr := ParseUsageJSON(out)

	a.mu.Lock()
	tier := a.tierName
	switch {
	case err != nil && (report == nil || (len(report.Groups) == 0 && report.Fallback == "")):
		msg := err.Error()
		if parseErr != nil && len(bytes.TrimSpace(out)) > 0 {
			msg = strings.TrimSpace(stripANSICodes(string(out)))
		}
		errLine := "Failed to fetch quota usage: " + truncateSingleLine(msg, 140)
		a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
			return buildErrorNoticeCard(id, "tagy.notice.usage", ui.IconGauge, "Account Quota Usage", errLine, func() {
				go a.ShowAccountUsage(id)
			})
		})
	case report == nil && parseErr != nil:
		errLine := "Failed to parse quota usage: " + parseErr.Error()
		a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
			return buildErrorNoticeCard(id, "tagy.notice.usage", ui.IconGauge, "Account Quota Usage", errLine, func() {
				go a.ShowAccountUsage(id)
			})
		})
	default:
		if a.usageReports == nil {
			a.usageReports = make(map[string]*UsageReport)
		}
		a.usageReports[itemID] = report
		now := time.Now()
		a.storeLatestUsageLocked(report, now)
		a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
			return buildUsageCardWithState(id, report, tier, now, false, func() {
				go a.ShowAccountUsage(id)
			})
		})
	}
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) findTailNoticeByRoleLocked(role string) string {
	for i := len(a.turns) - 1; i >= 0; i-- {
		t := a.turns[i]
		if t == nil {
			continue
		}
		for j := len(t.Items) - 1; j >= 0; j-- {
			it := t.Items[j]
			if it == nil {
				continue
			}
			if it.Kind != ItemNotice {
				return ""
			}
			if it.Notice != nil {
				if r, _ := it.Notice.Node().Props["role"].(string); r == role {
					return it.ID
				}
			}
			return ""
		}
	}
	return ""
}

// ShowContextCard renders a clean inline transcript `ui.Card` (`ui.Meter` + `ui.KV`)
// summarizing active session tokens, model, thinking level, mode, workspace, and skills
// without any modal overlay.
func (a *App) ShowContextCard() {
	a.mu.Lock()
	sid := firstNonEmptyStr(a.sessionID, "warming up…")
	sname := strings.TrimSpace(a.sessionName)
	modelText := firstNonEmptyStr(a.welcomeModel, a.modelLabel, "Auto")
	effortText := firstNonEmptyStr(a.effortLabel, "default")
	if _, hasTL := acp.FindConfig(a.configOpts, "thought_level"); len(a.configOpts) > 0 && !hasTL {
		effortText = "n/a"
	}
	modeText := firstNonEmptyStr(a.modeLabel, prettyModeName(a.modeValue), "Auto")
	wsDisp := pathutil.DisplayPath(a.cwd, "")
	addDirs := slices.Clone(a.opts.AddDirs)
	used, win, _ := a.effectiveContextUsageLocked()
	skillCount := len(a.localSkills)
	cmdCount := len(a.commands)
	userTurns := 0
	for _, t := range a.turns {
		if t.User != nil {
			userTurns++
		}
	}

	var kids []tern.Element
	if used > 0 && win > 0 {
		frac := min(1.0, float64(used)/float64(win))
		warn, bad := 0.75, 0.90
		kids = append(kids, ui.Meter{
			Common: ui.Common{
				Key:   "meter",
				Title: fmt.Sprintf("%s / %s tokens (%.1f%%)", formatWithCommas(used), formatWithCommas(win), frac*100),
			},
			Value:      &frac,
			Size:       ui.SizeMD,
			Thresholds: &ui.Thresholds{Warn: &warn, Bad: &bad},
			Label:      ui.Spans(ui.Span{T: fmt.Sprintf("%.1f%%", frac*100), S: "mono strong"}),
			Total:      ui.Spans(ui.Span{T: fmt.Sprintf("%s / %s tokens", formatWithCommas(used), compactContextLimit(win)), S: "muted mono"}),
		})
	}

	sessionVal := sid
	if sname != "" && sname != sid {
		sessionVal = truncateSingleLine(sname, 64) + " (" + sid + ")"
	}
	wsVal := wsDisp
	if len(addDirs) > 0 {
		var extra []string
		for _, d := range addDirs {
			extra = append(extra, pathutil.DisplayPath(d, a.cwd))
		}
		wsVal = fmt.Sprintf("%s (+%s)", wsDisp, strings.Join(extra, ", "))
	}
	tokenSummary := "Updated after first turn"
	if used > 0 && win > 0 {
		tokenSummary = fmt.Sprintf("%s / %s tokens", formatWithCommas(used), formatWithCommas(win))
	} else if used > 0 {
		tokenSummary = fmt.Sprintf("%s tokens", formatWithCommas(used))
	}

	pair := func(k, v, style string) ui.Pair {
		return ui.Pair{
			K: ui.Spans(ui.Span{T: k, S: "muted"}),
			V: ui.Spans(ui.Span{T: v, S: style}),
		}
	}
	kids = append(kids, ui.KV{
		Common: ui.Common{Key: "kv"},
		Layout: ui.KVGrid,
		Items: []ui.Pair{
			pair("Session", sessionVal, "mono"),
			pair("Model", modelText, "strong"),
			pair("Thinking Level", effortText, "mono"),
			pair("Agent Mode", modeText, ""),
			pair("Workspace", wsVal, "path"),
			pair("Context Usage", tokenSummary, "mono"),
			pair("Turns", fmt.Sprintf("%d", userTurns), "mono"),
			pair("Skills & Commands", fmt.Sprintf("%d local skills · %d session commands", skillCount, cmdCount), "muted"),
		},
	})

	replaceID := a.findTailNoticeByRoleLocked("tagy.notice.context")
	a.appendOrReplaceNoticeLocked(replaceID, func(id string) tern.Element {
		return ui.Card{
			Common: ui.Common{Key: id, Role: "tagy.notice.context"},
			Icon:   ui.IconLayers,
			Head:   ui.Spans(ui.Span{T: "Session Context", S: "strong"}),
			End: ui.Button{
				Common: ui.Common{
					Key:   "compact",
					Title: "Run /compact in agy acp to summarize history",
					OnClick: func(*tern.Action) {
						go a.SubmitPrompt("/compact")
					},
				},
				Text:    "Compact",
				Icon:    ui.IconSparkle,
				Variant: ui.ButtonQuiet,
				Size:    ui.SizeSM,
			},
			Children: kids,
		}
	})
	a.mu.Unlock()
	a.requestRedraw()
}

// OpenSkillsPicker mounts a native `ui.Picker` at the `Layer` root listing all
// discovered workspace, global, plugin, built-in, and ACP session skills.
// Selecting an item inserts `/<skill> ` into the composer and restores focus.
func (a *App) OpenSkillsPicker() {
	a.mu.Lock()
	cwd := a.cwd
	homeDir := a.opts.HomeDir
	a.mu.Unlock()

	skills := DiscoverLocalSkills(cwd, homeDir)

	a.mu.Lock()
	a.localSkills = skills
	localSet := make(map[string]bool, len(LocalUICommands))
	for _, c := range LocalUICommands {
		localSet[strings.ToLower(c.Name)] = true
	}

	seen := make(map[string]bool, len(skills)+len(a.commands))
	var choices []PickerChoice
	for _, sk := range skills {
		key := strings.ToLower(sk.Name)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		token := "/" + sk.Name + " "
		preview := fmt.Sprintf("### `/%s`\n\n- **Source**: `%s`\n- **Path**: `%s`\n\n%s",
			sk.Name, sk.Source, filepath.ToSlash(sk.Path), firstNonEmptyStr(sk.Description, "_No description_"))
		choices = append(choices, PickerChoice{
			ID:      sk.Name,
			Label:   "/" + sk.Name,
			Detail:  truncateSingleLine(sk.Description, 72),
			Badges:  []string{sk.Source},
			Preview: preview,
			OnPick: func() {
				a.insertTextIntoComposer(token)
			},
		})
	}

	for _, c := range a.commands {
		key := strings.ToLower(strings.TrimSpace(c.Name))
		if key == "" || seen[key] || localSet[key] {
			continue
		}
		seen[key] = true
		token := "/" + c.Name + " "
		preview := fmt.Sprintf("### `/%s`\n\n%s", c.Name, firstNonEmptyStr(c.Description, "_No description_"))
		choices = append(choices, PickerChoice{
			ID:      c.Name,
			Label:   "/" + c.Name,
			Detail:  truncateSingleLine(c.Description, 72),
			Badges:  []string{"session"},
			Preview: preview,
			OnPick: func() {
				a.insertTextIntoComposer(token)
			},
		})
	}

	menu := &PickerMenu{
		Title:       "Agent Skills",
		Subtitle:    fmt.Sprintf("%d available · Enter inserts into composer", len(choices)),
		Icon:        ui.IconSparkle,
		Size:        ui.SizeLG,
		Layout:      ui.LayoutCards,
		Placeholder: "Search skills…",
		Noun:        "skills",
		Items:       choices,
	}
	a.closeTransientPanelsLocked()
	a.picker = menu
	a.mu.Unlock()
	a.requestRedraw()
}

// ReloadLocalSkills rescans workspace, global, plugin, and built-in `SKILL.md` files.
func (a *App) ReloadLocalSkills() {
	a.mu.Lock()
	cwd := a.cwd
	homeDir := a.opts.HomeDir
	a.mu.Unlock()

	skills := DiscoverLocalSkills(cwd, homeDir)
	a.mu.Lock()
	a.localSkills = skills
	a.mu.Unlock()
	a.pushToast("success", fmt.Sprintf("Reloaded %d Agent Skills", len(skills)))
}

// MCPServerEntry represents one configured MCP server parsed from `agy mcp list`.
type MCPServerEntry struct {
	Name    string
	Type    string
	Status  string
	Enabled bool
	Target  string
}

// ParseMCPListOutput parses the tabular output of `agy mcp list`, supporting
// both the 4-column (`NAME TYPE STATUS COMMAND/URL`) format emitted by current
// `agy` builds and 3-column (`NAME STATUS COMMAND`) variants. Returns ok=true
// for valid empty or tabular server lists and ok=false for non-list responses.
func ParseMCPListOutput(raw string) ([]MCPServerEntry, bool) {
	cleaned := strings.TrimSpace(stripANSICodes(raw))
	if cleaned == "" {
		return nil, true
	}

	var lines []string
	for _, rawLine := range strings.Split(cleaned, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || isTableDividerLine(line) {
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return nil, true
	}
	if len(lines) == 1 {
		lower := strings.ToLower(lines[0])
		if strings.HasPrefix(lower, "no ") && (strings.Contains(lower, "mcp") || strings.Contains(lower, "server")) {
			return nil, true
		}
		return nil, false
	}

	nameIdx, typeIdx, statusIdx, targetIdx := 0, -1, 1, 2
	expectedCols := 3
	dataLines := lines

	headerCols := splitCLIColumns(lines[0])
	if looksLikeCLIHeaderRow(headerCols) {
		nameIdx, typeIdx, statusIdx, targetIdx = -1, -1, -1, -1
		for i, col := range headerCols {
			switch strings.ToLower(strings.TrimSpace(col)) {
			case "name", "server", "id":
				if nameIdx < 0 {
					nameIdx = i
				}
			case "type", "transport":
				if typeIdx < 0 {
					typeIdx = i
				}
			case "status", "state":
				if statusIdx < 0 {
					statusIdx = i
				}
			case "command/url", "command", "url", "target", "endpoint", "details":
				if targetIdx < 0 {
					targetIdx = i
				}
			}
		}
		if nameIdx < 0 {
			return nil, false
		}
		expectedCols = len(headerCols)
		dataLines = lines[1:]
		if len(dataLines) == 0 {
			return nil, true
		}
	} else {
		// Headerless fallback: accept only when the first row looks like a valid server row.
		firstCols := splitCLIColumns(lines[0])
		if len(firstCols) < 2 {
			return nil, false
		}
		if len(firstCols) >= 4 && isKnownMCPTransport(firstCols[1]) {
			nameIdx, typeIdx, statusIdx, targetIdx = 0, 1, 2, 3
			expectedCols = 4
		} else if _, isStatus := cliStatusBadgeTone(firstCols[1]); isStatus {
			nameIdx, typeIdx, statusIdx, targetIdx = 0, -1, 1, 2
			expectedCols = 3
		} else {
			return nil, false
		}
	}

	entries := make([]MCPServerEntry, 0, len(dataLines))
	for _, line := range dataLines {
		cols := splitCLIFixedColumns(line, expectedCols)
		if nameIdx >= len(cols) {
			continue
		}
		name := strings.TrimSpace(cols[nameIdx])
		if name == "" {
			continue
		}
		var typ, status, target string
		if typeIdx >= 0 && typeIdx < len(cols) {
			typ = strings.TrimSpace(cols[typeIdx])
		}
		if statusIdx >= 0 && statusIdx < len(cols) {
			status = strings.TrimSpace(cols[statusIdx])
		}
		if targetIdx >= 0 && targetIdx < len(cols) {
			target = strings.TrimSpace(cols[targetIdx])
		}
		entries = append(entries, MCPServerEntry{
			Name:    name,
			Type:    typ,
			Status:  status,
			Enabled: isMCPEntryEnabled(status),
			Target:  target,
		})
	}
	if len(entries) == 0 {
		return nil, false
	}
	return entries, true
}

func isKnownMCPTransport(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "stdio", "http", "https", "sse", "streamable-http", "ws":
		return true
	}
	return false
}

func isMCPEntryEnabled(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "disabled", "inactive", "stopped", "off":
		return false
	default:
		return true
	}
}

func splitCLIFixedColumns(line string, expectedCols int) []string {
	if expectedCols <= 1 {
		return []string{strings.TrimSpace(line)}
	}
	if strings.Contains(line, "\t") {
		var cols []string
		for _, p := range strings.Split(line, "\t") {
			if t := strings.TrimSpace(p); t != "" {
				cols = append(cols, t)
			}
		}
		if len(cols) >= 2 {
			return collapseTrailingCols(cols, expectedCols, " ")
		}
	}
	if strings.Contains(line, "│") || strings.Contains(line, "|") {
		sep := "|"
		if strings.Contains(line, "│") {
			sep = "│"
		}
		var cols []string
		for _, p := range strings.Split(line, sep) {
			if t := strings.TrimSpace(p); t != "" {
				cols = append(cols, t)
			}
		}
		if len(cols) >= 2 {
			return collapseTrailingCols(cols, expectedCols, " ")
		}
	}

	// Parse tabwriter-style columns separated by 2+ spaces, preserving the entire
	// final column verbatim (including single or multiple spaces inside commands).
	var cols []string
	n := len(line)
	pos := 0
	for len(cols) < expectedCols-1 {
		for pos < n && line[pos] == ' ' {
			pos++
		}
		if pos >= n {
			break
		}
		start := pos
		spaces := 0
		foundSep := false
		for pos < n {
			if line[pos] == ' ' {
				spaces++
				if spaces >= 2 {
					cols = append(cols, strings.TrimSpace(line[start:pos-spaces+1]))
					pos++
					foundSep = true
					break
				}
			} else {
				spaces = 0
			}
			pos++
		}
		if !foundSep {
			cols = append(cols, strings.TrimSpace(line[start:]))
			return cols
		}
	}
	for pos < n && line[pos] == ' ' {
		pos++
	}
	if pos < n {
		cols = append(cols, strings.TrimSpace(line[pos:]))
	}
	if len(cols) < expectedCols-1 {
		// Fallback when tight column widths leave only a single space between leading columns.
		return splitWhitespacePrefixCols(line, expectedCols)
	}
	return cols
}

func splitWhitespacePrefixCols(line string, expectedCols int) []string {
	var cols []string
	rest := strings.TrimSpace(line)
	for len(cols) < expectedCols-1 && rest != "" {
		idx := strings.IndexAny(rest, " \t")
		if idx < 0 {
			cols = append(cols, rest)
			return cols
		}
		cols = append(cols, rest[:idx])
		rest = strings.TrimSpace(rest[idx:])
	}
	if rest != "" {
		cols = append(cols, rest)
	}
	return cols
}

func collapseTrailingCols(cols []string, maxCols int, joiner string) []string {
	if len(cols) <= maxCols {
		return cols
	}
	out := make([]string, maxCols)
	copy(out, cols[:maxCols-1])
	out[maxCols-1] = strings.Join(cols[maxCols-1:], joiner)
	return out
}

// StartMCPCardLocked immediately mounts an inline loading card in 0ms and runs
// `agy mcp <args>` (defaulting to `agy mcp list`) in the background.
func (a *App) StartMCPCardLocked(rawArgs string) string {
	return a.StartMCPCardWithReplaceLocked("", rawArgs)
}

// StartMCPCardWithReplaceLocked mounts or replaces an inline MCP card in place
// and executes `agy mcp <args>` asynchronously.
func (a *App) StartMCPCardWithReplaceLocked(replaceItemID, rawArgs string) string {
	itemID, ok := a.beginNoticeRefreshLocked(replaceItemID, func(id string) tern.Element {
		return buildLoadingNoticeCard(id, "tagy.notice.cli", ui.IconPlug, "MCP Servers", "", "Querying configured MCP servers…")
	})
	if !ok {
		return ""
	}
	go a.fetchAndReplaceMCPCard(itemID, rawArgs)
	return itemID
}

// ShowMCPCard executes `agy mcp <args>` (defaulting to `agy mcp list`) and renders
// an inline transcript card with immediate loading feedback.
func (a *App) ShowMCPCard(rawArgs string) {
	a.mu.Lock()
	a.StartMCPCardLocked(rawArgs)
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) fetchAndReplaceMCPCard(itemID, rawArgs string) {
	fields, parseErr := splitCommandArgs(rawArgs)
	if parseErr != nil {
		a.mu.Lock()
		a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
			return buildErrorNoticeCard(id, "tagy.notice.cli", ui.IconPlug, "MCP Servers", "Invalid /mcp arguments: "+parseErr.Error(), func() {
				a.mu.Lock()
				a.StartMCPCardWithReplaceLocked(id, "")
				a.mu.Unlock()
				a.requestRedraw()
			})
		})
		a.mu.Unlock()
		a.requestRedraw()
		return
	}

	isList := len(fields) == 0 || (len(fields) == 1 && strings.EqualFold(fields[0], "list"))
	if isList {
		ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
		defer cancel()

		out, err := a.execAgyCLI(ctx, false, "mcp", "list")
		cleaned := strings.TrimSpace(stripANSICodes(string(out)))
		if err == nil {
			if entries, ok := ParseMCPListOutput(cleaned); ok {
				a.renderMCPListCardInto(itemID, entries)
				return
			}
		}
		if err != nil && cleaned == "" {
			errText := fmt.Sprintf("Failed to run agy mcp list: %v", err)
			a.mu.Lock()
			a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
				return buildErrorNoticeCard(id, "tagy.notice.cli", ui.IconPlug, "MCP Servers", errText, func() {
					a.mu.Lock()
					a.StartMCPCardWithReplaceLocked(id, "")
					a.mu.Unlock()
					a.requestRedraw()
				})
			})
			a.mu.Unlock()
			a.requestRedraw()
			return
		}
		a.renderInfoResultInto(itemID, "MCP Servers", ui.IconPlug, "No MCP servers configured.", cleaned, err, func(id string) {
			a.mu.Lock()
			a.StartMCPCardWithReplaceLocked(id, "")
			a.mu.Unlock()
			a.requestRedraw()
		})
		return
	}

	cliArgs := append([]string{"mcp"}, fields...)
	// For mutating subcommands (`add`, `remove`, `enable`, `disable`), Refresh
	// loads the current server list instead of re-running the mutation.
	refreshArgs := ""
	switch strings.ToLower(fields[0]) {
	case "add", "remove", "enable", "disable":
		refreshArgs = ""
	default:
		refreshArgs = rawArgs
	}
	a.runAgyInfoCardWithRefreshInto(itemID, "MCP Servers", ui.IconPlug, "No MCP servers configured.", cliArgs, func(id string) {
		a.mu.Lock()
		a.StartMCPCardWithReplaceLocked(id, refreshArgs)
		a.mu.Unlock()
		a.requestRedraw()
	})
}

func (a *App) renderMCPListCardInto(itemID string, entries []MCPServerEntry) {
	snapshot := slices.Clone(entries)
	a.mu.Lock()
	a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
		return buildMCPListCard(id, snapshot, false, "",
			func() {
				a.refreshMCPListInPlace(id, snapshot)
			},
			func(serverName string, enable bool) {
				a.toggleMCPServerInPlace(id, snapshot, serverName, enable)
			},
		)
	})
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) refreshMCPListInPlace(itemID string, current []MCPServerEntry) {
	a.mu.Lock()
	rid, ok := a.beginNoticeRefreshLocked(itemID, func(id string) tern.Element {
		return buildMCPListCard(id, current, true, "", nil, nil)
	})
	a.mu.Unlock()
	if !ok {
		return
	}
	a.requestRedraw()
	go a.fetchAndReplaceMCPCard(rid, "")
}

func (a *App) toggleMCPServerInPlace(itemID string, current []MCPServerEntry, serverName string, enable bool) {
	a.mu.Lock()
	rid, ok := a.beginNoticeRefreshLocked(itemID, func(id string) tern.Element {
		return buildMCPListCard(id, current, true, serverName, nil, nil)
	})
	a.mu.Unlock()
	if !ok {
		return
	}
	a.requestRedraw()

	go func() {
		action := "disable"
		pastVerb := "Disabled"
		if enable {
			action = "enable"
			pastVerb = "Enabled"
		}
		ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
		out, err := a.execAgyCLI(ctx, false, "mcp", action, serverName)
		cancel()

		if err != nil {
			msg := strings.TrimSpace(stripANSICodes(string(out)))
			if msg == "" {
				msg = err.Error()
			}
			a.pushToast("error", fmt.Sprintf("Failed to %s MCP server %s: %s", action, serverName, truncateSingleLine(msg, 120)))
		} else {
			a.pushToast("success", fmt.Sprintf("%s MCP server %s", pastVerb, serverName))
		}
		a.fetchAndReplaceMCPCard(rid, "")
	}()
}

func buildMCPListCard(cardKey string, entries []MCPServerEntry, refreshing bool, busyTarget string, onRefresh func(), onToggle func(name string, enable bool)) tern.Element {
	enabledCount := 0
	for _, srv := range entries {
		if srv.Enabled {
			enabledCount++
		}
	}
	meta := fmt.Sprintf("%d configured", len(entries))
	if len(entries) > 0 {
		meta = fmt.Sprintf("%d configured · %d enabled", len(entries), enabledCount)
	}

	var body []tern.Element
	if len(entries) == 0 {
		body = append(body, ui.Text{
			Common: ui.Common{Key: "empty"},
			Spans:  []ui.Span{{T: "No MCP servers configured.", S: "muted"}},
		})
	} else {
		for i, srv := range entries {
			if i > 0 {
				body = append(body, ui.Rule{Common: ui.Common{Key: fmt.Sprintf("rule_%d", i)}})
			}
			srvName := srv.Name
			statusText := firstNonEmptyStr(srv.Status, "enabled")
			if !srv.Enabled && srv.Status == "" {
				statusText = "disabled"
			}
			statusTone, okTone := cliStatusBadgeTone(statusText)
			if !okTone {
				if srv.Enabled {
					statusTone = ui.ToneSuccess
				} else {
					statusTone = ui.ToneMuted
				}
			}

			headKids := []tern.Element{
				ui.Text{
					Common: ui.Common{Key: "name"},
					Spans:  []ui.Span{{T: srvName, S: "mono strong"}},
					Wrap:   ui.WrapNone,
				},
			}
			if srv.Type != "" {
				headKids = append(headKids, ui.Badge{
					Common: ui.Common{Key: "type", Tone: ui.ToneInfo},
					Text:   srv.Type,
				})
			}
			headKids = append(headKids, ui.Badge{
				Common: ui.Common{Key: "status", Tone: statusTone},
				Text:   statusText,
			})

			body = append(body, buildToggleableNoticeRow(
				fmt.Sprintf("mcp_%d_%s", i, sanitizeKey(srvName)),
				"",
				headKids,
				srv.Target,
				"dim mono",
				srv.Enabled,
				"MCP server",
				srvName,
				refreshing,
				busyTarget,
				onToggle,
			))
		}
	}

	return ui.Card{
		Common:   ui.Common{Key: cardKey, Role: "tagy.notice.cli"},
		Icon:     ui.IconPlug,
		Head:     ui.Spans(ui.Span{T: "MCP Servers", S: "strong"}),
		Meta:     ui.Spans(ui.Span{T: meta, S: "muted"}),
		End:      buildRefreshNoticeButton("Refresh MCP servers", refreshing && busyTarget == "", refreshing, onRefresh),
		Children: body,
	}
}

type agyPluginListEntry struct {
	Name    string   `json:"name"`
	Enabled bool     `json:"enabled"`
	Version string   `json:"version"`
	Source  string   `json:"source"`
	Path    string   `json:"path"`
	Skills  []string `json:"skills"`
}

// StartPluginCardLocked immediately mounts an inline loading card in 0ms and runs
// `agy plugin` in the background, swapping the card in place on completion.
func (a *App) StartPluginCardLocked(rawArgs string) string {
	return a.StartPluginCardWithReplaceLocked("", rawArgs)
}

// StartPluginCardWithReplaceLocked mounts or replaces an inline plugin card in
// place and runs `agy plugin <args>` asynchronously.
func (a *App) StartPluginCardWithReplaceLocked(replaceItemID, rawArgs string) string {
	itemID, ok := a.beginNoticeRefreshLocked(replaceItemID, func(id string) tern.Element {
		return buildLoadingNoticeCard(id, "tagy.notice.plugins", ui.IconPuzzle, "Installed Plugins", "", "Loading installed plugins…")
	})
	if !ok {
		return ""
	}
	go a.fetchAndReplacePluginCard(itemID, rawArgs)
	return itemID
}

// ShowPluginCard executes `agy plugin list --json` (or forwards management subcommands
// like `enable` / `disable` / `install`) and renders an interactive inline card.
func (a *App) ShowPluginCard(rawArgs string) {
	a.mu.Lock()
	a.StartPluginCardLocked(rawArgs)
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) fetchAndReplacePluginCard(itemID, rawArgs string) {
	fields, parseErr := splitCommandArgs(rawArgs)
	if parseErr != nil {
		a.mu.Lock()
		a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
			return buildErrorNoticeCard(id, "tagy.notice.plugins", ui.IconPuzzle, "Installed Plugins", "Invalid /plugin arguments: "+parseErr.Error(), func() {
				a.mu.Lock()
				a.StartPluginCardWithReplaceLocked(id, "")
				a.mu.Unlock()
				a.requestRedraw()
			})
		})
		a.mu.Unlock()
		a.requestRedraw()
		return
	}

	isList := len(fields) == 0 || (len(fields) == 1 && strings.EqualFold(fields[0], "list"))

	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()

	if isList {
		out, err := a.execAgyCLI(ctx, true, "plugin", "list", "--json")
		if err == nil {
			var entries []agyPluginListEntry
			if json.Unmarshal(bytes.TrimSpace(out), &entries) == nil {
				a.renderPluginListCardInto(itemID, entries)
				return
			}
		}
	}

	if len(fields) == 0 {
		fields = []string{"list"}
	}
	cliArgs := append([]string{"plugin"}, fields...)
	refreshArgs := ""
	switch strings.ToLower(fields[0]) {
	case "enable", "disable", "install", "uninstall", "import":
		refreshArgs = ""
	default:
		refreshArgs = rawArgs
	}
	a.runAgyInfoCardWithRefreshInto(itemID, "Installed Plugins", ui.IconPuzzle, "No plugins installed.", cliArgs, func(id string) {
		a.mu.Lock()
		a.StartPluginCardWithReplaceLocked(id, refreshArgs)
		a.mu.Unlock()
		a.requestRedraw()
	})

	switch strings.ToLower(fields[0]) {
	case "enable", "disable", "install", "uninstall", "import":
		a.reloadLocalSkillsSilent()
	}
}

func (a *App) reloadLocalSkillsSilent() {
	a.mu.Lock()
	cwd, homeDir := a.cwd, a.opts.HomeDir
	a.mu.Unlock()
	skills := DiscoverLocalSkills(cwd, homeDir)
	a.mu.Lock()
	a.localSkills = skills
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) renderPluginListCardInto(itemID string, entries []agyPluginListEntry) {
	snapshot := slices.Clone(entries)
	a.mu.Lock()
	a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
		return buildPluginListCard(id, snapshot, false, "",
			func() {
				a.refreshPluginListInPlace(id, snapshot)
			},
			func(pluginName string, enable bool) {
				a.togglePluginInPlace(id, snapshot, pluginName, enable)
			},
		)
	})
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) refreshPluginListInPlace(itemID string, current []agyPluginListEntry) {
	a.mu.Lock()
	rid, ok := a.beginNoticeRefreshLocked(itemID, func(id string) tern.Element {
		return buildPluginListCard(id, current, true, "", nil, nil)
	})
	a.mu.Unlock()
	if !ok {
		return
	}
	a.requestRedraw()
	go func() {
		a.fetchAndReplacePluginCard(rid, "")
		a.reloadLocalSkillsSilent()
	}()
}

func (a *App) togglePluginInPlace(itemID string, current []agyPluginListEntry, pluginName string, enable bool) {
	a.mu.Lock()
	rid, ok := a.beginNoticeRefreshLocked(itemID, func(id string) tern.Element {
		return buildPluginListCard(id, current, true, pluginName, nil, nil)
	})
	a.mu.Unlock()
	if !ok {
		return
	}
	a.requestRedraw()

	go func() {
		action := "disable"
		pastVerb := "Disabled"
		if enable {
			action = "enable"
			pastVerb = "Enabled"
		}
		ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
		out, err := a.execAgyCLI(ctx, false, "plugin", action, pluginName)
		cancel()

		if err != nil {
			msg := strings.TrimSpace(stripANSICodes(string(out)))
			if msg == "" {
				msg = err.Error()
			}
			a.pushToast("error", fmt.Sprintf("Failed to %s plugin %s: %s", action, pluginName, truncateSingleLine(msg, 120)))
		} else {
			a.pushToast("success", fmt.Sprintf("%s plugin %s", pastVerb, pluginName))
		}
		a.reloadLocalSkillsSilent()
		a.fetchAndReplacePluginCard(rid, "")
	}()
}

func buildPluginListCard(cardKey string, entries []agyPluginListEntry, refreshing bool, busyTarget string, onRefresh func(), onToggle func(name string, enable bool)) tern.Element {
	enabledCount := 0
	for _, p := range entries {
		if p.Enabled {
			enabledCount++
		}
	}
	meta := fmt.Sprintf("%d installed", len(entries))
	if len(entries) > 0 {
		meta = fmt.Sprintf("%d installed · %d enabled", len(entries), enabledCount)
	}

	var body []tern.Element
	if len(entries) == 0 {
		body = append(body, ui.Text{
			Common: ui.Common{Key: "empty"},
			Spans:  []ui.Span{{T: "No plugins installed.", S: "muted"}},
		})
	} else {
		for i, p := range entries {
			if i > 0 {
				body = append(body, ui.Rule{Common: ui.Common{Key: fmt.Sprintf("rule_%d", i)}})
			}
			pluginName := p.Name
			statusText := "disabled"
			statusTone := ui.ToneMuted
			if p.Enabled {
				statusText = "enabled"
				statusTone = ui.ToneSuccess
			}

			headKids := []tern.Element{
				ui.Text{
					Common: ui.Common{Key: "name"},
					Spans:  []ui.Span{{T: pluginName, S: "mono strong"}},
					Wrap:   ui.WrapNone,
				},
				ui.Badge{
					Common: ui.Common{Key: "status", Tone: statusTone},
					Text:   statusText,
				},
			}
			if ver := strings.TrimSpace(p.Version); ver != "" {
				headKids = append(headKids, ui.Text{
					Common: ui.Common{Key: "ver"},
					Spans:  []ui.Span{{T: ver, S: "dim mono"}},
					Wrap:   ui.WrapNone,
				})
			}
			if src := strings.TrimSpace(p.Source); src != "" {
				headKids = append(headKids, ui.Text{
					Common: ui.Common{Key: "src"},
					Spans:  []ui.Span{{T: "· " + src, S: "muted"}},
					Wrap:   ui.WrapNone,
				})
			}

			detail := ""
			if len(p.Skills) > 0 {
				detail = "skills: " + strings.Join(p.Skills, ", ")
			}
			body = append(body, buildToggleableNoticeRow(
				fmt.Sprintf("plugin_%d_%s", i, sanitizeKey(pluginName)),
				p.Path,
				headKids,
				detail,
				"dim",
				p.Enabled,
				"plugin",
				pluginName,
				refreshing,
				busyTarget,
				onToggle,
			))
		}
	}

	return ui.Card{
		Common:   ui.Common{Key: cardKey, Role: "tagy.notice.plugins"},
		Icon:     ui.IconPuzzle,
		Head:     ui.Spans(ui.Span{T: "Installed Plugins", S: "strong"}),
		Meta:     ui.Spans(ui.Span{T: meta, S: "muted"}),
		End:      buildRefreshNoticeButton("Refresh installed plugins", refreshing && busyTarget == "", refreshing, onRefresh),
		Children: body,
	}
}

func buildToggleableNoticeRow(
	rowKey, rowTitle string,
	headKids []tern.Element,
	detail, detailStyle string,
	enabled bool,
	noun, targetName string,
	refreshing bool,
	busyTarget string,
	onToggle func(name string, enable bool),
) tern.Element {
	infoKids := []tern.Element{
		ui.Row{
			Common:   ui.Common{Key: "head"},
			Align:    ui.AlignCenter,
			Gap:      ui.GapXS,
			Wrap:     true,
			Children: headKids,
		},
	}
	if strings.TrimSpace(detail) != "" {
		infoKids = append(infoKids, ui.Text{
			Common: ui.Common{Key: "detail"},
			Spans:  []ui.Span{{T: detail, S: detailStyle}},
			Wrap:   ui.WrapWord,
		})
	}

	nextEnable := !enabled
	toggleText := "Disable"
	toggleVariant := ui.ButtonQuiet
	toggleTitle := fmt.Sprintf("Disable %s %s", noun, targetName)
	if !enabled {
		toggleText = "Enable"
		toggleVariant = ui.ButtonDefault
		toggleTitle = fmt.Sprintf("Enable %s %s", noun, targetName)
	}
	isRowBusy := busyTarget != "" && busyTarget == targetName
	var toggleClick func(*tern.Action)
	var toggleDisabled ui.Disabled
	if refreshing || isRowBusy || onToggle == nil {
		toggleDisabled = ui.Off
	} else {
		toggleClick = func(*tern.Action) {
			onToggle(targetName, nextEnable)
		}
	}

	return ui.Row{
		Common: ui.Common{
			Key:   rowKey,
			Role:  "tagy.notice.item",
			Title: rowTitle,
		},
		Align: ui.AlignCenter,
		Gap:   ui.GapSM,
		Children: ui.Nodes(
			ui.Col{
				Common:   ui.Common{Key: "info", Grow: 1},
				Gap:      ui.GapNone,
				Children: infoKids,
			},
			ui.Button{
				Common: ui.Common{
					Key:     "toggle",
					Title:   toggleTitle,
					OnClick: toggleClick,
				},
				Text:     toggleText,
				Variant:  toggleVariant,
				Size:     ui.SizeSM,
				Busy:     isRowBusy,
				Disabled: toggleDisabled,
			},
		),
	}
}

func buildRefreshNoticeButton(title string, busy bool, disabled bool, onRefresh func()) tern.Element {
	if onRefresh == nil && !busy && !disabled {
		return nil
	}
	label := "Refresh"
	if busy {
		label = "Refreshing"
	}
	var dis ui.Disabled
	var click func(*tern.Action)
	if busy || disabled || onRefresh == nil {
		dis = ui.Off
	} else {
		click = func(*tern.Action) {
			onRefresh()
		}
	}
	return ui.Button{
		Common: ui.Common{
			Key:     "refresh",
			Title:   title,
			OnClick: click,
		},
		Text:     label,
		Icon:     ui.IconRepeat,
		Variant:  ui.ButtonQuiet,
		Size:     ui.SizeSM,
		Busy:     busy,
		Disabled: dis,
	}
}

// StartAgentsCardLocked immediately mounts an inline loading card in 0ms and runs
// `agy agents` via `pathutil` (strictly zero disk polling) in the background.
func (a *App) StartAgentsCardLocked(rawArgs string) string {
	cliArgs := append([]string{"agents"}, strings.Fields(rawArgs)...)
	itemID, ok := a.beginNoticeRefreshLocked("", func(id string) tern.Element {
		return buildLoadingNoticeCard(id, "tagy.notice.cli", ui.IconUsers, "Available Agents", "", "Loading configured agents…")
	})
	if !ok {
		return ""
	}
	go a.runAgyInfoCardInto(itemID, "Available Agents", ui.IconUsers, "No custom agents configured.", cliArgs...)
	return itemID
}

// ShowAgentsCard runs `agy agents` via `pathutil` (strictly zero disk polling)
// and renders an inline transcript card with immediate loading feedback.
func (a *App) ShowAgentsCard(rawArgs string) {
	a.mu.Lock()
	a.StartAgentsCardLocked(rawArgs)
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) runAgyInfoCardInto(itemID, title string, icon ui.IconName, emptyMsg string, cliArgs ...string) {
	a.runAgyInfoCardWithRefreshInto(itemID, title, icon, emptyMsg, cliArgs, nil)
}

func (a *App) runAgyInfoCardWithRefreshInto(itemID, title string, icon ui.IconName, emptyMsg string, cliArgs []string, onRefresh func(id string)) {
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()

	out, err := a.execAgyCLI(ctx, false, cliArgs...)
	cleaned := strings.TrimSpace(stripANSICodes(string(out)))

	if err != nil && cleaned == "" {
		errText := fmt.Sprintf("Failed to run agy %s: %v", strings.Join(cliArgs, " "), err)
		argsCopy := slices.Clone(cliArgs)
		a.mu.Lock()
		a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
			return buildErrorNoticeCard(id, "tagy.notice.cli", icon, title, errText, func() {
				if onRefresh != nil {
					onRefresh(id)
					return
				}
				a.mu.Lock()
				rid, ok := a.beginNoticeRefreshLocked(id, func(cid string) tern.Element {
					return buildLoadingNoticeCard(cid, "tagy.notice.cli", icon, title, "", "Retrying…")
				})
				a.mu.Unlock()
				if ok {
					a.requestRedraw()
					go a.runAgyInfoCardWithRefreshInto(rid, title, icon, emptyMsg, argsCopy, nil)
				}
			})
		})
		a.mu.Unlock()
		a.requestRedraw()
		return
	}

	a.renderInfoResultInto(itemID, title, icon, emptyMsg, cleaned, err, onRefresh)
}

func (a *App) renderInfoResultInto(itemID, title string, icon ui.IconName, emptyMsg, cleaned string, cmdErr error, onRefresh func(id string)) {
	var body tern.Element
	var metaRich ui.Rich
	tone := ui.Tone("")

	switch {
	case cmdErr != nil:
		tone = ui.ToneWarning
		body = ui.Code{
			Common: ui.Common{Key: "err_out"},
			Lang:   "text",
			Text:   limitLines(cleaned, 80),
			Wrap:   true,
		}
	case cleaned == "" || strings.HasPrefix(strings.ToLower(cleaned), "no "):
		msg := firstNonEmptyStr(cleaned, emptyMsg)
		body = ui.Text{
			Common: ui.Common{Key: "empty"},
			Spans:  []ui.Span{{T: msg, S: "muted"}},
			Wrap:   ui.WrapWord,
		}
	default:
		if tbl, count, ok := buildCLITableElement(cleaned); ok {
			noun := "entries"
			if count == 1 {
				noun = "entry"
			}
			metaRich = ui.Spans(ui.Span{T: fmt.Sprintf("%d %s", count, noun), S: "muted"})
			body = tbl
		} else if !strings.Contains(cleaned, "\n") && len(cleaned) <= 140 {
			body = ui.Text{
				Common: ui.Common{Key: "txt"},
				Spans:  []ui.Span{{T: cleaned}},
				Wrap:   ui.WrapWord,
			}
		} else {
			body = ui.Code{
				Common: ui.Common{Key: "out"},
				Lang:   "text",
				Text:   limitLines(cleaned, 100),
				Wrap:   true,
			}
		}
	}

	a.mu.Lock()
	a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
		var endEl tern.Element
		if onRefresh != nil {
			endEl = buildRefreshNoticeButton("Refresh "+title, false, false, func() {
				onRefresh(id)
			})
		}
		return ui.Card{
			Common:   ui.Common{Key: id, Role: "tagy.notice.cli", Tone: tone},
			Icon:     icon,
			Head:     ui.Spans(ui.Span{T: title, S: "strong"}),
			Meta:     metaRich,
			End:      endEl,
			Children: ui.Nodes(body),
		}
	})
	a.mu.Unlock()
	a.requestRedraw()
}

const (
	diffModeAll      = "all"
	diffModeStaged   = "staged"
	diffModeUnstaged = "unstaged"
	diffModeCustom   = "custom"
)

// WorkspaceDiffSpec describes a validated, tokenized `/diff [args]` query.
type WorkspaceDiffSpec struct {
	Mode        string
	RawArgs     string
	GitArgs     []string
	Label       string
	Custom      bool
	ShowUntrack bool
}

// ParseWorkspaceDiffArgs tokenizes and validates user-supplied `/diff [args]`
// without invoking any shell, rejecting flags that write files or invoke
// external commands.
func ParseWorkspaceDiffArgs(rawArgs string) (WorkspaceDiffSpec, error) {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" {
		return WorkspaceDiffSpec{
			Mode:        diffModeAll,
			Label:       "All",
			ShowUntrack: true,
		}, nil
	}
	tokens, err := splitCommandArgs(trimmed)
	if err != nil {
		return WorkspaceDiffSpec{}, err
	}
	if len(tokens) == 0 {
		return WorkspaceDiffSpec{
			Mode:        diffModeAll,
			Label:       "All",
			ShowUntrack: true,
		}, nil
	}

	var gitArgs []string
	sawStaged := false
	sawUnstaged := false
	sawCustom := false
	afterDoubleDash := false

	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		if !afterDoubleDash && tok == "--" {
			afterDoubleDash = true
			gitArgs = append(gitArgs, tok)
			sawCustom = true
			continue
		}
		if !afterDoubleDash {
			lower := strings.ToLower(tok)
			if isBlockedGitDiffFlag(tok) {
				return WorkspaceDiffSpec{}, fmt.Errorf("disallowed git diff option %q", tok)
			}
			switch lower {
			case "--staged", "--cached":
				if !sawStaged {
					gitArgs = append(gitArgs, "--cached")
				}
				sawStaged = true
				continue
			case "--unstaged", "--working":
				sawUnstaged = true
				continue
			}
		}
		if isUnsafeDiffPathToken(tok) {
			return WorkspaceDiffSpec{}, fmt.Errorf("disallowed external or traversal path %q", tok)
		}
		sawCustom = true
		gitArgs = append(gitArgs, tok)
	}

	if sawStaged && sawUnstaged {
		return WorkspaceDiffSpec{}, errors.New("cannot combine --staged and --unstaged")
	}

	switch {
	case !sawCustom && sawStaged:
		return WorkspaceDiffSpec{
			Mode:        diffModeStaged,
			RawArgs:     "--staged",
			GitArgs:     []string{"--cached"},
			Label:       "Staged",
			ShowUntrack: false,
		}, nil
	case !sawCustom && sawUnstaged:
		return WorkspaceDiffSpec{
			Mode:        diffModeUnstaged,
			RawArgs:     "--unstaged",
			Label:       "Unstaged",
			ShowUntrack: true,
		}, nil
	default:
		return WorkspaceDiffSpec{
			Mode:        diffModeCustom,
			RawArgs:     trimmed,
			GitArgs:     gitArgs,
			Label:       truncateSingleLine(trimmed, 42),
			Custom:      true,
			ShowUntrack: false,
		}, nil
	}
}

func isBlockedGitDiffFlag(flag string) bool {
	if !strings.HasPrefix(flag, "-") {
		return false
	}
	if flag == "-O" || strings.HasPrefix(flag, "-O") {
		return true
	}
	lower := strings.ToLower(flag)
	return lower == "--output" || strings.HasPrefix(lower, "--output=") ||
		lower == "--ext-diff" || lower == "--textconv" ||
		lower == "--no-index" ||
		lower == "--exec" || strings.HasPrefix(lower, "--exec=") ||
		lower == "--upload-pack" || strings.HasPrefix(lower, "--upload-pack=")
}

// isUnsafeDiffPathToken rejects absolute, drive-prefixed, UNC, or `..` path
// traversal tokens (including after git rev-spec `:` or pathspec magic prefixes)
// so `git diff` can never enter implicit `--no-index` mode against external files,
// while still preserving valid git rev ranges like `HEAD~1..HEAD` and `main...feat`.
func isUnsafeDiffPathToken(tok string) bool {
	if isExternalOrTraversalPath(tok) {
		return true
	}
	if strings.HasPrefix(tok, ":(") {
		if closeIdx := strings.IndexByte(tok, ')'); closeIdx >= 0 && closeIdx+1 < len(tok) {
			if isExternalOrTraversalPath(tok[closeIdx+1:]) {
				return true
			}
		}
	}
	if colon := strings.IndexByte(tok, ':'); colon >= 0 && colon+1 < len(tok) {
		if isExternalOrTraversalPath(tok[colon+1:]) {
			return true
		}
	}
	return false
}

func isExternalOrTraversalPath(s string) bool {
	if s == "" {
		return false
	}
	if filepath.IsAbs(s) || filepath.VolumeName(s) != "" || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "\\") {
		return true
	}
	if len(s) >= 2 && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) && s[1] == ':' {
		return true
	}
	for _, seg := range strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

// splitCommandArgs tokenizes an argument string into argv tokens supporting
// single and double quotes while preserving Windows backslash paths verbatim.
func splitCommandArgs(raw string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inToken := false
	quote := byte(0)

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
				continue
			}
			if quote == '"' && ch == '\\' && i+1 < len(raw) && (raw[i+1] == '"' || raw[i+1] == '\\') {
				i++
				cur.WriteByte(raw[i])
				continue
			}
			cur.WriteByte(ch)
			continue
		}

		switch ch {
		case ' ', '\t', '\r', '\n':
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		case '"', '\'':
			quote = ch
			inToken = true
		default:
			cur.WriteByte(ch)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, errors.New("unterminated quote in arguments")
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

// StartWorkspaceDiffLocked immediately mounts an inline loading card in 0ms and runs
// `git diff` via `pathutil.RunHiddenOutput` in the background, swapping the card in place.
func (a *App) StartWorkspaceDiffLocked(replaceItemID string) string {
	return a.StartWorkspaceDiffWithArgsLocked(replaceItemID, "")
}

// StartWorkspaceDiffWithArgsLocked mounts or replaces an inline Workspace Changes
// card in place and executes a validated `git diff` query asynchronously.
func (a *App) StartWorkspaceDiffWithArgsLocked(replaceItemID, rawArgs string) string {
	loadingMeta := truncateSingleLine(strings.TrimSpace(rawArgs), 42)
	itemID, ok := a.beginNoticeRefreshLocked(replaceItemID, func(id string) tern.Element {
		return buildLoadingNoticeCard(id, "tagy.notice.diff", ui.IconDiff, "Workspace Changes", loadingMeta, "Inspecting workspace Git changes…")
	})
	if !ok {
		return ""
	}
	go a.fetchAndReplaceWorkspaceDiff(itemID, rawArgs)
	return itemID
}

// ShowWorkspaceDiff runs `git diff` in the active workspace via `pathutil.RunHiddenOutput`
// and renders per-file collapsible `ui.Diff` cards inline in the transcript.
func (a *App) ShowWorkspaceDiff() {
	a.ShowWorkspaceDiffWithArgs("")
}

// ShowWorkspaceDiffWithArgs runs `git diff` with optional validated user arguments
// (e.g., `--staged`, `--unstaged`, `HEAD~1`, `main`, or file paths) and renders
// an interactive inline transcript card.
func (a *App) ShowWorkspaceDiffWithArgs(rawArgs string) {
	a.mu.Lock()
	a.StartWorkspaceDiffWithArgsLocked("", rawArgs)
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) buildDiffCardEndControls(itemID string, spec WorkspaceDiffSpec, rawArgs string) tern.Element {
	activeTab := spec.Mode
	if spec.Custom {
		activeTab = ""
	}
	return ui.Row{
		Common: ui.Common{Key: "diff_actions"},
		Align:  ui.AlignCenter,
		Gap:    ui.GapXS,
		Children: ui.Nodes(
			ui.Tabs{
				Common: ui.Common{
					Key: "diff_mode",
					OnSelect: func(ev *tern.Select) {
						var nextArgs string
						switch ev.Item {
						case diffModeStaged:
							nextArgs = "--staged"
						case diffModeUnstaged:
							nextArgs = "--unstaged"
						default:
							nextArgs = ""
						}
						a.mu.Lock()
						a.StartWorkspaceDiffWithArgsLocked(itemID, nextArgs)
						a.mu.Unlock()
						a.requestRedraw()
					},
				},
				Variant: ui.TabsSegmented,
				Active:  activeTab,
				Items: []ui.Tab{
					{ID: diffModeAll, Label: ui.T("All")},
					{ID: diffModeStaged, Label: ui.T("Staged")},
					{ID: diffModeUnstaged, Label: ui.T("Unstaged")},
				},
			},
			buildRefreshNoticeButton("Refresh workspace diff", false, false, func() {
				a.mu.Lock()
				a.StartWorkspaceDiffWithArgsLocked(itemID, rawArgs)
				a.mu.Unlock()
				a.requestRedraw()
			}),
		),
	}
}

func (a *App) fetchAndReplaceWorkspaceDiff(itemID, rawArgs string) {
	spec, specErr := ParseWorkspaceDiffArgs(rawArgs)
	if specErr != nil {
		a.mu.Lock()
		a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
			return ui.Card{
				Common: ui.Common{Key: id, Role: "tagy.notice.diff", Tone: ui.ToneError},
				Icon:   ui.IconDiff,
				Head:   ui.Spans(ui.Span{T: "Workspace Changes", S: "strong"}),
				End:    a.buildDiffCardEndControls(id, WorkspaceDiffSpec{Mode: diffModeCustom, Custom: true}, ""),
				Children: ui.Nodes(
					ui.Text{
						Common: ui.Common{Key: "err_txt"},
						Spans:  []ui.Span{{T: "Invalid /diff arguments: " + specErr.Error(), S: "error"}},
						Wrap:   ui.WrapWord,
					},
				),
			}
		})
		a.mu.Unlock()
		a.requestRedraw()
		return
	}

	a.mu.Lock()
	cwd := a.cwd
	a.mu.Unlock()

	ctx, cancel := context.WithTimeout(a.ctx, 8*time.Second)
	defer cancel()

	runGit := func(args ...string) (stdout []byte, stderr []byte, err error) {
		full := append([]string{"--no-optional-locks", "-C", cwd, "-c", "core.fsmonitor=false"}, args...)
		out, runErr := pathutil.RunHiddenOutput(ctx, "", "git", full...)
		if runErr != nil {
			var exitErr *exec.ExitError
			if errors.As(runErr, &exitErr) && len(exitErr.Stderr) > 0 {
				return out, exitErr.Stderr, runErr
			}
		}
		return out, nil, runErr
	}

	renderDiffError := func(metaLabel, errDetail string) {
		a.mu.Lock()
		a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
			return ui.Card{
				Common: ui.Common{Key: id, Role: "tagy.notice.diff", Tone: ui.ToneError},
				Icon:   ui.IconDiff,
				Head:   ui.Spans(ui.Span{T: "Workspace Changes", S: "strong"}),
				Meta:   ui.Spans(ui.Span{T: metaLabel, S: "muted"}),
				End:    a.buildDiffCardEndControls(id, spec, rawArgs),
				Children: ui.Nodes(
					ui.Text{
						Common: ui.Common{Key: "err_txt"},
						Spans:  []ui.Span{{T: truncateSingleLine(errDetail, 240), S: "error"}},
						Wrap:   ui.WrapWord,
					},
				),
			}
		})
		a.mu.Unlock()
		a.requestRedraw()
	}

	// Verify we are inside a Git work tree before invoking `git diff`, so non-Git
	// directories never silently activate Git's implicit `--no-index` diff mode.
	inWorkTreeOut, _, revErr := runGit("rev-parse", "--is-inside-work-tree")
	if revErr != nil || !strings.EqualFold(strings.TrimSpace(string(inWorkTreeOut)), "true") {
		renderDiffError(spec.Label, "Not a Git repository.")
		return
	}

	var diffOut []byte
	var diffStderr []byte
	var diffErr error

	switch spec.Mode {
	case diffModeAll:
		diffOut, diffStderr, diffErr = runGit("diff", "--no-ext-diff", "--no-textconv", "HEAD")
		if diffErr != nil {
			// Unborn HEAD (fresh repository with zero commits): combine staged and unstaged diffs.
			stagedOut, _, _ := runGit("diff", "--no-ext-diff", "--no-textconv", "--cached")
			unstagedOut, _, _ := runGit("diff", "--no-ext-diff", "--no-textconv")
			diffOut = bytes.TrimSpace(append(bytes.TrimSpace(stagedOut), append([]byte("\n"), bytes.TrimSpace(unstagedOut)...)...))
			diffStderr = nil
			diffErr = nil
		}
	case diffModeStaged:
		diffOut, diffStderr, diffErr = runGit("diff", "--no-ext-diff", "--no-textconv", "--cached")
	case diffModeUnstaged:
		diffOut, diffStderr, diffErr = runGit("diff", "--no-ext-diff", "--no-textconv")
	default:
		gitCmdArgs := append([]string{"diff", "--no-ext-diff", "--no-textconv"}, spec.GitArgs...)
		diffOut, diffStderr, diffErr = runGit(gitCmdArgs...)
	}

	if diffErr != nil {
		// Never display stdout on error, preventing any accidental leakage of diff output.
		errDetail := strings.TrimSpace(stripANSICodes(string(diffStderr)))
		if errDetail == "" {
			errDetail = diffErr.Error()
		}
		renderDiffError(spec.Label, errDetail)
		return
	}

	var shortStat string
	if spec.ShowUntrack {
		if statusOut, _, sErr := runGit("status", "--short"); sErr == nil {
			shortStat = strings.TrimSpace(string(statusOut))
		}
	}

	patch := strings.TrimSpace(string(diffOut))
	untracked := extractUntrackedStatusPaths(shortStat)
	if patch == "" && len(untracked) == 0 && (spec.Mode != diffModeAll || shortStat == "") {
		emptyMsg := "Working tree is clean."
		switch spec.Mode {
		case diffModeStaged:
			emptyMsg = "No staged changes."
		case diffModeUnstaged:
			emptyMsg = "No unstaged changes."
		case diffModeCustom:
			emptyMsg = fmt.Sprintf("No differences for %s.", spec.Label)
		}
		cleanMeta := joinNonEmptyStr(" · ", spec.Label, "clean")
		a.mu.Lock()
		a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
			return ui.Card{
				Common: ui.Common{Key: id, Role: "tagy.notice.diff"},
				Icon:   ui.IconDiff,
				Head:   ui.Spans(ui.Span{T: "Workspace Changes", S: "strong"}),
				Meta:   ui.Spans(ui.Span{T: cleanMeta, S: "muted"}),
				End:    a.buildDiffCardEndControls(id, spec, rawArgs),
				Children: ui.Nodes(
					ui.Text{
						Common: ui.Common{Key: "clean"},
						Spans:  []ui.Span{{T: emptyMsg, S: "muted"}},
					},
				),
			}
		})
		a.mu.Unlock()
		a.requestRedraw()
		return
	}

	fileDiffs := splitGitDiffByFile(patch)

	var children []tern.Element
	totalAdded, totalRemoved := 0, 0
	for i, fd := range fileDiffs {
		totalAdded += fd.Added
		totalRemoved += fd.Removed
		children = append(children, ui.Card{
			Common:      ui.Common{Key: fmt.Sprintf("f%d", i)},
			Inset:       true,
			Collapsible: true,
			Collapsed:   i >= 5,
			Head:        ui.Spans(ui.Span{T: fd.Path, S: "path strong"}),
			Meta: ui.Spans(
				ui.Span{T: fmt.Sprintf("+%d", fd.Added), S: "ins mono"},
				ui.Span{T: " "},
				ui.Span{T: fmt.Sprintf("−%d", fd.Removed), S: "del mono"},
			),
			Children: ui.Nodes(
				ui.Diff{
					Common: ui.Common{Key: "diff"},
					Path:   fd.Path,
					Text:   fd.Patch,
					Mode:   ui.DiffAuto,
				},
			),
		})
	}

	if len(untracked) > 0 {
		spans := []ui.Span{{T: "Untracked: ", S: "muted"}}
		for i, p := range untracked {
			if i > 0 {
				spans = append(spans, ui.Span{T: "  "})
			}
			spans = append(spans, ui.Span{T: p, S: "path"})
		}
		children = append(children, ui.Text{
			Common: ui.Common{Key: "untracked"},
			Spans:  spans,
			Wrap:   ui.WrapWord,
		})
	}

	if len(children) == 0 && patch != "" {
		children = append(children, ui.Code{
			Common: ui.Common{Key: "raw_diff"},
			Lang:   "text",
			Text:   limitLines(patch, 80),
			Wrap:   true,
		})
	} else if len(children) == 0 && shortStat != "" {
		children = append(children, ui.Code{
			Common: ui.Common{Key: "status"},
			Lang:   "text",
			Text:   limitLines(shortStat, 40),
		})
	}

	var metaParts []string
	if spec.Label != "" {
		metaParts = append(metaParts, spec.Label)
	}
	if len(fileDiffs) > 0 {
		noun := "files"
		if len(fileDiffs) == 1 {
			noun = "file"
		}
		metaParts = append(metaParts, fmt.Sprintf("%d %s", len(fileDiffs), noun))
		metaParts = append(metaParts, fmt.Sprintf("+%d −%d", totalAdded, totalRemoved))
	}
	if len(untracked) > 0 {
		metaParts = append(metaParts, fmt.Sprintf("%d untracked", len(untracked)))
	}

	metaStr := strings.Join(metaParts, " · ")
	a.mu.Lock()
	a.finishNoticeRefreshLocked(itemID, func(id string) tern.Element {
		return ui.Card{
			Common:   ui.Common{Key: id, Role: "tagy.notice.diff"},
			Icon:     ui.IconDiff,
			Head:     ui.Spans(ui.Span{T: "Workspace Changes", S: "strong"}),
			Meta:     ui.Spans(ui.Span{T: metaStr, S: "muted"}),
			End:      a.buildDiffCardEndControls(id, spec, rawArgs),
			Children: children,
		}
	})
	a.mu.Unlock()
	a.requestRedraw()
}

type gitFileDiff struct {
	Path    string
	Patch   string
	Added   int
	Removed int
}

func splitGitDiffByFile(patch string) []gitFileDiff {
	trimmed := strings.TrimSpace(patch)
	if trimmed == "" {
		return nil
	}
	var chunks []string
	const marker = "\ndiff --git "
	rest := trimmed
	for {
		idx := strings.Index(rest, marker)
		if idx < 0 {
			chunks = append(chunks, rest)
			break
		}
		chunks = append(chunks, rest[:idx])
		rest = rest[idx+1:]
	}

	out := make([]gitFileDiff, 0, len(chunks))
	for _, ch := range chunks {
		ch = strings.TrimSpace(ch)
		if ch == "" {
			continue
		}
		var filePath string
		added, removed := 0, 0
		for _, line := range strings.Split(ch, "\n") {
			switch {
			case strings.HasPrefix(line, "diff --git ") && filePath == "":
				fields := strings.Fields(line)
				if len(fields) >= 4 {
					filePath = strings.TrimPrefix(fields[len(fields)-1], "b/")
				}
			case strings.HasPrefix(line, "+++ b/"):
				filePath = strings.TrimPrefix(line, "+++ b/")
			case strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
				added++
			case strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"):
				removed++
			}
		}
		if filePath == "" {
			filePath = "changes.diff"
		}
		out = append(out, gitFileDiff{
			Path:    filePath,
			Patch:   ch,
			Added:   added,
			Removed: removed,
		})
	}
	return out
}

func extractUntrackedStatusPaths(shortStat string) []string {
	var out []string
	for _, line := range strings.Split(shortStat, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "?? ") {
			if p := strings.TrimSpace(strings.TrimPrefix(line, "?? ")); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func buildCLITableElement(cleaned string) (tern.Element, int, bool) {
	var rawRows [][]string
	for _, rawLine := range strings.Split(cleaned, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || isTableDividerLine(line) {
			continue
		}
		cols := splitCLIColumns(line)
		if len(cols) < 2 {
			continue
		}
		rawRows = append(rawRows, cols)
	}
	if len(rawRows) == 0 {
		return nil, 0, false
	}

	headers := []string{"Name", "Status", "Details"}
	dataRows := rawRows
	if looksLikeCLIHeaderRow(rawRows[0]) {
		if len(rawRows) < 2 {
			return nil, 0, false
		}
		headers = rawRows[0]
		dataRows = rawRows[1:]
	} else {
		maxCols := 0
		for _, r := range dataRows {
			maxCols = max(maxCols, len(r))
		}
		if maxCols == 2 {
			headers = []string{"Name", "Details"}
		}
	}

	numCols := min(4, len(headers))
	cols := make([]ui.Column, numCols)
	for i := range numCols {
		cid := fmt.Sprintf("c%d", i)
		cols[i] = ui.Column{
			ID:   cid,
			Head: ui.T(headers[i]),
			Mono: i == 0,
		}
		if i == numCols-1 {
			cols[i].Grow = 1
		}
	}

	trows := make([]ui.TableRow, 0, len(dataRows))
	for ri, r := range dataRows {
		cells := make(map[string]ui.Cell, numCols)
		for ci := range numCols {
			cid := fmt.Sprintf("c%d", ci)
			val := ""
			if ci < len(r) {
				if ci == numCols-1 && len(r) > numCols {
					val = strings.Join(r[ci:], " · ")
				} else {
					val = r[ci]
				}
			}
			if tone, isBadge := cliStatusBadgeTone(val); isBadge && ci > 0 {
				cells[cid] = ui.BadgeCell{Text: val, Tone: tone}
			} else {
				cells[cid] = ui.T(val)
			}
		}
		trows = append(trows, ui.TableRow{
			ID:    fmt.Sprintf("r%d", ri),
			Cells: cells,
		})
	}

	return ui.Table{
		Common: ui.Common{Key: "tbl"},
		Cols:   cols,
		Rows:   trows,
	}, len(trows), true
}

func isTableDividerLine(line string) bool {
	for _, r := range line {
		switch r {
		case '-', '─', '═', '+', '┼', '|', '│', ' ':
		default:
			return false
		}
	}
	return len(strings.TrimSpace(line)) >= 3
}

func splitCLIColumns(line string) []string {
	if strings.Contains(line, "\t") {
		var cols []string
		for _, p := range strings.Split(line, "\t") {
			if t := strings.TrimSpace(p); t != "" {
				cols = append(cols, t)
			}
		}
		if len(cols) >= 2 {
			return cols
		}
	}
	if strings.Contains(line, "│") || strings.Contains(line, "|") {
		sep := "|"
		if strings.Contains(line, "│") {
			sep = "│"
		}
		var cols []string
		for _, p := range strings.Split(line, sep) {
			if t := strings.TrimSpace(p); t != "" {
				cols = append(cols, t)
			}
		}
		if len(cols) >= 2 {
			return cols
		}
	}
	var cols []string
	start := -1
	spaces := 0
	for i := 0; i < len(line); i++ {
		if line[i] == ' ' {
			spaces++
			if spaces >= 2 && start >= 0 {
				cols = append(cols, strings.TrimSpace(line[start:i-spaces+1]))
				start = -1
			}
		} else {
			if start < 0 {
				start = i
			}
			spaces = 0
		}
	}
	if start >= 0 {
		cols = append(cols, strings.TrimSpace(line[start:]))
	}
	return cols
}

func looksLikeCLIHeaderRow(cols []string) bool {
	if len(cols) == 0 {
		return false
	}
	first := strings.ToLower(strings.TrimSpace(cols[0]))
	switch first {
	case "name", "server", "plugin", "agent", "id", "command", "skill":
		return true
	}
	return false
}

func cliStatusBadgeTone(val string) (ui.Tone, bool) {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "enabled", "connected", "active", "ready", "running", "ok":
		return ui.ToneSuccess, true
	case "disabled", "inactive", "stopped", "off":
		return ui.ToneMuted, true
	case "error", "failed", "disconnected":
		return ui.ToneError, true
	case "pending", "starting", "auth required":
		return ui.ToneWarning, true
	}
	return "", false
}
