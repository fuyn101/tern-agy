package ui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

func (a *App) buildDockRegionLocked() tern.Nodes {
	var dock tern.Nodes

	planHUD, planFull := a.buildPlanNodesLocked()
	if planFull != nil {
		dock = append(dock, planFull)
	}

	if swDock := a.buildSwarmDockLocked(); swDock != nil {
		dock = append(dock, swDock)
	}

	if qNode := a.buildQueueNodeLocked(); qNode != nil {
		dock = append(dock, qNode)
	}

	wNode := a.buildWorkingLineLocked()
	trayNode, hasTrayCards := a.buildSubagentTrayLocked()
	var activityKids []tern.Element
	if wNode != nil {
		activityKids = append(activityKids, wNode)
	}
	if planHUD != nil {
		activityKids = append(activityKids, planHUD)
	}
	if len(activityKids) > 0 || hasTrayCards {
		dock = append(dock, ui.Row{
			Common:   ui.Common{Key: "activity", Role: "omp.hud.activity"},
			Gap:      ui.GapSM,
			Align:    ui.AlignCenter,
			Children: activityKids,
		})
	}
	if trayNode != nil {
		dock = append(dock, trayNode)
	}

	if hintNode := a.buildShortcutsHintLocked(); hintNode != nil {
		dock = append(dock, hintNode)
	}

	if len(a.elicQueue) > 0 {
		dock = append(dock, a.buildElicitationDockNodeLocked(a.elicQueue[0]))
	}

	if bypassNode := a.buildBypassRestartNodeLocked(); bypassNode != nil {
		dock = append(dock, bypassNode)
	}

	if authNode := a.buildAuthRecoveryNodeLocked(); authNode != nil {
		dock = append(dock, authNode)
	}

	dock = append(dock, a.buildComposerNodeLocked())
	return dock
}

func (a *App) buildPlanNodesLocked() (hud tern.Element, full tern.Element) {
	if len(a.plan) == 0 {
		return nil, nil
	}
	phases, hasOpen := buildPlanPhases(a.plan)
	if len(phases) == 0 {
		return nil, nil
	}
	if !hasOpen && !a.showPlan && !a.expandAll {
		return nil, nil
	}
	if a.showPlan || a.expandAll {
		return nil, ui.Row{
			Common: ui.Common{Key: "plan_row", Role: "tagy.dock.row"},
			Align:  ui.AlignCenter,
			Children: ui.Nodes(
				ui.Checklist{
					Common: ui.Common{
						Key:  "plan",
						Grow: 1,
					},
					Mode:   ui.ChecklistFull,
					Phases: phases,
				},
			),
		}
	}
	// Keep `omp.hud.todo` mounted as native `ChecklistHUD` so clicking the pill
	// opens Tern's floating `.sf-ck-pop` popover above the pill (matching `omp`),
	// auto-folding completed phases into full-ring `done/total` summary rows.
	return ui.Checklist{
		Common: ui.Common{
			Key:  "todo",
			Role: "omp.hud.todo",
		},
		Mode:   ui.ChecklistHUD,
		Phases: phases,
	}, nil
}

func buildPlanPhases(entries []acp.PlanEntry) ([]ui.Phase, bool) {
	type parsedItem struct {
		phase string
		text  string
		note  string
		state ui.TodoState
	}
	items := make([]parsedItem, 0, len(entries))
	hasExplicitPhase := false
	hasOpen := false
	for _, p := range entries {
		st := ui.TodoPending
		switch strings.ToLower(strings.TrimSpace(p.Status)) {
		case "completed", "done":
			st = ui.TodoDone
		case "in_progress", "active":
			st = ui.TodoActive
			hasOpen = true
		case "dropped", "skipped", "cancelled":
			st = ui.TodoDropped
		case "failed", "blocked", "error":
			st = ui.TodoBlocked
			hasOpen = true
		default:
			hasOpen = true
		}
		ph := strings.TrimSpace(p.Phase)
		if ph != "" {
			hasExplicitPhase = true
		}
		items = append(items, parsedItem{
			phase: ph,
			text:  p.DisplayText(),
			note:  strings.TrimSpace(p.Note),
			state: st,
		})
	}
	if len(items) == 0 {
		return nil, false
	}

	if !hasExplicitPhase {
		inferred := make([]string, len(items))
		stripped := make([]string, len(items))
		counts := make(map[string]int)
		structured := false
		for i, it := range items {
			ph, rest, isStruct := splitPlanPhasePrefix(it.text)
			if ph != "" && rest != "" {
				inferred[i] = ph
				stripped[i] = rest
				counts[ph]++
				if isStruct {
					structured = true
				}
			}
		}
		hasShared := false
		for _, c := range counts {
			if c >= 2 {
				hasShared = true
				break
			}
		}
		if len(counts) >= 2 && (structured || hasShared) {
			for i := range items {
				if inferred[i] != "" {
					items[i].phase = inferred[i]
					items[i].text = stripped[i]
				}
			}
			hasExplicitPhase = true
		}
	}

	if !hasExplicitPhase {
		todos := make([]ui.Todo, 0, len(items))
		for i, it := range items {
			todo := ui.Todo{
				ID:     strconv.Itoa(i),
				Text:   ui.T(it.text),
				Status: it.state,
			}
			if it.note != "" {
				todo.Note = ui.T(it.note)
			}
			todos = append(todos, todo)
		}
		return []ui.Phase{{ID: "plan", Items: todos}}, hasOpen
	}

	var phases []ui.Phase
	phaseIdx := make(map[string]int)
	for i, it := range items {
		title := firstNonEmptyStr(it.phase, "Tasks")
		key := strings.ToLower(title)
		idx, ok := phaseIdx[key]
		if !ok {
			idx = len(phases)
			phaseIdx[key] = idx
			pid := sanitizeKey(key)
			if pid == "" {
				pid = fmt.Sprintf("phase_%d", idx)
			}
			phases = append(phases, ui.Phase{
				ID:    "phase_" + pid,
				Title: ui.T(title),
			})
		}
		todo := ui.Todo{
			ID:     strconv.Itoa(i),
			Text:   ui.T(it.text),
			Status: it.state,
		}
		if it.note != "" {
			todo.Note = ui.T(it.note)
		}
		phases[idx].Items = append(phases[idx].Items, todo)
	}
	return phases, hasOpen
}

