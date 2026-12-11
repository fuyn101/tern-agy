package ui

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

const maxBangSendToAIBytes = 32 * 1024

// BuildViewLocked constructs the complete 3-region TSP `tern.View` (`Main`,
// `Dock`, `Layer`). Caller must hold `a.mu`.
func (a *App) BuildViewLocked() tern.View {
	a.activeTimerPass = make(map[string]bool)
	v := tern.View{
		Main:  a.buildMainRegionLocked(),
		Dock:  a.buildDockRegionLocked(),
		Layer: a.buildLayerRegionLocked(),
	}
	for k := range a.liveTimers {
		if !a.activeTimerPass[k] {
			delete(a.liveTimers, k)
		}
	}
	a.activeTimerPass = nil
	return v
}

// liveAgeMsLocked returns a stable initial elapsed-ms anchor for a running node
// so Tern's native client-side live timer advances smoothly without jitter.
func (a *App) liveAgeMsLocked(timerKey string, startedAt time.Time) *float64 {
	if startedAt.IsZero() {
		return nil
	}
	if a.activeTimerPass != nil {
		a.activeTimerPass[timerKey] = true
	}
	if a.liveTimers == nil {
		a.liveTimers = make(map[string]float64)
	}
	if ms, ok := a.liveTimers[timerKey]; ok {
		val := ms
		return &val
	}
	ms := float64(max(int64(0), time.Since(startedAt).Milliseconds()))
	a.liveTimers[timerKey] = ms
	return &ms
}

func (a *App) buildMainRegionLocked() tern.Nodes {
	if a.subagents.ViewingRef != "" {
		if rec := a.subagents.RecordByRef(a.subagents.ViewingRef); rec != nil {
			return a.buildSubagentMainRegionLocked(rec)
		}
	}
	var nodes tern.Nodes
	lastIdx := len(a.turns) - 1
	for idx, turn := range a.turns {
		isLast := idx == lastIdx
		canCache := !isLast && !a.turnHasPendingPermLocked(turn) && !turnHasNoticeItem(turn)
		if canCache && turn.cachedEpoch == a.viewCacheEpoch && len(turn.cachedNodes) > 0 {
			nodes = append(nodes, turn.cachedNodes...)
			continue
		}

		var turnNodes []tern.Element
		if turn.User != nil {
			turnNodes = append(turnNodes, a.buildUserPromptNodeLocked(turn.User))
		}
		replyChildren := a.buildTurnItemsLocked(turn)
		if isLast && a.shouldShowInlineFollowupLocked(turn) {
			replyChildren = append(replyChildren, a.buildInlineFollowupWorkingLocked(turn))
		}
		if turn.Footer != nil {
			if f := a.buildTurnFooterNodeLocked(turn, turn.Footer); f != nil {
				replyChildren = append(replyChildren, f)
			}
		}
		if len(replyChildren) > 0 {
			turnNodes = append(turnNodes, ui.Col{
				Common:   ui.Common{Key: turn.ID + "_r", Role: "omp.assistant"},
				Children: replyChildren,
			})
		}
		if canCache {
			turn.cachedNodes = turnNodes
			turn.cachedEpoch = a.viewCacheEpoch
		}
		nodes = append(nodes, turnNodes...)
	}

	if len(nodes) == 0 {
		nodes = append(nodes, a.buildWelcomeCardLocked())
	}
	return nodes
}

func (a *App) turnHasPendingPermLocked(turn *ConversationTurn) bool {
	if turn == nil || len(a.permQueue) == 0 {
		return false
	}
	frontID := a.permQueue[0].Req.ToolCall.ToolCallID
	if frontID == "" {
		return false
	}
	for _, it := range turn.Items {
		if it.Tool != nil && it.Tool.ID == frontID {
			return true
		}
	}
	return false
}

func turnHasNoticeItem(turn *ConversationTurn) bool {
	if turn == nil {
		return false
	}
	for _, it := range turn.Items {
		if it.Kind == ItemNotice {
			return true
		}
	}
	return false
}

func (a *App) shouldShowInlineFollowupLocked(turn *ConversationTurn) bool {
	if turn == nil || !a.running || len(a.permQueue) > 0 || len(a.elicQueue) > 0 || len(turn.Items) == 0 {
		return false
	}
	for _, it := range turn.Items {
		if it.Streaming {
			return false
		}
		if it.Tool != nil {
			st, _ := a.effectiveToolRunStateLocked(it.Tool)
			if st == ui.Running || st == ui.Asking || st == ui.Pending {
				return false
			}
		}
	}
	return true
}

func (a *App) buildInlineFollowupWorkingLocked(turn *ConversationTurn) tern.Element {
	anchor := a.turnStart
	for i := len(turn.Items) - 1; i >= 0; i-- {
		it := turn.Items[i]
		if it.Tool != nil && !it.Tool.EndedAt.IsZero() {
			anchor = it.Tool.EndedAt
			break
		}
		if !it.EndedAt.IsZero() {
			anchor = it.EndedAt
			break
		}
	}
	var waitAge float64
	if ptr := a.liveAgeMsLocked("followup:"+turn.ID+fmt.Sprintf(":%d", len(turn.Items)), anchor); ptr != nil {
		waitAge = *ptr
	}
	return ui.Row{
		Common: ui.Common{Key: "inline_working", Role: "tagy.inline.working"},
		Align:  ui.AlignCenter,
		Gap:    ui.GapSM,
		Children: ui.Nodes(
			ui.Spinner{Common: ui.Common{Key: "sp", Tone: ui.ToneAccent}, Style: ui.SpinnerDots},
			ui.Shimmer{Common: ui.Common{Key: "lbl"}, Text: "Thinking…"},
			ui.Text{Common: ui.Common{Key: "sep"}, Spans: []ui.Span{{T: "·", S: "dim"}}},
			ui.Elapsed{Common: ui.Common{Key: "el"}, Age: waitAge, Format: ui.ElapsedShort},
		),
	}
}

// buildTurnItemsLocked groups consecutive reasoning & read-only exploration steps
// (`ItemThought`, `Read`, `Search`) into a native `ui.Trace` (`TraceSummary`) while
// rendering standalone thoughts as native `ui.Trace` (`TraceCard`), tools as
// `ui.Tool`, and subagents as `ui.Agent`.
func (a *App) buildTurnItemsLocked(turn *ConversationTurn) []tern.Element {
	visible := make([]*TurnItem, 0, len(turn.Items))
	for _, it := range turn.Items {
		if !a.isHiddenTurnItemLocked(it) {
			visible = append(visible, it)
		}
	}

	var out []tern.Element
	supportsTrace := a.session == nil || a.session.Caps().HasKind("trace")

	for i := 0; i < len(visible); {
		if supportsTrace && a.isExplorationStepLocked(visible[i]) {
			j := i + 1
			for j < len(visible) && a.isExplorationStepLocked(visible[j]) {
				j++
			}
			group := visible[i:j]
			if len(group) >= 2 {
				if tr := a.buildExplorationTraceLocked(group); tr != nil {
					out = append(out, tr)
				}
				i = j
				continue
			}
		}
		if el := a.buildTurnItemNodeLocked(visible[i]); el != nil {
			out = append(out, el)
		}
		i++
	}
	return out
}

func (a *App) isHiddenTurnItemLocked(it *TurnItem) bool {
	if it == nil || it.Kind != ItemTool || it.Tool == nil {
		return false
	}
	t := it.Tool
	if _, isFrontPerm := a.effectiveToolRunStateLocked(t); isFrontPerm {
		return false
	}
	if t.IsPlan {
		return true
	}
	if t.OrchKind == "manage_list" {
		if a.expandAll {
			return false
		}
		if _, ok := a.foldOverrides[it.ID]; ok {
			return false
		}
		if t.Status == "ask" || t.Status == "failed" || t.Status == "error" || (t.ExitCode != nil && *t.ExitCode != 0) {
			return false
		}
		return true
	}
	return false
}