func splitPlanPhasePrefix(text string) (phase, rest string, structured bool) {
	s := strings.TrimSpace(text)
	if s == "" {
		return "", "", false
	}
	if strings.HasPrefix(s, "[") {
		if end := strings.Index(s, "]"); end > 1 {
			ph := strings.TrimSpace(s[1:end])
			rem := strings.TrimSpace(strings.TrimLeft(s[end+1:], ":-—–/：|"))
			if len([]rune(ph)) >= 1 && len([]rune(ph)) <= 40 && rem != "" {
				return ph, rem, true
			}
		}
	}
	for _, sep := range []string{": ", "： ", "：", " — ", " / ", " | "} {
		idx := strings.Index(s, sep)
		if idx <= 0 {
			continue
		}
		ph := strings.TrimSpace(s[:idx])
		rem := strings.TrimSpace(s[idx+len(sep):])
		rlen := len([]rune(ph))
		if rlen < 2 || rlen > 40 || rem == "" || strings.Contains(ph, "://") {
			continue
		}
		return ph, rem, looksLikeStructuredPhaseTitle(ph)
	}
	return "", "", false
}

func looksLikeStructuredPhaseTitle(ph string) bool {
	lower := strings.ToLower(strings.TrimSpace(ph))
	for _, pfx := range []string{"phase ", "stage ", "part ", "step ", "section ", "阶段", "第"} {
		if strings.HasPrefix(lower, pfx) {
			return true
		}
	}
	for _, roman := range []string{"i. ", "ii. ", "iii. ", "iv. ", "v. ", "vi. ", "vii. ", "viii. "} {
		if strings.HasPrefix(lower, roman) {
			return true
		}
	}
	return false
}

func (a *App) buildShortcutsHintLocked() tern.Element {
	if !a.showShortcuts || len(a.elicQueue) > 0 {
		return nil
	}
	pair := func(k, v string) ui.Pair {
		return ui.Pair{
			K: ui.Spans(ui.Span{T: k, S: "code"}),
			V: ui.Spans(ui.Span{T: v, S: "muted"}),
		}
	}
	return ui.Card{
		Common: ui.Common{Key: "shortcuts_hint", Role: "tagy.shortcuts.hint"},
		Head:   ui.Spans(ui.Span{T: "Shortcuts & Local Commands", S: "strong"}),
		End: ui.Button{
			Common: ui.Common{
				Key:   "close",
				Title: "Dismiss shortcuts (? or Esc)",
				OnClick: func(*tern.Action) {
					a.mu.Lock()
					a.showShortcuts = false
					a.forceFocus = true
					a.mu.Unlock()
					a.requestRedraw()
					a.focusComposer()
				},
			},
			Icon:    "x",
			Variant: ui.ButtonQuiet,
			Size:    ui.SizeSM,
		},
		Children: ui.Nodes(
			ui.KV{
				Common: ui.Common{Key: "kv"},
				Layout: ui.KVInline,
				Items: []ui.Pair{
					pair("Enter / Shift+Enter", "send / newline"),
					pair("Ctrl+P", "switch model & thinking effort"),
					pair("Alt+M", "steer mid-turn / flip queue mode"),
					pair("Shift+Tab", "cycle mode"),
					pair("Ctrl+V / Alt+V", "paste / image"),
					pair("Ctrl+O", "expand traces & tools"),
					pair("Alt+S / Alt+X", "Swarm Workspace / toggle bar"),
					pair("!<cmd>", "local shell"),
					pair("@file / @agent", "attach file or mention worker"),
					pair("/swarm board", "open live Swarm Workspace"),
					pair("/model · /effort · /mode", "session config"),
					pair("/usage · /context · /diff", "quota, context & git diff"),
					pair("/skills · /mcp · /plugin · /agents", "skills & integrations"),
					pair("/resume · /continue · /fork · /new · /exit", "session control"),
				},
			},
		),
	}
}

func (a *App) buildQueueNodeLocked() tern.Element {
	if len(a.queue) == 0 {
		return nil
	}
	var rows []tern.Element
	for i, q := range a.queue {
		qid := q.ID
		qtext := q.Text
		qimgs := slices.Clone(q.Images)
		summary := qtext
		if strings.TrimSpace(summary) == "" && len(qimgs) > 0 {
			if len(qimgs) == 1 {
				summary = "1 attached image"
			} else {
				summary = fmt.Sprintf("%d attached images", len(qimgs))
			}
		} else if len(qimgs) > 0 {
			summary = fmt.Sprintf("[%d img] %s", len(qimgs), summary)
		}
		rowKids := []tern.Element{
			ui.Icon{Common: ui.Common{Key: "icon"}, Name: ui.IconClock},
			ui.Text{
				Common:   ui.Common{Key: "text", Grow: 1},
				Text:     truncateSingleLine(summary, 90),
				Wrap:     ui.WrapNone,
				Truncate: ui.TruncateEnd,
			},
		}
		if i == 0 && len(a.queue) > 1 {
			rowKids = append(rowKids, ui.Badge{
				Common: ui.Common{
					Key:   "count",
					Role:  "omp.queue.count",
					Title: fmt.Sprintf("%d messages queued", len(a.queue)),
				},
				Text: fmt.Sprintf("%d queued", len(a.queue)),
			})
		}
		if q.SendWhenUnblocked {
			rowKids = append(rowKids, ui.Badge{
				Common: ui.Common{
					Key:   "steer_wait",
					Tone:  ui.ToneAccent,
					Title: "Will steer the running turn right after pending approval closes",
				},
				Text: "after approval",
			})
		} else if !q.IsBang && len(a.inFlightPrompts) > 0 && !a.bangRunning {
			rowKids = append(rowKids, ui.Row{
				Common: ui.Common{
					Key:   "send_now",
					Role:  "omp.queue.edit",
					Title: "Steer the active turn immediately with this message (Alt+M)",
					OnClick: func(*tern.Action) {
						go a.SteerQueuedByID(qid)
					},
				},
				Gap:      ui.GapXS,
				Align:    ui.AlignCenter,
				Children: ui.Nodes(ui.Text{Common: ui.Common{Key: "lbl"}, Text: "Send now"}),
			})
		}
		rowKids = append(rowKids,
			ui.Row{
				Common: ui.Common{
					Key:   "edit",
					Role:  "omp.queue.edit",
					Title: "Edit queued prompt",
					OnClick: func(*tern.Action) {
						a.mu.Lock()
						a.removeQueuedByIDLocked(qid)
						if qtext != "" {
							if a.composer.Empty() {
								a.composer.Set(qtext)
							} else {
								a.composer.Insert("\n" + qtext)
							}
						}
						if len(qimgs) > 0 {
							a.pendingImages = append(a.pendingImages, qimgs...)
						}
						a.forceFocus = true
						a.mu.Unlock()
						a.requestRedraw()
						a.focusComposer()
					},
				},
				Gap:      ui.GapXS,
				Align:    ui.AlignCenter,
				Children: ui.Nodes(ui.Text{Common: ui.Common{Key: "lbl"}, Text: "Edit"}),
			},
			ui.Row{
				Common: ui.Common{
					Key:   "drop",
					Role:  "omp.queue.edit",
					Title: "Remove queued prompt",
					OnClick: func(*tern.Action) {
						a.mu.Lock()
						a.removeQueuedByIDLocked(qid)
						a.mu.Unlock()
						a.requestRedraw()
					},
				},
				Align:    ui.AlignCenter,
				Children: ui.Nodes(ui.Text{Common: ui.Common{Key: "x"}, Text: "×"}),
			},
		)
		rows = append(rows, ui.Row{
			Common:   ui.Common{Key: qid, Role: "omp.queue.item", Title: "Queued follow-up"},
			Align:    ui.AlignCenter,
			Gap:      ui.GapSM,
			Children: rowKids,
		})
	}
	return ui.Col{
		Common:   ui.Common{Key: "queue", Role: "omp.queue"},
		Gap:      ui.GapXS,
		Children: rows,
	}
}

func (a *App) removeQueuedByIDLocked(id string) {
	a.queue = slices.DeleteFunc(a.queue, func(item queuedPrompt) bool {
		return item.ID == id
	})
}