func (a *App) isExplorationStepLocked(it *TurnItem) bool {
	if it == nil {
		return false
	}
	if it.Kind == ItemThought {
		return strings.TrimSpace(it.Text) != ""
	}
	if it.Kind != ItemTool || it.Tool == nil {
		return false
	}
	t := it.Tool
	if t.IsQuestion || t.IsPlan || t.IsSubagent || t.OrchKind != "" || len(t.Diffs) > 0 || len(t.Images) > 0 {
		return false
	}
	if _, isFrontPerm := a.effectiveToolRunStateLocked(t); isFrontPerm {
		return false
	}
	if t.Status == "ask" || t.Status == "failed" || t.Status == "error" {
		return false
	}
	if t.ExitCode != nil && *t.ExitCode != 0 {
		return false
	}
	icon, _ := classifyToolVerb(t)
	return icon == "read" || icon == "search"
}

func (a *App) buildStandaloneThoughtTraceLocked(it *TurnItem) tern.Element {
	if strings.TrimSpace(it.Text) == "" {
		return nil
	}
	itemID := it.ID
	status := ui.Done
	var title ui.Rich
	if it.Streaming {
		status = ui.Running
		title = ui.Spans(ui.Span{T: "Thinking…", S: "muted", Fx: ui.FxShimmer})
	} else if !it.EndedAt.IsZero() && it.EndedAt.After(it.StartedAt) {
		d := it.EndedAt.Sub(it.StartedAt)
		title = ui.T("Thought for " + formatDuration(d))
	} else {
		title = ui.T("Thought")
	}

	open := it.Streaming || !a.autoFold || a.expandAll
	if ov, ok := a.foldOverrides[itemID]; ok {
		open = ov
	}

	var ageMs, tookMs *float64
	if it.Streaming && !it.StartedAt.IsZero() {
		ageMs = a.liveAgeMsLocked("thought:"+itemID, it.StartedAt)
	} else if !it.StartedAt.IsZero() && !it.EndedAt.IsZero() && it.EndedAt.After(it.StartedAt) {
		ms := float64(it.EndedAt.Sub(it.StartedAt).Milliseconds())
		tookMs = &ms
	}

	return ui.Trace{
		CommonWithoutTitle: ui.CommonWithoutTitle{
			Key: itemID,
			OnToggle: func(ev *tern.Toggle) {
				a.mu.Lock()
				a.foldOverrides[itemID] = ev.Open
				a.bumpViewCacheLocked()
				a.mu.Unlock()
				a.requestRedraw()
			},
		},
		Variant: ui.TraceCard,
		Icon:    ui.IconSparkle,
		Title:   title,
		Summary: title,
		Status:  status,
		Age:     ageMs,
		Took:    tookMs,
		Open:    &open,
		Children: ui.Nodes(ui.Md{
			Common: ui.Common{Key: "body"},
			Text:   it.Text,
			Stream: it.Streaming,
		}),
	}
}

func (a *App) buildExplorationTraceLocked(group []*TurnItem) tern.Element {
	if len(group) == 0 {
		return nil
	}
	traceKey := "tr_" + group[0].ID

	var (
		lines       []ui.TraceLine
		children    []tern.Element
		reads       int
		searches    int
		thoughts    int
		thoughtDur  time.Duration
		firstRead   string
		firstSearch string
		anyRunning  bool
		activeDesc  string
		startAt     time.Time
		endAt       time.Time
	)

	for _, it := range group {
		if !it.StartedAt.IsZero() && (startAt.IsZero() || it.StartedAt.Before(startAt)) {
			startAt = it.StartedAt
		}
		switch it.Kind {
		case ItemThought:
			thoughts++
			st := ui.Done
			if it.Streaming {
				st = ui.Running
				anyRunning = true
				activeDesc = "Thinking…"
			} else if !it.EndedAt.IsZero() && it.EndedAt.After(it.StartedAt) {
				d := it.EndedAt.Sub(it.StartedAt)
				thoughtDur += d
				if it.EndedAt.After(endAt) {
					endAt = it.EndedAt
				}
			}
			lineOpen := it.Streaming || a.expandAll
			if ov, ok := a.foldOverrides[it.ID]; ok {
				lineOpen = ov
			}
			var tookMs *float64
			if !it.Streaming && !it.EndedAt.IsZero() && it.EndedAt.After(it.StartedAt) {
				ms := float64(it.EndedAt.Sub(it.StartedAt).Milliseconds())
				tookMs = &ms
			}
			lines = append(lines, ui.TraceLine{
				ID:     it.ID,
				Icon:   ui.IconSparkle,
				Title:  ui.T("Reasoning"),
				Status: st,
				Took:   tookMs,
				Open:   lineOpen,
			})
			children = append(children, ui.Md{
				Common: ui.Common{Key: it.ID},
				Text:   it.Text,
				Stream: it.Streaming,
			})

		case ItemTool:
			t := it.Tool
			iconName, verb := classifyToolVerb(t)
			st, _ := a.effectiveToolRunStateLocked(t)
			target := firstNonEmptyStr(firstLineOnly(t.Target), t.Title)
			if iconName == "read" {
				reads++
				if firstRead == "" {
					firstRead = target
				}
			} else {
				searches++
				if firstSearch == "" {
					firstSearch = target
				}
			}
			if st == ui.Running || st == ui.Pending {
				anyRunning = true
				activeDesc = strings.TrimSpace(verb + " " + target)
			}
			var ageMs, tookMs *float64
			if st == ui.Running {
				ageMs = a.liveAgeMsLocked("traceline:"+it.ID, t.StartedAt)
			} else if !t.StartedAt.IsZero() && !t.EndedAt.IsZero() && t.EndedAt.After(t.StartedAt) {
				ms := float64(t.EndedAt.Sub(t.StartedAt).Milliseconds())
				tookMs = &ms
				if t.EndedAt.After(endAt) {
					endAt = t.EndedAt
				}
			}
			lineOpen := a.expandAll
			if ov, ok := a.foldOverrides[it.ID]; ok {
				lineOpen = ov
			}
			lines = append(lines, ui.TraceLine{
				ID:     it.ID,
				Icon:   ui.IconName(iconName),
				Title:  ui.T(verb),
				Target: ui.T(target),
				Status: st,
				Age:    ageMs,
				Took:   tookMs,
				Open:   lineOpen,
			})
			if cleanOut := t.cleanOutputText(); cleanOut != "" {
				children = append(children, ui.Code{
					Common: ui.Common{Key: it.ID},
					Text:   limitLines(cleanOut, 40),
					Wrap:   true,
				})
			}
		}
	}

	var summary string
	traceStatus := ui.Done
	if anyRunning {
		traceStatus = ui.Running
		summary = firstNonEmptyStr(activeDesc, "Exploring workspace…")
	} else {
		var parts []string
		if reads == 1 && firstRead != "" {
			parts = append(parts, "Read "+firstRead)
		} else if reads > 1 {
			parts = append(parts, fmt.Sprintf("Read %d files", reads))
		}
		if searches == 1 && firstSearch != "" {
			parts = append(parts, "Searched "+truncateSingleLine(firstSearch, 28))
		} else if searches > 1 {
			parts = append(parts, fmt.Sprintf("%d searches", searches))
		}
		if thoughts > 0 {
			if thoughtDur >= 100*time.Millisecond {
				parts = append(parts, "Thought for "+formatDuration(thoughtDur))
			} else {
				parts = append(parts, "Thought")
			}
		}
		summary = strings.Join(parts, " · ")
	}

	open := anyRunning || !a.autoFold || a.expandAll
	if ov, ok := a.foldOverrides[traceKey]; ok {
		open = ov
	}

	var ageMs, tookMs *float64
	if anyRunning && !startAt.IsZero() {
		ageMs = a.liveAgeMsLocked("trace:"+traceKey, startAt)
	} else if !startAt.IsZero() && !endAt.IsZero() && endAt.After(startAt) {
		ms := float64(endAt.Sub(startAt).Milliseconds())
		tookMs = &ms
	}

	return ui.Trace{
		CommonWithoutTitle: ui.CommonWithoutTitle{
			Key: traceKey,
			OnToggle: func(ev *tern.Toggle) {
				a.mu.Lock()
				if ev.Item == "" {
					a.foldOverrides[traceKey] = ev.Open
				} else {
					a.foldOverrides[ev.Item] = ev.Open
				}
				a.bumpViewCacheLocked()
				a.mu.Unlock()
				a.requestRedraw()
			},
		},
		Variant:  ui.TraceSummary,
		Icon:     ui.IconSparkle,
		Title:    ui.T(summary),
		Summary:  ui.T(summary),
		Status:   traceStatus,
		Age:      ageMs,
		Took:     tookMs,
		Open:     &open,
		Lines:    lines,
		Children: children,
	}
}