func (a *App) buildWorkingLineLocked() tern.Element {
	if !a.running || len(a.permQueue) > 0 || len(a.elicQueue) > 0 {
		return nil
	}
	turnKey := "cur"
	if len(a.turns) > 0 {
		last := a.turns[len(a.turns)-1]
		turnKey = last.ID
		if len(last.Items) > 0 {
			return nil
		}
	}
	var workingAge float64
	if ptr := a.liveAgeMsLocked("working:"+turnKey, a.turnStart); ptr != nil {
		workingAge = *ptr
	}
	return ui.Row{
		Common: ui.Common{Key: "working", Role: "omp.working"},
		Align:  ui.AlignCenter,
		Gap:    ui.GapSM,
		Children: ui.Nodes(
			ui.Spinner{Common: ui.Common{Key: "spinner", Tone: ui.ToneAccent}, Style: ui.SpinnerStarburst},
			ui.Elapsed{Common: ui.Common{Key: "elapsed"}, Age: workingAge, Format: ui.ElapsedShort},
			ui.Text{Common: ui.Common{Key: "sep", Role: "omp.working.sep"}, Text: "·"},
			ui.Shimmer{Common: ui.Common{Key: "label", Role: "omp.working.label"}, Text: "Thinking…"},
			ui.Row{Common: ui.Common{Key: "fill", Grow: 1}},
		),
	}
}

// buildComposerNodeLocked builds the seated glass composer with top-edge context
// meter, attached image chips, live UTF-16 token decoration, and control bar.
func (a *App) buildComposerNodeLocked() tern.Element {
	cursor16 := a.composer.CursorUTF16()
	overlayBlocking := !a.isComposerActiveLocked()
	ghost := ""
	if !overlayBlocking && a.completion.Open() {
		cand := a.completion.Items[a.completion.Sel].Replacement
		if tok, _ := a.composer.ActiveToken(); strings.HasPrefix(cand, tok) && a.composer.cursor == len(a.composer.text) {
			ghost = strings.TrimSuffix(cand[len(tok):], " ")
		}
	}

	placeholder := "Ask Antigravity anything…"
	if a.subagents.ViewingRef != "" {
		placeholder = "Ask Antigravity (returns to main chat)…"
		if a.running {
			if a.queuedMessagesMode == "send-immediately" {
				placeholder = "Steer main chat… (Alt+M to queue)"
			} else {
				placeholder = "Queue a follow-up (main chat · Alt+M to steer)…"
			}
		}
	} else if a.running {
		if a.queuedMessagesMode == "send-immediately" {
			placeholder = "Steer active turn… (Alt+M to queue)"
		} else {
			placeholder = "Queue a follow-up… (Alt+M to steer)"
		}
	}

	editor := ui.Editor{
		Common: ui.Common{
			Key:  "input",
			Grow: 1,
			OnEdit: func(ev *tern.Edit) {
				a.mu.Lock()
				if a.isComposerActiveLocked() && a.composer.ApplyNativeEdit(ev.From, ev.To, ev.Text, ev.Cursor, ev.Len) {
					if ev.From != ev.To || ev.Text != "" {
						a.lastNativeEdit = time.Now()
						a.showShortcuts = false
					}
					a.refreshCompletionLocked(false)
				}
				a.mu.Unlock()
				a.requestRedraw()
			},
			OnUndo: func(*tern.Undo) {
				a.mu.Lock()
				if a.isComposerActiveLocked() {
					a.composer.Undo()
					a.refreshCompletionLocked(false)
				}
				a.mu.Unlock()
				a.requestRedraw()
			},
			OnSend: func(ev *tern.Send) {
				a.mu.Lock()
				allowed := a.isComposerActiveLocked()
				var textToSend string
				if allowed {
					a.lastNativeSend = time.Now()
					textToSend = firstNonEmptyStr(ev.Text, a.composer.String())
					a.composer.Reset()
					a.completion.Close()
					a.showShortcuts = false
				}
				a.mu.Unlock()
				if allowed {
					a.requestRedraw()
					go a.SubmitPrompt(textToSend)
				}
			},
			OnFocus: func(ev *tern.Focus) {
				a.mu.Lock()
				allowed := a.isComposerActiveLocked()
				sf := a.surface
				a.mu.Unlock()
				if allowed && sf != nil && !sf.Closed() {
					_ = sf.Focus(ev.ID)
				}
			},
		},
		Field: ui.Field{
			Text:        a.composer.String(),
			Cursor:      &cursor16,
			Decor:       a.composer.Decor(),
			Ghost:       ghost,
			Placeholder: ui.T(placeholder),
			Readonly:    overlayBlocking,
			Sendable:    !a.completion.Open() && !overlayBlocking,
		},
		MaxLines: 12,
	}

	var kids []tern.Element
	ctxUsed, ctxWin, ctxSubagent := a.effectiveContextUsageLocked()
	if ctxUsed > 0 && ctxWin > 0 && !a.completion.Open() {
		frac := min(1.0, float64(ctxUsed)/float64(ctxWin))
		warn, bad := 0.50, 0.90
		tip := fmt.Sprintf("%s / %s tokens (%.1f%%) · click for /context", formatWithCommas(ctxUsed), formatWithCommas(ctxWin), frac*100)
		if ctxSubagent != "" {
			tip = fmt.Sprintf("%s context: %s / %s tokens (%.1f%%)", ctxSubagent, formatWithCommas(ctxUsed), formatWithCommas(ctxWin), frac*100)
		}
		kids = append(kids, ui.Meter{
			Common: ui.Common{
				Key:     "context",
				Role:    "omp.composer.context",
				Title:   tip,
				OnClick: func(*tern.Action) { go a.ShowContextCard() },
			},
			Style:      ui.MeterBar,
			Value:      &frac,
			Thresholds: &ui.Thresholds{Warn: &warn, Bad: &bad},
			Label:      ui.T(fmt.Sprintf("%.0f%%", frac*100)),
			Total:      ui.T(compactContextLimit(ctxWin)),
		})
	}

	if focusHeader := a.buildComposerFocusHeaderLocked(); focusHeader != nil {
		kids = append(kids, focusHeader)
	}

	if chipsRow := a.buildComposerImageChipsLocked(); chipsRow != nil {
		kids = append(kids, chipsRow)
	}

	editorRow := ui.Row{
		Common:   ui.Common{Key: "body", Role: "omp.composer.line"},
		Gap:      ui.GapSM,
		Align:    ui.AlignStart,
		Children: ui.Nodes(editor),
	}
	kids = append(kids, editorRow, a.buildComposerBarLocked())

	var composerTone ui.Tone
	if a.running {
		composerTone = ui.TonePending
	}

	return ui.Col{
		Common: ui.Common{
			Key:   "composer",
			Role:  "omp.editor",
			Tone:  composerTone,
			Props: map[string]any{"composerPart": "composer"},
		},
		Gap:      ui.GapNone,
		Children: kids,
	}
}

func (a *App) buildComposerBarLocked() tern.Element {
	var leadIcon tern.Element
	switch {
	case a.effortLabel != "":
		leadIcon = ui.Effort{
			Common: ui.Common{
				Key:     "effort",
				Role:    "omp.composer.model.effort",
				Title:   "Thinking effort: " + a.effortLabel + " · click to cycle",
				OnClick: func(*tern.Action) { go a.CycleEffort() },
			},
			Level: mapEffortLevel(a.effortLabel),
		}
	case isOrchestratorModel(a.modelValue, a.modelLabel):
		leadIcon = ui.Icon{Common: ui.Common{Key: "icon", Tone: ui.ToneAccent}, Name: ui.IconLayers}
	default:
		leadIcon = ui.Icon{Common: ui.Common{Key: "icon"}, Name: "model"}
	}

	modelTitle := firstNonEmptyStr(a.welcomeModel, a.modelLabel)
	if a.effortLabel != "" {
		modelTitle += " · thinking: " + a.effortLabel
	} else if isOrchestratorModel(a.modelValue, a.modelLabel) {
		modelTitle += " · multi-agent auto-effort"
	}
	modelTitle += " (Ctrl+P)"

	modelChip := ui.Row{
		Common: ui.Common{
			Key:     "model",
			Role:    "omp.composer.model",
			Title:   modelTitle,
			Props:   map[string]any{"composerPart": "model"},
			OnClick: func(*tern.Action) { go a.OpenConfigPicker("model", "Select Model", ui.IconCpu, "Search models…") },
		},
		Gap:   ui.GapXS,
		Align: ui.AlignCenter,
		Children: ui.Nodes(
			leadIcon,
			ui.Text{
				Common: ui.Common{Key: "name"},
				Wrap:   ui.WrapNone,
				Text:   compactModelDisplayName(a.modelLabel),
			},
			ui.Icon{Common: ui.Common{Key: "chev"}, Name: "chev"},
		),
	}

	bar := []tern.Element{modelChip, a.buildComposerExtrasLocked()}

	if a.running {
		bar = append(bar, ui.Text{
			Common: ui.Common{
				Key:     "stop",
				Role:    "omp.composer.stop",
				Title:   "Stop  esc",
				Tone:    ui.ToneError,
				OnClick: func(*tern.Action) { go a.Interrupt() },
			},
			Text: "Stop",
		})
	} else {
		canSend := (strings.TrimSpace(a.composer.String()) != "" || len(a.pendingImages) > 0) && a.isComposerActiveLocked()
		var sendTone ui.Tone
		var onSendClick func(*tern.Action)
		if canSend {
			onSendClick = func(*tern.Action) {
				a.mu.Lock()
				txt := a.composer.String()
				hasImgs := len(a.pendingImages) > 0
				allowed := a.isComposerActiveLocked()
				if allowed && (strings.TrimSpace(txt) != "" || hasImgs) {
					a.composer.Reset()
					a.completion.Close()
					a.showShortcuts = false
				}
				a.mu.Unlock()
				if allowed && (strings.TrimSpace(txt) != "" || hasImgs) {
					a.requestRedraw()
					go a.SubmitPrompt(txt)
				}
			}
		} else {
			sendTone = ui.ToneMuted
		}
		bar = append(bar, ui.Kbd{
			Common: ui.Common{
				Key:     "send",
				Role:    "omp.composer.send",
				Title:   "Send  ↵",
				Tone:    sendTone,
				OnClick: onSendClick,
			},
			Keys: []string{"enter"},
		})
	}

	return ui.Row{
		Common: ui.Common{
			Key:   "bar",
			Role:  "omp.composer.bar",
			Props: map[string]any{"composerPart": "bar"},
		},
		Gap:      ui.GapSM,
		Align:    ui.AlignCenter,
		Children: bar,
	}
}