// buildWelcomeCardLocked renders the centered Antigravity brand lockup, crisp
// native keycap hints, and quick-start suggestion chips.
func (a *App) buildWelcomeCardLocked() tern.Element {
	verParts := []string{"CLI"}
	if a.agentVer != "" {
		verParts[0] = "v" + strings.TrimPrefix(a.agentVer, "v")
	}
	if a.tierName != "" {
		verParts = append(verParts, a.tierName)
	}
	if a.gitBranch != "" {
		verParts = append(verParts, "⎇ "+a.gitBranch)
	}
	verLine := strings.Join(verParts, " · ")

	var logoNode tern.Element
	if a.logoBlobID != "" {
		logoNode = ui.Image{
			Common: ui.Common{Key: "logo", Role: "tagy.logo"},
			Blob:   a.logoBlobID,
			Alt:    "Antigravity",
			W:      54,
			H:      45,
		}
	} else {
		logoNode = ui.Icon{
			Common: ui.Common{Key: "logo", Tone: ui.ToneAccent},
			Name:   ui.IconSparkle,
		}
	}

	brandCol := ui.Col{
		Common: ui.Common{Key: "mark", Role: "omp.welcome.mark"},
		Children: ui.Nodes(
			ui.Text{
				Common: ui.Common{Key: "wordmark", Role: "omp.welcome.wordmark"},
				Spans:  []ui.Span{{T: "Antigravity", S: "strong"}},
				Wrap:   ui.WrapNone,
			},
			ui.Text{
				Common: ui.Common{Key: "version", Role: "omp.welcome.version"},
				Spans:  []ui.Span{{T: verLine, S: "dim mono"}},
				Wrap:   ui.WrapNone,
			},
		),
	}

	modeTone := ui.ToneSuccess
	switch a.modeValue {
	case "accept-edits":
		modeTone = ui.ToneInfo
	case "plan":
		modeTone = ui.ToneAccent
	case "default":
		modeTone = ui.ToneWarning
	}

	// Note: intentionally uses `tagy.welcome.meta` rather than `omp.welcome.tip`
	// because Tern's built-in `omp-welcome-tip` keyframe fades `omp.welcome.tip`
	// out to `opacity: 0` at 9s for rotating tips.
	metaRow := ui.Row{
		Common: ui.Common{Key: "meta", Role: "tagy.welcome.meta"},
		Align:  ui.AlignCenter,
		Gap:    ui.GapXS,
		Wrap:   true,
		Children: ui.Nodes(
			ui.Badge{
				Common: ui.Common{
					Key:     "mode_badge",
					Tone:    modeTone,
					Title:   modeConsequenceHint(a.modeValue),
					OnClick: func(*tern.Action) { go a.CycleMode() },
				},
				Text: firstNonEmptyStr(a.modeLabel, "Auto"),
			},
			ui.Text{Common: ui.Common{Key: "mode_desc"}, Spans: []ui.Span{{T: conciseModeSummary(a.modeValue), S: "muted"}}},
			ui.Text{Common: ui.Common{Key: "s1"}, Spans: []ui.Span{{T: "·", S: "dim"}}},
			ui.Kbd{Common: ui.Common{Key: "k_mode"}, Keys: []string{"shift", "tab"}},
			ui.Text{Common: ui.Common{Key: "l_mode"}, Spans: []ui.Span{{T: "mode", S: "muted"}}},
			ui.Text{Common: ui.Common{Key: "s2"}, Spans: []ui.Span{{T: "·", S: "dim"}}},
			ui.Kbd{Common: ui.Common{Key: "k_help"}, Keys: []string{"?"}},
			ui.Text{Common: ui.Common{Key: "l_help"}, Spans: []ui.Span{{T: "shortcuts", S: "muted"}}},
		),
	}

	suggestions := ui.Suggestions{
		Common: ui.Common{
			Key:  "starters",
			Role: "tagy.welcome.suggestions",
			OnActivate: func(ev *tern.Activate) {
				switch ev.Item {
				case "plan":
					a.insertTextIntoComposer("/plan ")
				case "grill":
					a.insertTextIntoComposer("/grill-me ")
				case "swarm":
					a.insertTextIntoComposer("/swarm ")
				case "resume":
					go a.OpenResumePicker()
				}
			},
		},
		Variant: ui.SuggestChips,
		Items: []ui.Suggestion{
			{ID: "plan", Text: "/plan", Detail: "Draft plan", Icon: ui.IconLayers},
			{ID: "grill", Text: "/grill-me", Detail: "Design interview", Icon: ui.IconSparkle},
			{ID: "swarm", Text: "/swarm", Detail: "Parallel agents", Icon: ui.IconBranch},
			{ID: "resume", Text: "/resume", Detail: "Saved chats", Icon: ui.IconHistory},
		},
	}

	return ui.Card{
		Common: ui.Common{Key: "welcome", Role: "omp.welcome"},
		Children: ui.Nodes(
			ui.Row{
				Common:   ui.Common{Key: "lockup", Role: "omp.welcome.lockup"},
				Align:    ui.AlignCenter,
				Gap:      ui.GapMD,
				Children: ui.Nodes(logoNode, brandCol),
			},
			metaRow,
			suggestions,
		),
	}
}

func conciseModeSummary(mode string) string {
	switch mode {
	case "accept-edits":
		return "workspace edits auto-approved"
	case "plan":
		return "design before editing"
	case "default":
		return "asks before edits & commands"
	default:
		return "edits & safe commands auto-approved"
	}
}

func (a *App) buildImageStripLocked(key, rowRole, imgRole string, imgs []ImageAttachment) tern.Element {
	if len(imgs) == 0 {
		return nil
	}
	imgNodes := make([]tern.Element, 0, len(imgs))
	for i, img := range imgs {
		blobID := img.BlobID
		if blobID == "" && a.blobCache != nil {
			blobID = a.blobCache[img.Path]
		}
		alt := img.Name
		if alt == "" {
			alt = fmt.Sprintf("Image #%d", i+1)
		}
		tip := alt + " · click to zoom"
		if img.Width > 0 && img.Height > 0 {
			tip = fmt.Sprintf("%s (%d×%d) · click to zoom", alt, img.Width, img.Height)
		}
		imgNodes = append(imgNodes, ui.Image{
			Common: ui.Common{
				Key:   firstNonEmptyStr(img.ID, fmt.Sprintf("img_%d", i)),
				Role:  imgRole,
				Title: tip,
			},
			Blob: blobID,
			Alt:  alt,
			Path: img.Path,
			W:    float64(img.Width),
			H:    float64(img.Height),
		})
	}
	return ui.Row{
		Common:   ui.Common{Key: key, Role: rowRole},
		Gap:      ui.GapSM,
		Align:    ui.AlignStart,
		Wrap:     true,
		Children: imgNodes,
	}
}

func (a *App) loadMessageIntoComposer(text string, imgs []ImageAttachment) {
	a.mu.Lock()
	cwd := a.cwd
	addDirs := slices.Clone(a.opts.AddDirs)
	a.mu.Unlock()

	mentionedPaths := make(map[string]bool)
	for _, abs := range ResolveAtMentionsInRoots(cwd, addDirs, text) {
		if key := normalizeImageDedupePath(abs); key != "" {
			mentionedPaths[key] = true
		}
	}

	var validImgs []ImageAttachment
	seenPaths := make(map[string]bool)
	for _, img := range imgs {
		if img.Path == "" {
			continue
		}
		// Skip images derived from @file mentions already present in text so
		// editing and resending does not duplicate them as both extraImages and @mentions.
		if strings.HasPrefix(img.ID, "uimg_") {
			continue
		}
		key := normalizeImageDedupePath(img.Path)
		if key != "" && (mentionedPaths[key] || seenPaths[key]) {
			continue
		}
		st, err := os.Stat(img.Path)
		if err != nil || st.IsDir() {
			continue
		}
		if key != "" {
			seenPaths[key] = true
		}
		validImgs = append(validImgs, img)
	}

	var missingBlobs []ImageAttachment
	a.mu.Lock()
	a.composer.Set(text)
	restored := make([]ImageAttachment, 0, len(validImgs))
	for _, img := range validImgs {
		a.seqCounter++
		img.ID = fmt.Sprintf("att_%d", a.seqCounter)
		if img.BlobID == "" && a.blobCache != nil {
			img.BlobID = a.blobCache[img.Path]
		}
		if img.BlobID == "" {
			missingBlobs = append(missingBlobs, img)
		}
		restored = append(restored, img)
	}
	a.pendingImages = restored
	a.completion.Close()
	a.showShortcuts = false
	a.forceFocus = true
	a.enqueueToastLocked(ui.ToneInfo, "Loaded message into composer")
	a.mu.Unlock()

	a.requestRedraw()
	a.focusComposer()
	for _, img := range missingBlobs {
		a.ensureImageBlobAsync(img.Path, img.MimeType, nil)
	}
}