func (a *App) buildComposerExtrasLocked() tern.Element {
	var segs []tern.Element
	switch a.connState {
	case "starting":
		segs = append(segs, ui.Seg{
			Common:   ui.Common{Key: "state", Tone: ui.TonePending},
			Text:     "starting",
			Priority: 10,
			Children: ui.Nodes(ui.Spinner{Style: ui.SpinnerDots}),
		})
	case "error":
		if a.connErr != "" || a.authRequired {
			tip := firstNonEmptyStr(a.connErr, a.authErr, "Disconnected") + " · Click to reconnect"
			segs = append(segs, ui.Seg{
				Common: ui.Common{
					Key:     "state",
					Tone:    ui.ToneError,
					Title:   tip,
					OnClick: func(*tern.Action) { go a.Reconnect() },
				},
				Icon:     "x-circle",
				Text:     "disconnected",
				Priority: 10,
			})
		}
	}

	activeMode := firstNonEmptyStr(a.modeValue, "auto")
	modeTone := ui.ToneSuccess
	modeIcon := ui.IconBolt
	modeText := firstNonEmptyStr(a.modeLabel, prettyModeName(activeMode))
	modeTip := modeConsequenceHint(activeMode) + " · Click to choose mode · Shift+Tab to cycle"
	if a.skipPerms {
		modeTone = ui.ToneError
		modeIcon = ui.IconShieldAlert
		modeText = "Bypass"
		modeTip = "Bypass permissions enabled (auto-approves tool calls) · Click to switch mode or restart agy acp"
	} else {
		switch activeMode {
		case "accept-edits":
			modeTone = ui.ToneInfo
			modeIcon = ui.IconPen
		case "plan":
			modeTone = ui.ToneAccent
			modeIcon = ui.IconLayers
		case "default":
			modeTone = ui.ToneWarning
			modeIcon = "shield"
		}
	}
	if a.needsBypassRestartLocked() {
		modeText += " · restart"
	}
	segs = append(segs, ui.Seg{
		Common: ui.Common{
			Key:   "mode",
			Tone:  modeTone,
			Title: modeTip,
			OnClick: func(*tern.Action) {
				go a.OpenConfigPicker("mode", "Execution Mode", ui.IconSliders, "Search agent modes…")
			},
		},
		Icon:     modeIcon,
		Text:     modeText,
		Priority: 7,
	})

	if a.gitBranch != "" {
		segs = append(segs, ui.Seg{
			Common:   ui.Common{Key: "branch", Title: "Active Git branch: " + a.gitBranch},
			Icon:     ui.IconBranch,
			Text:     a.gitBranch,
			Priority: 4,
		})
	}

	if a.swarm.Active {
		swWorking := a.swarm.WorkingCount()
		swTone := ui.ToneSuccess
		swText := "swarm"
		if swWorking > 0 {
			swTone = ui.ToneAccent
			swText = fmt.Sprintf("swarm · %d working", swWorking)
		} else if n := a.swarm.ActiveWorkerCount(); n > 0 {
			swText = fmt.Sprintf("swarm · %d active", n)
		}
		segs = append(segs, ui.Seg{
			Common: ui.Common{
				Key:   "swarm",
				Tone:  swTone,
				Title: "Open Swarm Workspace (Alt+S) · Alt+X toggles Swarm bar",
				OnClick: func(*tern.Action) {
					a.mu.Lock()
					a.openSwarmWorkspaceLocked("")
					a.mu.Unlock()
					a.requestRedraw()
				},
			},
			Icon:     ui.IconBranch,
			Text:     swText,
			Priority: 8,
		})
	}

	if n := len(a.queue); n > 0 {
		segs = append(segs, ui.Seg{
			Common:   ui.Common{Key: "queued"},
			Icon:     "inbox",
			Text:     fmt.Sprintf("%d queued", n),
			Priority: 6,
		})
	}

	if qSeg := a.buildComposerQuotaSegLocked(); qSeg != nil {
		segs = append(segs, qSeg)
	}

	return ui.Status{
		Common:      ui.Common{Key: "extras", Role: "omp.composer.extras", Grow: 1},
		Transparent: true,
		Children:    segs,
	}
}

func (a *App) buildComposerQuotaSegLocked() tern.Element {
	g := matchUsageGroupForModel(a.latestUsage, a.modelValue, a.modelLabel)
	if g == nil {
		return nil
	}
	fiveH, weekly := extractQuotaWindowBuckets(g)
	if fiveH == nil && weekly == nil {
		return nil
	}
	var parts []string
	if fiveH != nil {
		parts = append(parts, fmt.Sprintf("5h %d%%", quotaPctInt(fiveH.RemainingFraction)))
	}
	if weekly != nil {
		parts = append(parts, fmt.Sprintf("wk %d%%", quotaPctInt(weekly.RemainingFraction)))
	}
	return ui.Seg{
		Common: ui.Common{
			Key:   "quota",
			Role:  "omp.composer.fact",
			Tone:  quotaCompactTone(fiveH, weekly),
			Title: a.buildQuotaTooltipLocked(time.Now()),
			OnClick: func(*tern.Action) {
				go a.ShowAccountUsage("")
			},
		},
		Icon:     ui.IconGauge,
		Text:     strings.Join(parts, " · "),
		Side:     "right",
		Priority: 5,
	}
}

func (a *App) buildLayerRegionLocked() tern.Element {
	var layer tern.Nodes

	if a.completion.Open() && a.isComposerActiveLocked() {
		layer = append(layer, a.buildCompletionOverlayLocked())
	}

	if a.picker != nil {
		layer = append(layer, a.buildPickerNodeLocked(a.picker))
	}

	if a.swarm.BoardOpen {
		layer = append(layer, a.buildSwarmWorkspaceOverlayLocked())
	}

	if a.subagents.TapeOpen {
		if tape := a.buildSubagentTapeOverlayLocked(); tape != nil {
			layer = append(layer, tape)
		}
	}

	for _, t := range a.toasts {
		layer = append(layer, ui.Toast{
			Common: ui.Common{Key: fmt.Sprintf("toast%d", t.ID), Tone: t.Tone},
			Text:   t.Message,
		})
	}

	if len(layer) == 0 {
		return nil
	}
	return layer
}

func (a *App) buildBypassRestartNodeLocked() tern.Element {
	if !a.needsBypassRestartLocked() || a.bypassBannerDismissed || len(a.elicQueue) > 0 {
		return nil
	}
	tone := ui.ToneInfo
	head := "Restart agy acp to restore permission prompts"
	detail := "Bypass is off in tagy, while the active agy acp process still runs with --dangerously-skip-permissions. Restart resumes this conversation in place."
	btnVariant := ui.ButtonDefault
	if a.skipPerms {
		tone = ui.ToneWarning
		head = "Bypass permissions enabled (restart recommended)"
		detail = "ACP permission requests are auto-approved right now. Restart agy acp with --dangerously-skip-permissions so backend & subagent checks are skipped too (resumes this chat)."
		btnVariant = ui.ButtonPrimary
	}
	btnLabel := "Restart agy & resume"
	if a.running {
		btnLabel = "Interrupt & restart"
		detail += " The active turn will be cancelled before reconnecting."
	}
	var restartDisabled ui.Disabled
	if a.reconnecting {
		restartDisabled = ui.Off
	}
	return ui.Card{
		Common: ui.Common{Key: "bypass_restart", Role: "tagy.bypass.restart", Tone: tone},
		Icon:   ui.IconShieldAlert,
		Head:   ui.Spans(ui.Span{T: head, S: "strong"}),
		End: ui.Row{
			Common: ui.Common{Key: "actions"},
			Gap:    ui.GapXS,
			Align:  ui.AlignCenter,
			Children: ui.Nodes(
				ui.Button{
					Common: ui.Common{
						Key:   "restart",
						Title: "Restart the agy acp child process with the updated permission setting and resume this session",
						OnClick: func(*tern.Action) {
							go func() { _ = a.RestartBackendForPermissions() }()
						},
					},
					Text:     btnLabel,
					Icon:     ui.IconRedo,
					Variant:  btnVariant,
					Size:     ui.SizeSM,
					Busy:     a.reconnecting,
					Disabled: restartDisabled,
				},
				ui.Button{
					Common: ui.Common{
						Key:   "later",
						Title: "Hide this reminder for now",
						OnClick: func(*tern.Action) {
							a.mu.Lock()
							a.bypassBannerDismissed = true
							a.forceFocus = true
							a.mu.Unlock()
							a.requestRedraw()
							a.focusComposer()
						},
					},
					Text:    "Later",
					Variant: ui.ButtonQuiet,
					Size:    ui.SizeSM,
				},
			),
		},
		Children: ui.Nodes(
			ui.Text{
				Common: ui.Common{Key: "msg"},
				Spans:  []ui.Span{{T: detail, S: "muted"}},
				Wrap:   ui.WrapWord,
			},
		),
	}
}