func (a *App) prefillBangOutputToComposer(cmd, output string, exitCode *int) {
	block := formatBangOutputForAI(cmd, output, exitCode)
	a.mu.Lock()
	if a.composer.Empty() {
		a.composer.Set(block)
	} else {
		a.composer.Insert("\n\n" + block)
	}
	a.completion.Close()
	a.showShortcuts = false
	a.forceFocus = true
	a.enqueueToastLocked(ui.ToneInfo, "Command output loaded into composer — add your question and press Enter")
	a.mu.Unlock()
	a.requestRedraw()
	a.focusComposer()
}

func formatBangOutputForAI(cmd, output string, exitCode *int) string {
	cleanCmd := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cmd), "!"))
	cleanOut := strings.TrimRight(output, "\r\n")
	if len(cleanOut) > maxBangSendToAIBytes {
		cleanOut = truncateUTF8Bytes(cleanOut, maxBangSendToAIBytes) + "\n… [truncated]"
	}
	if cleanOut == "" {
		if exitCode != nil && *exitCode != 0 {
			cleanOut = fmt.Sprintf("(no output; exit code %d)", *exitCode)
		} else {
			cleanOut = "(no output)"
		}
	}
	fence := markdownFenceFor(cleanOut)
	return fmt.Sprintf("Output of `!%s`:\n%s\n%s\n%s\n\n", cleanCmd, fence, cleanOut, fence)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func markdownFenceFor(body string) string {
	fence := "```"
	for strings.Contains(body, fence) {
		fence += "`"
	}
	return fence
}

func (a *App) buildUserPromptNodeLocked(u *TurnItem) tern.Element {
	var kids []tern.Element
	rawPrompt := u.Text
	rawImages := slices.Clone(u.Images)
	var toolKids []tern.Element
	if u.Steered {
		toolKids = append(toolKids, ui.Badge{
			Common: ui.Common{Key: "steered", Tone: ui.ToneAccent, Title: "Sent mid-turn to steer the active run"},
			Text:   "steered",
		})
	}
	if strings.TrimSpace(rawPrompt) != "" {
		toolKids = append(toolKids, ui.Icon{
			Common: ui.Common{
				Key:   "copy",
				Role:  "omp.user.tool",
				Title: "Copy message",
				Aria:  "Copy message",
				OnClick: func(*tern.Action) {
					if err := writeSystemClipboard(rawPrompt); err != nil {
						a.pushToast("error", "Clipboard copy failed: "+err.Error())
					} else {
						a.pushToast("success", "Copied message to clipboard")
					}
				},
			},
			Name: ui.IconCopy,
		})
	}
	if strings.TrimSpace(rawPrompt) != "" || len(rawImages) > 0 {
		toolKids = append(toolKids, ui.Icon{
			Common: ui.Common{
				Key:   "edit",
				Role:  "omp.user.tool",
				Title: "Load into composer to edit & resend",
				Aria:  "Load into composer to edit & resend",
				OnClick: func(*tern.Action) {
					a.loadMessageIntoComposer(rawPrompt, rawImages)
				},
			},
			Name: ui.IconPen,
		})
	}
	if !u.StartedAt.IsZero() {
		if len(toolKids) > 0 {
			toolKids = append(toolKids, ui.Text{Common: ui.Common{Key: "dot"}, Text: "·"})
		}
		toolKids = append(toolKids, ui.Text{
			Common: ui.Common{Key: "time", Role: "omp.user.time", Title: u.StartedAt.Local().Format("Jan 2 15:04:05")},
			Spans:  []ui.Span{{T: u.StartedAt.Local().Format("15:04"), S: "dim mono"}},
		})
	}
	if len(toolKids) > 0 {
		kids = append(kids, ui.Row{
			Common:   ui.Common{Key: "tools", Role: "omp.user.tools"},
			Gap:      ui.GapXS,
			Align:    ui.AlignCenter,
			Children: toolKids,
		})
	}
	if imgRow := a.buildImageStripLocked("images", "omp.user.images", "omp.user.image", u.Images); imgRow != nil {
		kids = append(kids, imgRow)
	}
	if len(u.Files) > 0 {
		var spans []ui.Span
		for i, f := range u.Files {
			if i > 0 {
				spans = append(spans, ui.Span{T: "  "})
			}
			spans = append(spans, ui.Span{T: formatAtMentionToken(f), S: "path accent"})
		}
		kids = append(kids, ui.Text{Common: ui.Common{Key: "files"}, Spans: spans})
	}
	if strings.TrimSpace(u.Text) != "" {
		kids = append(kids, ui.Md{
			Common: ui.Common{
				Key:     "text",
				Actions: &ui.Actions{Menu: []ui.MenuEntry{ui.MenuAct("copy")}},
			},
			Cwd:  a.cwd,
			Text: u.Text,
		})
	}
	return ui.Card{
		Common:   ui.Common{Key: u.ID, Role: "omp.user", Tone: "user"},
		Children: kids,
	}
}

func (a *App) buildTurnItemNodeLocked(it *TurnItem) tern.Element {
	switch it.Kind {
	case ItemThought:
		return a.buildStandaloneThoughtTraceLocked(it)

	case ItemTool:
		if it.Tool == nil {
			return nil
		}
		if a.isHiddenTurnItemLocked(it) {
			return nil
		}
		if _, isFrontPerm := a.effectiveToolRunStateLocked(it.Tool); isFrontPerm {
			return a.buildToolCardLocked(it.ID, it.Tool)
		}
		if it.Tool.IsQuestion {
			return a.buildQuestionToolSummaryLocked(it.ID, it.Tool)
		}
		return a.buildToolCardLocked(it.ID, it.Tool)

	case ItemSubagent:
		if it.Tool == nil {
			return nil
		}
		if _, isFrontPerm := a.effectiveToolRunStateLocked(it.Tool); isFrontPerm {
			return a.buildToolCardLocked(it.ID, it.Tool)
		}
		return a.buildSubagentNodeLocked(it.ID, it.Tool)

	case ItemMessage:
		hasText := strings.TrimSpace(it.Text) != ""
		hasImgs := len(it.Images) > 0
		if !hasText && !hasImgs {
			return nil
		}
		if !hasImgs {
			return ui.Md{
				Common: ui.Common{
					Key:     it.ID,
					Actions: &ui.Actions{Menu: []ui.MenuEntry{ui.MenuAct("copy")}},
				},
				Text:   it.Text,
				Stream: it.Streaming,
				Cwd:    a.cwd,
			}
		}
		var kids []tern.Element
		if hasText {
			kids = append(kids, ui.Md{
				Common: ui.Common{
					Key:     "text",
					Actions: &ui.Actions{Menu: []ui.MenuEntry{ui.MenuAct("copy")}},
				},
				Text:   it.Text,
				Stream: it.Streaming,
				Cwd:    a.cwd,
			})
		}
		if imgRow := a.buildImageStripLocked("images", "omp.user.images", "omp.user.image", it.Images); imgRow != nil {
			kids = append(kids, imgRow)
		}
		return ui.Col{
			Common:   ui.Common{Key: it.ID, Role: "tagy.assistant.media"},
			Gap:      ui.GapSM,
			Children: kids,
		}

	case ItemNotice:
		return it.Notice
	}
	return nil
}

func (a *App) buildQuestionToolSummaryLocked(key string, t *ToolEntry) tern.Element {
	isActive := t.Status == "pending" || t.Status == "in_progress" || t.Status == "running" || t.Status == "ask"
	if isActive && len(t.QuestionSummary) == 0 {
		return nil
	}
	if len(t.QuestionSummary) == 0 && strings.TrimSpace(t.Output) == "" && t.Status == "cancelled" {
		return nil
	}

	var body []tern.Element
	title := "Clarifying Question"
	if len(t.QuestionPrompts) > 1 || len(t.QuestionSummary) > 1 {
		title = "Clarifying Questions"
	}

	switch {
	case len(t.QuestionSummary) > 0:
		qaBlocks := make([]tern.Element, 0, len(t.QuestionSummary))
		for i, qa := range t.QuestionSummary {
			var ansSpans []ui.Span
			if qa.Skipped {
				ansSpans = []ui.Span{
					{T: "→ ", S: "dim"},
					{T: firstNonEmptyStr(qa.Answer, "Skipped"), S: "dim"},
				}
			} else {
				ansSpans = []ui.Span{
					{T: "→ ", S: "accent"},
					{T: qa.Answer, S: "strong"},
				}
			}
			qaBlocks = append(qaBlocks, ui.Col{
				Common: ui.Common{Key: fmt.Sprintf("qa_%d", i), Role: "tagy.qa.item"},
				Gap:    ui.GapXS,
				Children: ui.Nodes(
					ui.Text{
						Common: ui.Common{Key: "q", Role: "tagy.qa.prompt"},
						Spans:  []ui.Span{{T: qa.Prompt, S: "muted"}},
						Wrap:   ui.WrapWord,
					},
					ui.Text{
						Common: ui.Common{Key: "a", Role: "tagy.qa.answer"},
						Spans:  ansSpans,
						Wrap:   ui.WrapWord,
					},
				),
			})
		}
		body = append(body, ui.Col{
			Common:   ui.Common{Key: "qa_list", Role: "tagy.qa.list"},
			Gap:      ui.GapNone,
			Children: qaBlocks,
		})
	case len(t.QuestionPrompts) > 0:
		for i, p := range t.QuestionPrompts {
			body = append(body, ui.Text{
				Common: ui.Common{Key: fmt.Sprintf("q%d", i)},
				Spans:  []ui.Span{{T: p, S: "muted"}},
				Wrap:   ui.WrapWord,
			})
		}
		if out := strings.TrimSpace(t.Output); out != "" {
			body = append(body, ui.Md{Common: ui.Common{Key: "ans"}, Text: out})
		}
	case strings.TrimSpace(t.Output) != "":
		body = append(body, ui.Md{Common: ui.Common{Key: "ans"}, Text: strings.TrimSpace(t.Output)})
	}

	return ui.Tool{
		CommonWithoutTitle: ui.CommonWithoutTitle{Key: key},
		Name:               "sparkle",
		Title:              ui.T(title),
		Status:             mapToolRunState(t.Status),
		Children:           body,
	}
}

func (a *App) buildToolCardLocked(key string, t *ToolEntry) tern.Element {
	iconName, verb := classifyToolVerb(t)
	targetText := firstNonEmptyStr(firstLineOnly(t.Target), t.Title)
	targetKind := t.TargetKind
	runState, isFrontPerm := a.effectiveToolRunStateLocked(t)
	userExpandOverride, hasExplicitOverride := a.foldOverrides[key]

	var meta []ui.Rich
	var body []tern.Element
	forceInline := false

	if t.OrchKind != "" {
		iconName, verb, targetText, targetKind, meta, body, forceInline = a.buildOrchToolPresentationLocked(t, runState)
	} else {
		trimmedTitle := strings.TrimSpace(t.Title)
		trimmedTarget := strings.TrimSpace(t.Target)
		if trimmedTitle != "" && !strings.EqualFold(trimmedTitle, trimmedTarget) && !strings.EqualFold(trimmedTitle, t.Name) {
			if len([]rune(trimmedTitle)) <= 42 {
				meta = append(meta, ui.Spans(ui.Span{T: trimmedTitle, S: "muted"}))
			}
		}

		totalAdd, totalDel := 0, 0
		for i, d := range t.Diffs {
			totalAdd += d.Added
			totalDel += d.Deleted
			diffEl := ui.Diff{
				Common: ui.Common{Key: fmt.Sprintf("diff%d", i)},
				Path:   d.Path,
				Mode:   ui.DiffAuto,
			}
			if len(d.Hunks) > 0 {
				diffEl.Hunks = d.Hunks
			} else {
				diffEl.Text = d.Unified
			}
			body = append(body, diffEl)
		}
		if totalAdd > 0 || totalDel > 0 {
			meta = append(meta, ui.Spans(
				ui.Span{T: fmt.Sprintf("+%d", totalAdd), S: "ins mono"},
				ui.Span{T: " "},
				ui.Span{T: fmt.Sprintf("−%d", totalDel), S: "del mono"},
			))
		}
	}

	trimmedTitle := strings.TrimSpace(t.Title)
	trimmedTarget := strings.TrimSpace(t.Target)
	intentTip := ""
	if t.OrchKind == "" && trimmedTitle != "" && !strings.EqualFold(trimmedTitle, trimmedTarget) && !strings.EqualFold(trimmedTitle, t.Name) {
		intentTip = trimmedTitle
	}

	hasDiff := len(t.Diffs) > 0
	hasImages := len(t.Images) > 0
	hasError := runState == ui.Errored || (t.ExitCode != nil && *t.ExitCode != 0)
	collapsed := !a.expandAll && !hasDiff && !hasImages && !hasError && runState == ui.Done
	if isFrontPerm {
		collapsed = false
	} else if hasExplicitOverride {
		collapsed = !userExpandOverride
	}

	if t.OrchKind == "" {
		showFullCmd := t.Command != "" && (strings.Contains(t.Command, "\n") || len([]rune(t.Command)) > 48 || isFrontPerm || (hasExplicitOverride && userExpandOverride))
		if showFullCmd {
			body = append(body, ui.Code{
				Common: ui.Common{Key: "cmd"},
				Lang:   "bash",
				Text:   t.Command,
				Wrap:   true,
			})
		}
		if out := strings.TrimRight(t.Output, "\r\n"); out != "" {
			ansiNode := ui.Ansi{
				Common: ui.Common{Key: "out", Role: "omp.tool.bash.output"},
				Text:   out,
				Follow: runState == ui.Running,
			}
			if runState == ui.Running && !(hasExplicitOverride && userExpandOverride) {
				ansiNode.Preview = ui.PreviewTail(6)
			}
			body = append(body, ansiNode)
		}
		if imgRow := a.buildImageStripLocked("images", "omp.user.images", "omp.user.image", t.Images); imgRow != nil {
			body = append(body, imgRow)
		}
	} else if hasError {
		if out := strings.TrimSpace(t.cleanOutputText()); out != "" {
			body = append(body, ui.Ansi{
				Common: ui.Common{Key: "err_out"},
				Text:   limitLines(out, 24),
			})
		}
	}

	isReadOrSearch := iconName == "read" || iconName == "search"
	var frame ui.ToolFrame
	if (forceInline || isReadOrSearch) && !hasDiff && !hasImages && !isFrontPerm && !hasError {
		frame = ui.FrameInline
	}

	var copyParts []string
	if t.Command != "" {
		copyParts = append(copyParts, "$ "+t.Command)
	}
	for _, d := range t.Diffs {
		if d.Unified != "" {
			copyParts = append(copyParts, d.Unified)
		}
	}
	cleanOut := t.cleanOutputText()
	if cleanOut != "" {
		copyParts = append(copyParts, cleanOut)
	}
	copyPayload := strings.Join(copyParts, "\n\n")

	toolActions := make(map[string]func(*tern.Action))
	var pickerTools []ui.PickerAction
	if copyPayload != "" {
		pickerTools = append(pickerTools, ui.PickerAction{ID: "copy", Label: "Copy"})
		toolActions["copy"] = func(*tern.Action) {
			if err := writeSystemClipboard(copyPayload); err != nil {
				a.pushToast("error", "Clipboard copy failed: "+err.Error())
			} else {
				a.pushToast("success", "Copied to clipboard")
			}
		}
	}
	isBangCompleted := strings.HasSuffix(t.ID, "_bang") && (runState == ui.Done || runState == ui.Errored || (runState == ui.Cancelled && cleanOut != ""))
	if isBangCompleted {
		bangCmd := firstNonEmptyStr(t.Command, t.Target)
		bangOut := cleanOut
		var bangExit *int
		if t.ExitCode != nil {
			code := *t.ExitCode
			bangExit = &code
		}
		pickerTools = append(pickerTools, ui.PickerAction{ID: "send_to_ai", Label: "Send to AI"})
		toolActions["send_to_ai"] = func(*tern.Action) {
			a.prefillBangOutputToComposer(bangCmd, bangOut, bangExit)
		}
	}

	var askSpec *ui.ToolAsk
	var confirmLook ui.ToolConfirm
	if isFrontPerm && len(a.permQueue) > 0 {
		req := a.permQueue[0].Req
		confirmLook = ui.ConfirmCard
		offersAlways := slices.ContainsFunc(req.Options, func(o acp.PermissionOption) bool {
			return strings.Contains(o.Kind, "allow_always")
		})
		var alwaysOpt ui.Always
		if !offersAlways {
			alwaysOpt = ui.NoAlways
		}
		askPrompt := "Allow " + firstNonEmptyStr(trimmedTitle, t.Name, "this action") + " to proceed?"
		if len(a.permQueue) > 1 {
			askPrompt += fmt.Sprintf(" (+%d queued)", len(a.permQueue)-1)
		}
		askSpec = &ui.ToolAsk{
			Text:   askPrompt,
			Allow:  "Allow",
			Deny:   "Deny",
			Always: alwaysOpt,
		}
		resolveFromCard := func(allow, always bool) {
			var focusBack bool
			var steers []promptLaunch
			a.mu.Lock()
			a.resolvePermissionLocked(allow, always, false)
			focusBack = len(a.permQueue) == 0
			steers = a.dispatchPendingSteersLocked()
			a.mu.Unlock()
			a.requestRedraw()
			if focusBack {
				a.focusComposer()
			}
			a.launchPrompts(steers)
		}
		toolActions["allow"] = func(*tern.Action) { resolveFromCard(true, false) }
		toolActions["always"] = func(*tern.Action) { resolveFromCard(true, true) }
		toolActions["deny"] = func(*tern.Action) { resolveFromCard(false, false) }
	}

	if len(toolActions) == 0 {
		toolActions = nil
	}

	node := ui.Tool{
		CommonWithoutTitle: ui.CommonWithoutTitle{
			Key:      key,
			OnAction: toolActions,
			OnToggle: func(ev *tern.Toggle) {
				a.mu.Lock()
				a.foldOverrides[key] = !ev.Collapsed
				a.bumpViewCacheLocked()
				a.mu.Unlock()
				a.requestRedraw()
			},
		},
		Name:        iconName,
		Title:       ui.T(verb),
		Target:      ui.T(targetText),
		TargetKind:  targetKind,
		Intent:      intentTip,
		Meta:        meta,
		Status:      runState,
		Frame:       frame,
		Confirm:     confirmLook,
		Ask:         askSpec,
		Approved:    t.Approved,
		Collapsible: len(body) > 0 && !isFrontPerm,
		Collapsed:   &collapsed,
		Children:    body,
	}
	if t.ExitCode != nil && *t.ExitCode != 0 {
		node.Exit = *t.ExitCode
	}
	if runState == ui.Running {
		node.Age = a.liveAgeMsLocked("tool:"+key, t.StartedAt)
	} else if runState != ui.Asking && !t.StartedAt.IsZero() && !t.EndedAt.IsZero() && t.EndedAt.After(t.StartedAt) {
		took := float64(t.EndedAt.Sub(t.StartedAt).Milliseconds())
		node.Took = &took
	}
	if len(pickerTools) > 0 {
		node.Tools = pickerTools
	}
	return node
}