func (a *App) buildAuthRecoveryNodeLocked() tern.Element {
	if !a.authRequired {
		return nil
	}

	var defaultMethodID string
	var defaultMethodName string
	for _, m := range a.authMethods {
		if m.ID == "oauth-personal" {
			defaultMethodID = m.ID
			defaultMethodName = firstNonEmptyStr(m.Name, "Sign in")
			break
		}
	}
	if defaultMethodID == "" && len(a.authMethods) > 0 {
		defaultMethodID = a.authMethods[0].ID
		defaultMethodName = firstNonEmptyStr(a.authMethods[0].Name, "Sign in")
	}

	var authDisabled ui.Disabled
	if a.authInFlight {
		authDisabled = ui.Off
	}

	var actions []tern.Element
	if defaultMethodID != "" {
		mid := defaultMethodID
		actions = append(actions, ui.Button{
			Common: ui.Common{
				Key:   "authenticate",
				Title: "Authenticate via ACP (" + mid + ")",
				OnClick: func(*tern.Action) {
					go func() { _ = a.AuthenticateWithMethod(mid) }()
				},
			},
			Text:     defaultMethodName,
			Variant:  ui.ButtonPrimary,
			Size:     ui.SizeSM,
			Busy:     a.authInFlight,
			Disabled: authDisabled,
		})
	}
	actions = append(actions, ui.Button{
		Common: ui.Common{
			Key:   "login",
			Title: "Run `agy acp --login` to sign in interactively",
			OnClick: func(*tern.Action) {
				go func() { _ = a.LaunchTerminalLogin() }()
			},
		},
		Text:     "agy acp --login",
		Variant:  ui.ButtonQuiet,
		Size:     ui.SizeSM,
		Busy:     a.authInFlight && defaultMethodID == "",
		Disabled: authDisabled,
	})
	if len(a.authMethods) > 1 || a.canLogout {
		actions = append(actions, ui.Button{
			Common: ui.Common{
				Key:   "methods",
				Title: "Choose authentication method",
				OnClick: func(*tern.Action) {
					go a.OpenAuthPicker()
				},
			},
			Text:    "Methods…",
			Variant: ui.ButtonQuiet,
			Size:    ui.SizeSM,
		})
	}
	actions = append(actions, ui.Button{
		Common: ui.Common{
			Key:   "reconnect",
			Title: "Retry connecting to Antigravity",
			OnClick: func(*tern.Action) {
				go func() { _ = a.Reconnect() }()
			},
		},
		Text:    "Reconnect",
		Variant: ui.ButtonQuiet,
		Size:    ui.SizeSM,
	})

	detail := "Sign in to continue, or run `agy acp --login` and click Reconnect."
	if msg := firstLineOnly(strings.TrimSpace(a.authErr)); msg != "" {
		detail = msg + " — run `agy acp --login` or select a sign-in method below."
	}

	return ui.Card{
		Common: ui.Common{Key: "auth_recovery", Role: "tagy.auth.recovery", Tone: ui.ToneWarning},
		Head:   ui.Spans(ui.Span{T: "Authentication Required", S: "strong"}),
		Children: ui.Nodes(
			ui.Text{
				Common: ui.Common{Key: "msg"},
				Spans:  []ui.Span{{T: detail, S: "muted"}},
				Wrap:   ui.WrapWord,
			},
			ui.Row{
				Common:   ui.Common{Key: "actions"},
				Gap:      ui.GapXS,
				Wrap:     true,
				Align:    ui.AlignCenter,
				Children: actions,
			},
		),
	}
}

func compactModelDisplayName(label string) string {
	s := strings.TrimSpace(label)
	if isOrchestratorModel("", s) {
		return formatOrchestratorLabel(s)
	}
	for _, pfx := range []string{"Claude ", "OpenAI "} {
		if strings.HasPrefix(s, pfx) && len(s) > len(pfx) {
			return strings.TrimSpace(s[len(pfx):])
		}
	}
	return firstNonEmptyStr(s, "Auto")
}

func mapEffortLevel(level string) ui.EffortLevel {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "off", "none":
		return ui.EffortOff
	case "minimal":
		return ui.EffortMinimal
	case "low":
		return ui.EffortLow
	case "medium":
		return ui.EffortMedium
	case "high":
		return ui.EffortHigh
	case "xhigh", "extra":
		return ui.EffortXHigh
	case "max":
		return ui.EffortMax
	default:
		return ui.EffortMedium
	}
}