func (a *App) resolveOrchTargetNameLocked(idOrName string) string {
	trimmed := strings.TrimSpace(idOrName)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, a.sessionID) {
		return "parent"
	}
	if rec := a.subagents.RecordByRef(trimmed); rec != nil && rec.DisplayName != "" {
		return rec.DisplayName
	}
	for _, rec := range a.subagents.Records {
		if strings.EqualFold(rec.Ref, trimmed) || strings.EqualFold(rec.DisplayName, trimmed) {
			return rec.DisplayName
		}
	}
	for _, m := range a.swarm.Members {
		if m.ConversationID == trimmed || strings.EqualFold(m.Name, trimmed) {
			if strings.HasPrefix(m.Name, "@") {
				return m.Name
			}
			return "@" + m.Name
		}
	}
	if len(trimmed) >= 24 && strings.Contains(trimmed, "-") {
		return trimmed[:8]
	}
	return trimmed
}

func (a *App) buildOrchToolPresentationLocked(t *ToolEntry, runState ui.RunState) (
	iconName string,
	verb string,
	target string,
	targetKind ui.TargetKind,
	meta []ui.Rich,
	body []tern.Element,
	forceInline bool,
) {
	forceInline = true
	targetKind = ui.TargetText
	switch t.OrchKind {
	case "manage_list":
		iconName = "agent"
		verb = "Subagents"
		if runState == ui.Running || runState == ui.Pending {
			target = "checking…"
			return
		}
		if len(t.OrchRows) == 0 {
			outLower := strings.ToLower(t.Output)
			if strings.Contains(outLower, "no active") || strings.Contains(outLower, "0 active") {
				target = "none active"
			} else {
				target = "checked status"
			}
			return
		}
		activeCount := 0
		rows := make([]ui.TableRow, 0, len(t.OrchRows))
		for i, r := range t.OrchRows {
			name := firstNonEmptyStr(a.resolveOrchTargetNameLocked(r.ConversationID), r.Role, r.ConversationID)
			stText := strings.TrimSpace(r.State)
			stTone := ui.ToneMuted
			if r.ConversationID != "" {
				if rec := a.subagents.RecordByRef(r.ConversationID); rec != nil {
					switch rec.Status {
					case "done":
						stText = "done"
						stTone = ui.ToneSuccess
					case "stopped":
						stText = "stopped"
						stTone = ui.ToneWarning
					case "failed":
						stText = "failed"
						stTone = ui.ToneError
					default:
						stText = "running"
						stTone = ui.ToneAccent
					}
				}
			}
			if strings.EqualFold(stText, "running") || strings.EqualFold(stText, "waiting_for_input") {
				activeCount++
				if stText == "waiting_for_input" {
					stTone = ui.ToneWarning
				} else {
					stTone = ui.ToneAccent
				}
			}
			detail := strings.TrimSpace(r.StateDetail)
			if rec := a.subagents.RecordByRef(r.ConversationID); rec != nil && rec.Status == "done" && strings.HasPrefix(strings.ToLower(detail), "send_message") {
				detail = "reported to parent"
			}
			rows = append(rows, ui.TableRow{
				ID: fmt.Sprintf("sub_%d", i),
				Cells: map[string]ui.Cell{
					"agent":  ui.T(name),
					"status": ui.BadgeCell{Text: firstNonEmptyStr(stText, "unknown"), Tone: stTone},
					"detail": ui.T(truncateSingleLine(firstNonEmptyStr(detail, "—"), 64)),
				},
			})
		}
		doneCount := len(t.OrchRows) - activeCount
		target = fmt.Sprintf("%d listed", len(t.OrchRows))
		if activeCount > 0 && doneCount > 0 {
			meta = append(meta, ui.T(fmt.Sprintf("%d active · %d done", activeCount, doneCount)))
		} else if activeCount > 0 {
			meta = append(meta, ui.T(fmt.Sprintf("%d active", activeCount)))
		} else if doneCount > 0 {
			meta = append(meta, ui.T(fmt.Sprintf("%d done", doneCount)))
		}
		body = append(body, ui.Table{
			Common: ui.Common{Key: "sub_tbl"},
			Cols: []ui.Column{
				{ID: "agent", Head: ui.T("Agent"), Mono: true},
				{ID: "status", Head: ui.T("Status")},
				{ID: "detail", Head: ui.T("Activity"), Grow: 1},
			},
			Rows: rows,
		})

	case "manage_kill":
		iconName = "stop"
		verb = "Stop subagent"
		if len(t.OrchTargetIDs) > 1 {
			verb = "Stop subagents"
		}
		names := make([]string, 0, len(t.OrchTargetIDs))
		for _, id := range t.OrchTargetIDs {
			if n := a.resolveOrchTargetNameLocked(id); n != "" {
				names = append(names, n)
			}
		}
		target = firstNonEmptyStr(strings.Join(names, ", "), "selected")

	case "manage_kill_all":
		iconName = "stop"
		verb = "Stop subagents"
		target = "all active"

	case "send_message":
		iconName = "message"
		verb = "Message"
		var recName string
		if len(t.OrchTargetIDs) > 0 {
			recName = a.resolveOrchTargetNameLocked(t.OrchTargetIDs[0])
		}
		target = firstNonEmptyStr(recName, "agent")
		if preview := truncateSingleLine(strings.TrimSpace(t.OrchBody), 56); preview != "" {
			meta = append(meta, ui.Spans(ui.Span{T: preview, S: "muted"}))
		}
		if full := strings.TrimSpace(t.OrchBody); full != "" {
			body = append(body, ui.Md{
				Common: ui.Common{Key: "msg"},
				Text:   full,
				Cwd:    a.cwd,
			})
		}

	case "define_subagent":
		iconName = "agent"
		verb = "Define agent"
		if len(t.OrchTargetIDs) > 0 {
			target = t.OrchTargetIDs[0]
		}
		target = firstNonEmptyStr(target, "custom")
		if preview := truncateSingleLine(strings.TrimSpace(t.OrchBody), 56); preview != "" {
			meta = append(meta, ui.Spans(ui.Span{T: preview, S: "muted"}))
		}
		if desc := strings.TrimSpace(t.OrchBody); desc != "" {
			body = append(body, ui.Md{
				Common: ui.Common{Key: "desc"},
				Text:   desc,
				Cwd:    a.cwd,
			})
		}

	default:
		iconName, verb = classifyToolVerb(t)
		target = firstNonEmptyStr(firstLineOnly(t.Target), t.Title)
		targetKind = t.TargetKind
	}
	return
}

func (a *App) subagentRoleOccurrenceLocked(target *ToolEntry) int {
	if target == nil {
		return 0
	}
	role := strings.TrimSpace(target.SubagentRole)
	count := 0
	for _, turn := range a.turns {
		for _, it := range turn.Items {
			if it.Tool == nil {
				continue
			}
			if it.Tool == target {
				return count
			}
			if it.Tool.IsSubagent && !strings.EqualFold(it.Tool.Name, "swarm") && strings.EqualFold(strings.TrimSpace(it.Tool.SubagentRole), role) {
				count++
			}
		}
	}
	return count
}

func (a *App) buildSubagentNodeLocked(key string, t *ToolEntry) tern.Element {
	isSwarm := strings.EqualFold(t.Name, "swarm")
	var tracked *SubagentRecord
	if !isSwarm {
		tracked = a.subagents.RecordForToolEntry(t, a.subagentRoleOccurrenceLocked(t))
	}

	state := mapAgentState(t.Status)
	if state == ui.AgentPending && !t.StartedAt.IsZero() {
		state = ui.AgentRunning
	}
	stats := &ui.AgentStats{}
	var activeTool *ui.AgentTool
	modelBadge := compactSubagentModelBadge(t.SubagentModel)
	if tracked != nil {
		state = subagentAgentState(tracked.Status)
		stats.Tools = tracked.ToolCount
		if tracked.TotalTokens > 0 {
			toks := float64(tracked.TotalTokens)
			stats.Tokens = &toks
		}
		if ms, running := tracked.durationMs(time.Now()); !tracked.StartedAt.IsZero() {
			if running {
				stats.Age = a.liveAgeMsLocked("agent:"+key, tracked.StartedAt)
			} else if ms > 0 {
				took := ms
				stats.Took = &took
			}
		}
		if tracked.isActive() && len(tracked.RecentEvents) > 0 {
			last := tracked.RecentEvents[len(tracked.RecentEvents)-1]
			activeTool = &ui.AgentTool{
				Name:   last.Tool,
				Intent: last.Target,
			}
		}
		if m := compactSubagentModelBadge(firstNonEmptyStr(tracked.Model, t.SubagentModel)); m != "" {
			modelBadge = m
		}
	} else if state == ui.AgentRunning {
		stats.Age = a.liveAgeMsLocked("agent:"+key, t.StartedAt)
	} else if !t.StartedAt.IsZero() && !t.EndedAt.IsZero() && t.EndedAt.After(t.StartedAt) {
		took := float64(t.EndedAt.Sub(t.StartedAt).Milliseconds())
		stats.Took = &took
	}

	roleName := firstNonEmptyStr(t.SubagentRole, t.Title, "Subagent")
	if tracked != nil && tracked.DisplayName != "" {
		roleName = tracked.DisplayName
	}
	var badges []ui.Chip
	for _, b := range classifyOrchestrationBadges(roleName, t.SubagentType, t.SubagentWorkspace) {
		badges = append(badges, ui.Chip{Text: b})
	}

	var kids []tern.Element
	var onClick func(*tern.Action)
	var titleTip string
	if isSwarm {
		if out := strings.TrimSpace(t.Output); out != "" {
			kids = append(kids, ui.Md{Common: ui.Common{Key: "out"}, Text: out})
		}
		titleTip = "Open Swarm Workspace (Alt+S)"
		onClick = func(*tern.Action) {
			a.mu.Lock()
			a.openSwarmWorkspaceLocked("")
			a.mu.Unlock()
			a.requestRedraw()
		}
	} else if tracked != nil {
		ref := tracked.Ref
		titleTip = "Click to inspect " + tracked.DisplayName + " live transcript"
		openTranscript := func(*tern.Action) {
			a.mu.Lock()
			a.openSubagentViewLocked(ref)
			a.mu.Unlock()
			a.requestRedraw()
		}
		onClick = openTranscript
		if preview := strings.TrimSpace(firstNonEmptyStr(tracked.ParentMessage, tracked.FinalReply)); preview != "" {
			kids = append(kids, ui.Md{Common: ui.Common{Key: "out"}, Text: preview, Cwd: a.cwd})
		} else if tracked.DoingLine != "" {
			kids = append(kids, ui.Text{
				Common: ui.Common{Key: "doing"},
				Spans:  []ui.Span{{T: tracked.DoingLine, S: "muted"}},
				Wrap:   ui.WrapWord,
			})
		}
		kids = append(kids, ui.Row{
			Common: ui.Common{Key: "actions"},
			Gap:    ui.GapXS,
			Align:  ui.AlignCenter,
			Children: ui.Nodes(
				ui.Button{
					Common:  ui.Common{Key: "open", OnClick: openTranscript},
					Text:    "Open transcript",
					Icon:    ui.IconEye,
					Variant: ui.ButtonDefault,
					Size:    ui.SizeSM,
				},
			),
		})
	} else if out := strings.TrimSpace(t.Output); out != "" && !strings.Contains(out, "Created the following subagent:") {
		kids = append(kids, ui.Md{Common: ui.Common{Key: "out"}, Text: out})
	}

	collapsed := !a.expandAll
	if ov, ok := a.foldOverrides[key]; ok {
		collapsed = !ov
	}

	taskSummary := firstNonEmptyStr(t.SubagentTask, t.Target)
	if tracked != nil && tracked.isActive() && tracked.DoingLine != "" {
		taskSummary = tracked.DoingLine
	}

	return ui.Agent{
		Common: ui.Common{
			Key:     key,
			Title:   titleTip,
			OnClick: onClick,
			OnToggle: func(ev *tern.Toggle) {
				a.mu.Lock()
				a.foldOverrides[key] = !ev.Collapsed
				a.bumpViewCacheLocked()
				a.mu.Unlock()
				a.requestRedraw()
			},
		},
		Name:        roleName,
		Agent:       firstNonEmptyStr(t.SubagentType, t.Name),
		Badges:      badges,
		Model:       modelBadge,
		Task:        ui.T(taskSummary),
		Status:      state,
		Stats:       stats,
		Tool:        activeTool,
		Collapsible: len(kids) > 0,
		Collapsed:   &collapsed,
		Children:    kids,
	}
}

func (a *App) buildTurnFooterNodeLocked(turn *ConversationTurn, f *TurnFooter) tern.Element {
	if f.Aborted {
		return ui.Text{
			Common: ui.Common{Key: "error", Role: "omp.assistant.abort"},
			Spans:  []ui.Span{{T: "Interrupted", S: "error"}},
		}
	}
	if f.ErrorText != "" {
		promptText := ""
		var promptImages []ImageAttachment
		if turn.User != nil {
			promptText = turn.User.Text
			promptImages = slices.Clone(turn.User.Images)
		}
		errMsg := f.ErrorText
		mkErrAction := func(key, label, tip string, fn func(*tern.Action)) tern.Element {
			return ui.Row{
				Common: ui.Common{
					Key:     key,
					Role:    "omp.error.action",
					Title:   tip,
					OnClick: fn,
				},
				Gap:      ui.GapXS,
				Align:    ui.AlignCenter,
				Children: ui.Nodes(ui.Text{Common: ui.Common{Key: "lbl"}, Text: label}),
			}
		}
		var actions []tern.Element
		if promptText != "" || len(promptImages) > 0 {
			actions = append(actions, mkErrAction("retry", "Retry", "Retry the failed turn", func(*tern.Action) {
				go a.SubmitPromptWithImages(promptText, promptImages)
			}))
		}
		actions = append(actions,
			mkErrAction("copy-error", "Copy error", "Copy the error message", func(*tern.Action) {
				if err := writeSystemClipboard(errMsg); err != nil {
					a.pushToast("error", "Clipboard copy failed: "+err.Error())
				} else {
					a.pushToast("success", "Copied error message to clipboard")
				}
			}),
			mkErrAction("switch-model", "Switch model", "Pick another model for this session", func(*tern.Action) {
				go a.OpenConfigPicker("model", "Select Model", ui.IconSparkle, "Search models…")
			}),
		)
		return ui.Card{
			Common: ui.Common{Key: "error", Role: "omp.error", Tone: ui.ToneError},
			Icon:   "x-circle",
			Head:   ui.Spans(ui.Span{T: "Request failed", S: "error strong"}),
			Children: ui.Nodes(
				ui.Text{
					Common: ui.Common{Key: "message", Role: "omp.error.message", Actions: &ui.Actions{Menu: []ui.MenuEntry{ui.MenuAct("copy")}}},
					Spans:  []ui.Span{{T: errMsg, S: "mono"}},
					Wrap:   ui.WrapWord,
				},
				ui.Row{Common: ui.Common{Key: "actions", Role: "omp.error.actions"}, Gap: ui.GapSM, Align: ui.AlignCenter, Children: actions},
			),
		}
	}

	var spans []ui.Span
	var kvItems []ui.Pair
	if f.Duration > 0 {
		d := formatDuration(f.Duration)
		spans = append(spans, ui.Span{T: d, S: "dim mono"})
		kvItems = append(kvItems, ui.Pair{K: ui.Spans(ui.Span{T: "Duration", S: "muted"}), V: ui.Spans(ui.Span{T: d, S: "mono"})})
	}
	if f.Usage.TotalTokens > 0 {
		if len(spans) > 0 {
			spans = append(spans, ui.Span{T: " · ", S: "dim"})
		}
		spans = append(spans, ui.Span{T: compactCount(f.Usage.TotalTokens) + " tokens", S: "dim mono"})
		kvItems = append(kvItems,
			ui.Pair{K: ui.Spans(ui.Span{T: "Input", S: "muted"}), V: ui.Spans(ui.Span{T: formatWithCommas(f.Usage.InputTokens), S: "mono"})},
		)
		if f.Usage.CachedReadTokens > 0 {
			kvItems = append(kvItems, ui.Pair{K: ui.Spans(ui.Span{T: "Cached", S: "muted"}), V: ui.Spans(ui.Span{T: formatWithCommas(f.Usage.CachedReadTokens), S: "mono"})})
		}
		if f.Usage.ThoughtTokens > 0 {
			kvItems = append(kvItems, ui.Pair{K: ui.Spans(ui.Span{T: "Reasoning", S: "muted"}), V: ui.Spans(ui.Span{T: formatWithCommas(f.Usage.ThoughtTokens), S: "mono"})})
		}
		kvItems = append(kvItems,
			ui.Pair{K: ui.Spans(ui.Span{T: "Output", S: "muted"}), V: ui.Spans(ui.Span{T: formatWithCommas(f.Usage.OutputTokens), S: "mono"})},
			ui.Pair{K: ui.Spans(ui.Span{T: "Total", S: "muted"}), V: ui.Spans(ui.Span{T: formatWithCommas(f.Usage.TotalTokens), S: "mono strong"})},
		)
	}
	if len(spans) == 0 {
		return nil
	}
	if f.Stopped != "" && f.Stopped != "end_turn" {
		spans = append(spans, ui.Span{T: " · " + f.Stopped, S: "dim mono"})
	}

	var hover ui.Hovercard
	if len(kvItems) > 1 {
		hover = ui.Hovercard{
			Element: ui.Card{
				Head:     ui.Spans(ui.Span{T: "Turn Breakdown", S: "strong"}),
				Children: ui.Nodes(ui.KV{Items: kvItems}),
			},
		}
	}

	var replyParts []string
	for _, it := range turn.Items {
		if it.Kind == ItemMessage && strings.TrimSpace(it.Text) != "" {
			replyParts = append(replyParts, strings.TrimSpace(it.Text))
		}
	}
	replyCopyText := strings.Join(replyParts, "\n\n")

	var usageKids []tern.Element
	if replyCopyText != "" {
		usageKids = append(usageKids,
			ui.Icon{
				Common: ui.Common{
					Key:   "copy",
					Role:  "omp.turn.copy",
					Title: "Copy answer",
					Aria:  "Copy answer",
					OnClick: func(*tern.Action) {
						if err := writeSystemClipboard(replyCopyText); err != nil {
							a.pushToast("error", "Clipboard copy failed: "+err.Error())
						} else {
							a.pushToast("success", "Copied answer to clipboard")
						}
					},
				},
				Name: ui.IconCopy,
			},
			ui.Text{Common: ui.Common{Key: "dot"}, Text: "·"},
		)
	}
	usageKids = append(usageKids, ui.Text{Common: ui.Common{Key: "text"}, Spans: spans})

	return ui.Row{
		Common: ui.Common{
			Key:       "turn-usage",
			Role:      "omp.turn.usage",
			Hovercard: hover,
		},
		Gap:      ui.GapXS,
		Align:    ui.AlignCenter,
		Children: usageKids,
	}
}

func classifyToolVerb(t *ToolEntry) (icon string, verb string) {
	lower := strings.ToLower(t.Name)
	switch {
	case lower == "run_command" || t.Kind == "execute":
		return "bash", "Run"
	case lower == "read_file" || t.Kind == "read":
		return "read", "Read"
	case lower == "edit_file" || lower == "write_file" || t.Kind == "edit":
		return "edit", "Edit"
	case lower == "search_web" || lower == "web_search":
		return "search", "Web Search"
	case strings.Contains(lower, "search") || strings.Contains(lower, "find") || strings.Contains(lower, "grep") || t.Kind == "search":
		return "search", "Search"
	case strings.HasPrefix(lower, "mcp__"):
		parts := strings.SplitN(strings.TrimPrefix(t.Name, "mcp__"), "__", 2)
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return "tool", "MCP · " + parts[0] + "/" + parts[1]
		}
		return "tool", strings.TrimPrefix(t.Name, "mcp__")
	default:
		if t.Name != "" {
			return "tool", t.Name
		}
		return "tool", "Tool"
	}
}

func (a *App) effectiveToolRunStateLocked(t *ToolEntry) (ui.RunState, bool) {
	if t == nil {
		return ui.Pending, false
	}
	isFrontPerm := len(a.permQueue) > 0 && t.ID != "" && a.permQueue[0].Req.ToolCall.ToolCallID == t.ID
	if isFrontPerm {
		return ui.Asking, true
	}
	st := mapToolRunState(t.Status)
	if st == ui.Pending && !t.StartedAt.IsZero() && t.EndedAt.IsZero() {
		return ui.Running, false
	}
	return st, false
}

func mapToolRunState(status string) ui.RunState {
	switch status {
	case "ask":
		return ui.Asking
	case "in_progress", "running":
		return ui.Running
	case "completed", "done":
		return ui.Done
	case "failed", "error":
		return ui.Errored
	case "cancelled":
		return ui.Cancelled
	default:
		return ui.Pending
	}
}

func mapAgentState(status string) ui.AgentState {
	switch status {
	case "in_progress", "running":
		return ui.AgentRunning
	case "completed", "done":
		return ui.AgentDone
	case "failed", "error":
		return ui.AgentFailed
	case "cancelled":
		return ui.AgentAborted
	default:
		return ui.AgentPending
	}
}
