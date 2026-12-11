package ui

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

func (a *App) supportsTrayLocked() bool {
	return a.session == nil || a.session.Caps().HasFeature("tray")
}

func (a *App) openSubagentViewLocked(ref string) {
	target := strings.TrimSpace(ref)
	if target == "" {
		return
	}
	a.subagents.SyncFromDisk(a.sessionID, a.opts.HomeDir, a.opts.BrainRoots, &a.swarm, false)
	rec := a.subagents.RecordByRef(target)
	if rec == nil {
		return
	}
	a.subagents.ViewingRef = rec.Ref
	a.subagents.PeekRef = ""
	a.subagents.TapeOpen = false
	a.showShortcuts = false
	a.completion.Close()
}

func (a *App) closeSubagentViewLocked() {
	if a.subagents.ViewingRef == "" && a.subagents.PeekRef == "" {
		return
	}
	a.subagents.ViewingRef = ""
	a.subagents.PeekRef = ""
	a.forceFocus = true
}

func actionStringValue(v any) string {
	switch tv := v.(type) {
	case string:
		return strings.TrimSpace(tv)
	case fmt.Stringer:
		return strings.TrimSpace(tv.String())
	default:
		return ""
	}
}

func subagentTrayTone(status string) ui.Tone {
	switch status {
	case "failed":
		return ui.ToneError
	case "running":
		return ui.ToneAccent
	case "queued":
		return ui.TonePending
	case "done":
		return ui.ToneSuccess
	default:
		return ui.ToneMuted
	}
}

func subagentDotSpan(status string) ui.Span {
	switch status {
	case "failed":
		return ui.Span{T: "▲", S: "error"}
	case "running":
		return ui.Span{T: "●", S: "accent"}
	case "queued":
		return ui.Span{T: "○", S: "pending"}
	case "done":
		return ui.Span{T: "✓", S: "success"}
	default:
		return ui.Span{T: "■", S: "muted"}
	}
}

func subagentStatusLabel(status string) string {
	switch status {
	case "failed":
		return "Failed"
	case "running":
		return "Running"
	case "queued":
		return "Queued"
	case "done":
		return "Done"
	case "stopped":
		return "Stopped"
	default:
		return firstNonEmptyStr(status, "Idle")
	}
}

func subagentAgentState(status string) ui.AgentState {
	switch status {
	case "failed":
		return ui.AgentFailed
	case "running":
		return ui.AgentRunning
	case "queued":
		return ui.AgentPending
	case "done":
		return ui.AgentDone
	case "stopped":
		return ui.AgentAborted
	default:
		return ui.AgentIdle
	}
}

func subagentAriaLabel(rec *SubagentRecord) string {
	kind := firstNonEmptyStr(rec.AgentType, "agent")
	parts := []string{rec.DisplayName, kind, rec.Status}
	if line := truncateSingleLine(firstNonEmptyStr(rec.Task, rec.DoingLine), 90); line != "" {
		parts = append(parts, line)
	}
	if rec.ToolCount == 1 {
		parts = append(parts, "1 tool")
	} else if rec.ToolCount > 1 {
		parts = append(parts, fmt.Sprintf("%d tools", rec.ToolCount))
	}
	return strings.Join(parts, ", ")
}

func (a *App) buildSubagentElapsedNodeLocked(key, timerID string, rec *SubagentRecord, now time.Time) tern.Element {
	ms, running := rec.durationMs(now)
	if rec.StartedAt.IsZero() {
		return nil
	}
	if running {
		age := ms
		if ptr := a.liveAgeMsLocked(timerID, rec.StartedAt); ptr != nil {
			age = *ptr
		}
		return ui.Elapsed{
			Common: ui.Common{Key: key, Role: "omp.tray.time"},
			Age:    age,
			Format: ui.ElapsedShort,
		}
	}
	stopped := ms
	return ui.Elapsed{
		Common:  ui.Common{Key: key, Role: "omp.tray.time"},
		Stopped: &stopped,
		Format:  ui.ElapsedShort,
	}
}

// buildSubagentTrayLocked constructs Tern's native `omp.tray` dock strip right
// after `omp.hud.activity` whenever the terminal advertises the `tray` feature
// and the session has tracked subagents or swarm workers.
func (a *App) buildSubagentTrayLocked() (tray tern.Element, hasCards bool) {
	if !a.supportsTrayLocked() {
		return nil, false
	}
	visible := a.subagents.VisibleRecords()
	if len(visible) > 0 {
		a.subagents.TrayMounted = true
	}
	if !a.subagents.TrayMounted {
		return nil, false
	}
	if len(visible) == 0 {
		return ui.Col{
			Common: ui.Common{
				Key:    "tray",
				Role:   "omp.tray",
				Hidden: true,
				Props:  map[string]any{"quiet": true},
			},
		}, false
	}

	now := time.Now()
	quiet := true
	children := make([]tern.Element, 0, len(visible)+1)
	for _, rec := range visible {
		if rec.Status == "failed" || rec.Status == "running" || rec.Status == "queued" {
			quiet = false
		}
		ref := rec.Ref

		headKids := []tern.Element{
			ui.Text{
				Common: ui.Common{Key: "dot", Role: "omp.tray.dot"},
				Wrap:   ui.WrapNone,
				Spans:  []ui.Span{subagentDotSpan(rec.Status)},
			},
			ui.Text{
				Common:   ui.Common{Key: "name", Role: "omp.tray.name", Grow: 1},
				Wrap:     ui.WrapNone,
				Truncate: ui.TruncateEnd,
				Text:     rec.DisplayName,
			},
		}
		if el := a.buildSubagentElapsedNodeLocked("time", "subagent:"+rec.ID, rec, now); el != nil {
			headKids = append(headKids, el)
		}
		if rec.ToolCount > 0 {
			headKids = append(headKids, ui.Row{
				Common: ui.Common{Key: "tools", Role: "omp.tray.tools"},
				Gap:    ui.GapNone,
				Align:  ui.AlignCenter,
				Children: ui.Nodes(
					ui.Text{
						Common: ui.Common{Key: "count"},
						Wrap:   ui.WrapNone,
						Spans: []ui.Span{
							{T: "/", S: "dim"},
							{T: strconv.Itoa(rec.ToolCount)},
						},
					},
					ui.Icon{
						Common: ui.Common{Key: "icon", Tone: ui.ToneMuted},
						Name:   "gear",
					},
				),
			})
		}

		cardKids := []tern.Element{
			ui.Row{
				Common:   ui.Common{Key: "head", Role: "omp.tray.head"},
				Gap:      ui.GapXS,
				Align:    ui.AlignCenter,
				Children: headKids,
			},
		}

		if rec.Status == "failed" && rec.ErrorLine != "" {
			cardKids = append(cardKids, ui.Text{
				Common:   ui.Common{Key: "why", Role: "omp.tray.why", Title: rec.ErrorLine},
				Wrap:     ui.WrapNone,
				Truncate: ui.TruncateEnd,
				Text:     firstLineSummary(rec.ErrorLine, 96),
			})
		} else {
			shrinkOne := 1.0
			cardKids = append(cardKids, ui.Row{
				Common: ui.Common{Key: "doing", Role: "omp.tray.doing"},
				Gap:    ui.GapSM,
				Align:  ui.AlignCenter,
				Children: ui.Nodes(
					ui.Text{
						Common:   ui.Common{Key: "call", Role: "omp.tray.call", Title: rec.DoingTitle, Grow: 1, Shrink: &shrinkOne},
						Wrap:     ui.WrapNone,
						Truncate: ui.TruncateEnd,
						Text:     rec.DoingLine,
					},
				),
			})
		}

		shrinkMeta := 1.0
		metaKids := []tern.Element{
			ui.Text{
				Common:   ui.Common{Key: "model", Role: "omp.tray.model", Grow: 1, Shrink: &shrinkMeta},
				Wrap:     ui.WrapNone,
				Truncate: ui.TruncateEnd,
				Text:     firstNonEmptyStr(rec.modelBadge(), rec.AgentType, "agent"),
			},
		}
		if stats := rec.statsLine(); stats != "" {
			metaKids = append(metaKids, ui.Text{
				Common: ui.Common{Key: "stats", Role: "omp.tray.stats"},
				Wrap:   ui.WrapNone,
				Text:   stats,
			})
		}
		cardKids = append(cardKids, ui.Row{
			Common:   ui.Common{Key: "meta", Role: "omp.tray.meta"},
			Gap:      ui.GapSM,
			Align:    ui.AlignCenter,
			Children: metaKids,
		})

		btnLabel := "Result"
		if rec.isActive() {
			btnLabel = "Inspect"
		}
		openRef := func(*tern.Action) {
			a.mu.Lock()
			a.openSubagentViewLocked(ref)
			a.mu.Unlock()
			a.requestRedraw()
		}
		cardKids = append(cardKids, ui.Row{
			Common: ui.Common{Key: "acts", Role: "omp.tray.acts"},
			Gap:    ui.GapXS,
			Align:  ui.AlignCenter,
			Children: ui.Nodes(
				ui.Button{
					Common: ui.Common{
						Key:      "thread",
						Actions:  &ui.Actions{Click: "tray.thread=" + ref},
						OnAction: map[string]func(*tern.Action){"tray.thread": openRef},
					},
					Text:    btnLabel,
					Variant: ui.ButtonDefault,
					Size:    ui.SizeSM,
				},
			),
		})

		// Match native `omp`: settled cards set `look: false` so clicking opens the
		// transcript immediately while hovering the folded pill uses Tern's crisp
		// floating card preview. Active cards keep `look: true` for live event peeks.
		cardProps := map[string]any{
			"item":   "agent",
			"ref":    ref,
			"status": rec.Status,
			"look":   rec.isActive() && rec.hasPeek(),
		}
		if !rec.LastActiveAt.IsZero() {
			cardProps["acted"] = rec.LastActiveAt.UnixMilli()
		}

		children = append(children, ui.Col{
			Common: ui.Common{
				Key:   "sa_" + sanitizeKey(rec.ID),
				Role:  "omp.tray.card",
				Tone:  subagentTrayTone(rec.Status),
				Aria:  subagentAriaLabel(rec),
				Props: cardProps,
			},
			Gap:      ui.GapNone,
			Children: cardKids,
		})
	}

	trayProps := map[string]any{
		"quiet": quiet,
	}
	if a.subagents.FocusSeq > 0 {
		trayProps["focus"] = a.subagents.FocusSeq
	}
	if peekRec := a.subagents.RecordByRef(a.subagents.PeekRef); peekRec != nil && !peekRec.Dismissed && peekRec.hasPeek() {
		trayProps["peek"] = peekRec.Ref
		children = append(children, a.buildSubagentPeekLocked(peekRec, now))
	}

	return ui.Col{
		Common: ui.Common{
			Key:   "tray",
			Role:  "omp.tray",
			Props: trayProps,
			OnAction: map[string]func(*tern.Action){
				"tray.peek": func(ev *tern.Action) {
					ref := actionStringValue(ev.Value)
					a.mu.Lock()
					if ref == "" {
						a.subagents.PeekRef = ""
					} else {
						a.subagents.SyncFromDisk(a.sessionID, a.opts.HomeDir, a.opts.BrainRoots, &a.swarm, false)
						if rec := a.subagents.RecordByRef(ref); rec != nil && !rec.Dismissed && rec.hasPeek() {
							a.subagents.PeekRef = rec.Ref
						} else {
							a.subagents.PeekRef = ""
						}
					}
					a.mu.Unlock()
					a.requestRedraw()
				},
				"tray.open": func(ev *tern.Action) {
					a.mu.Lock()
					a.openSubagentViewLocked(actionStringValue(ev.Value))
					a.mu.Unlock()
					a.requestRedraw()
				},
				"tray.thread": func(ev *tern.Action) {
					a.mu.Lock()
					a.openSubagentViewLocked(actionStringValue(ev.Value))
					a.mu.Unlock()
					a.requestRedraw()
				},
				"tray.dismiss": func(ev *tern.Action) {
					a.mu.Lock()
					a.subagents.Dismiss(actionStringValue(ev.Value))
					a.mu.Unlock()
					a.requestRedraw()
				},
				"fleet.tape": func(ev *tern.Action) {
					val := strings.ToLower(actionStringValue(ev.Value))
					a.mu.Lock()
					if val == "off" {
						a.subagents.TapeOpen = false
						a.forceFocus = true
					} else {
						a.subagents.SyncFromDisk(a.sessionID, a.opts.HomeDir, a.opts.BrainRoots, &a.swarm, true)
						a.subagents.TapeOpen = true
						a.subagents.PeekRef = ""
					}
					a.mu.Unlock()
					a.requestRedraw()
				},
			},
		},
		Gap:      ui.GapNone,
		Children: children,
	}, true
}

func (a *App) buildSubagentPeekLocked(rec *SubagentRecord, now time.Time) tern.Element {
	ref := rec.Ref
	var metaParts []string
	if rec.AgentType != "" {
		metaParts = append(metaParts, rec.AgentType)
	}
	if m := rec.modelBadge(); m != "" {
		metaParts = append(metaParts, m)
	}
	if rec.ToolCount > 0 {
		metaParts = append(metaParts, fmt.Sprintf("%d tools", rec.ToolCount))
	}
	if st := rec.statsLine(); st != "" && st != rec.AgentType {
		metaParts = append(metaParts, st)
	}

	headKids := []tern.Element{
		ui.Text{
			Common: ui.Common{Key: "dot", Role: "omp.tray.dot"},
			Wrap:   ui.WrapNone,
			Spans:  []ui.Span{subagentDotSpan(rec.Status)},
		},
		ui.Text{
			Common:   ui.Common{Key: "name", Role: "omp.tray.name"},
			Wrap:     ui.WrapNone,
			Truncate: ui.TruncateEnd,
			Spans:    []ui.Span{{T: rec.DisplayName, S: "strong"}},
		},
	}
	if len(metaParts) > 0 {
		headKids = append(headKids, ui.Text{
			Common:   ui.Common{Key: "meta", Role: "omp.tray.peek.meta", Grow: 1},
			Wrap:     ui.WrapNone,
			Truncate: ui.TruncateEnd,
			Spans:    []ui.Span{{T: strings.Join(metaParts, " · "), S: "muted"}},
		})
	} else {
		headKids = append(headKids, ui.Row{Common: ui.Common{Key: "fill", Grow: 1}})
	}
	if el := a.buildSubagentElapsedNodeLocked("time", "subagent_peek:"+rec.ID, rec, now); el != nil {
		headKids = append(headKids, el)
	}
	headKids = append(headKids,
		ui.Button{
			Common: ui.Common{
				Key:   "open",
				Title: "Open full subagent transcript",
				OnClick: func(*tern.Action) {
					a.mu.Lock()
					a.openSubagentViewLocked(ref)
					a.mu.Unlock()
					a.requestRedraw()
				},
			},
			Text:    "Open",
			Icon:    ui.IconEye,
			Variant: ui.ButtonPrimary,
			Size:    ui.SizeSM,
		},
		ui.Button{
			Common: ui.Common{
				Key:   "close",
				Title: "Close preview (Esc)",
				OnClick: func(*tern.Action) {
					a.mu.Lock()
					a.subagents.PeekRef = ""
					a.mu.Unlock()
					a.requestRedraw()
				},
			},
			Icon:    ui.IconX,
			Variant: ui.ButtonQuiet,
			Size:    ui.SizeSM,
		},
	)

	kids := []tern.Element{
		ui.Row{
			Common:   ui.Common{Key: "head", Role: "omp.tray.peek.head"},
			Gap:      ui.GapXS,
			Align:    ui.AlignCenter,
			Children: headKids,
		},
	}
	if task := strings.TrimSpace(rec.Task); task != "" {
		kids = append(kids, ui.Text{
			Common: ui.Common{Key: "task", Role: "omp.tray.peek.task"},
			Wrap:   ui.WrapWord,
			Spans:  []ui.Span{{T: truncateSingleLine(task, 220), S: "muted"}},
		})
	}

	if len(rec.RecentEvents) > 0 {
		evRows := make([]tern.Element, 0, len(rec.RecentEvents))
		for _, ev := range rec.RecentEvents {
			glyph, style := "✓", "success"
			switch ev.State {
			case "run":
				glyph, style = "●", "accent"
			case "err":
				glyph, style = "▲", "error"
			}
			rowKids := []tern.Element{
				ui.Text{
					Common: ui.Common{Key: "st"},
					Wrap:   ui.WrapNone,
					Spans:  []ui.Span{{T: glyph, S: style}},
				},
				ui.Text{
					Common: ui.Common{Key: "tool"},
					Wrap:   ui.WrapNone,
					Spans:  []ui.Span{{T: ev.Tool, S: "strong mono"}},
				},
				ui.Text{
					Common:   ui.Common{Key: "target", Grow: 1},
					Wrap:     ui.WrapNone,
					Truncate: ui.TruncateEnd,
					Spans:    []ui.Span{{T: ev.Target, S: "muted"}},
				},
			}
			if ev.Time != "" {
				rowKids = append(rowKids, ui.Text{
					Common: ui.Common{Key: "tm"},
					Wrap:   ui.WrapNone,
					Spans:  []ui.Span{{T: ev.Time, S: "dim mono"}},
				})
			}
			evRows = append(evRows, ui.Row{
				Common: ui.Common{
					Key:   ev.ID,
					Role:  "omp.tray.ev",
					Props: map[string]any{"state": ev.State},
				},
				Gap:      ui.GapXS,
				Align:    ui.AlignCenter,
				Children: rowKids,
			})
		}
		kids = append(kids, ui.Col{
			Common:   ui.Common{Key: "tail", Role: "omp.tray.tail"},
			Gap:      ui.GapNone,
			Children: evRows,
		})
	} else if reply := firstLineSummary(firstNonEmptyStr(rec.ParentMessage, rec.FinalReply), 220); reply != "" {
		kids = append(kids, ui.Text{
			Common: ui.Common{Key: "reply", Role: "omp.tray.peek.task"},
			Wrap:   ui.WrapWord,
			Text:   reply,
		})
	}

	return ui.Col{
		Common: ui.Common{
			Key:   "peek",
			Role:  "omp.tray.peek",
			Props: map[string]any{"ref": ref},
		},
		Gap:      ui.GapXS,
		Children: kids,
	}
}

// buildComposerFocusHeaderLocked emits `omp.composer.focus` inside the composer
// while viewing a subagent transcript. Tern matches `omp.composer.agent`'s text
// against `omp.tray.card`'s `ref` to select that card, holds the tray open, and
// routes clicks on the tray's left MAIN bar to `omp.composer.exit`.
func (a *App) buildComposerFocusHeaderLocked() tern.Element {
	if a.subagents.ViewingRef == "" {
		return nil
	}
	rec := a.subagents.RecordByRef(a.subagents.ViewingRef)
	if rec == nil {
		return nil
	}
	return ui.Row{
		Common: ui.Common{Key: "focus", Role: "omp.composer.focus"},
		Align:  ui.AlignCenter,
		Gap:    ui.GapSM,
		Children: ui.Nodes(
			ui.Text{
				Common: ui.Common{Key: "lbl"},
				Wrap:   ui.WrapNone,
				Spans:  []ui.Span{{T: "Viewing subagent", S: "muted"}},
			},
			ui.Text{
				Common:   ui.Common{Key: "agent", Role: "omp.composer.agent"},
				Wrap:     ui.WrapNone,
				Truncate: ui.TruncateEnd,
				Text:     rec.Ref,
			},
			ui.Badge{
				Common: ui.Common{Key: "ro", Tone: ui.ToneMuted},
				Text:   "read-only",
			},
			ui.Row{Common: ui.Common{Key: "fill", Grow: 1}},
			ui.Button{
				Common: ui.Common{
					Key:   "exit",
					Role:  "omp.composer.exit",
					Title: "Return to main session (Esc)",
					OnClick: func(*tern.Action) {
						a.mu.Lock()
						a.closeSubagentViewLocked()
						a.mu.Unlock()
						a.requestRedraw()
						a.focusComposer()
					},
				},
				Text:    "Main session",
				Icon:    ui.IconBack,
				Variant: ui.ButtonQuiet,
				Size:    ui.SizeSM,
			},
		),
	}
}

// buildSubagentMainRegionLocked renders a live, read-only transcript view for
// the currently inspected subagent without interrupting the parent ACP session.
func (a *App) buildSubagentMainRegionLocked(rec *SubagentRecord) tern.Nodes {
	now := time.Now()
	var metaParts []string
	if m := firstNonEmptyStr(rec.Model, rec.AgentType); m != "" {
		metaParts = append(metaParts, m)
	}
	if rec.ToolCount == 1 {
		metaParts = append(metaParts, "1 tool call")
	} else if rec.ToolCount > 1 {
		metaParts = append(metaParts, fmt.Sprintf("%d tool calls", rec.ToolCount))
	}
	if rec.TotalTokens > 0 {
		tokText := compactCount(rec.TotalTokens) + " tokens"
		if rec.ContextTokens > 0 {
			tokText += " · " + compactCount(rec.ContextTokens) + " ctx"
		}
		metaParts = append(metaParts, tokText)
	}
	if ms, running := rec.durationMs(now); !running && ms > 0 {
		metaParts = append(metaParts, formatDuration(time.Duration(ms)*time.Millisecond))
	}
	if rec.ConversationID != "" {
		metaParts = append(metaParts, shortSessionPrefix(rec.ConversationID))
	}

	var lead tern.Element
	if rec.isActive() {
		lead = ui.Spinner{Common: ui.Common{Key: "sp", Tone: ui.ToneAccent}, Style: ui.SpinnerDots}
	} else {
		lead = ui.Text{Common: ui.Common{Key: "dot"}, Wrap: ui.WrapNone, Spans: []ui.Span{subagentDotSpan(rec.Status)}}
	}

	titleKids := []tern.Element{
		lead,
		ui.Text{
			Common:   ui.Common{Key: "name"},
			Wrap:     ui.WrapNone,
			Truncate: ui.TruncateEnd,
			Spans:    []ui.Span{{T: rec.DisplayName, S: "strong"}},
		},
		ui.Badge{
			Common: ui.Common{Key: "status", Tone: subagentTrayTone(rec.Status)},
			Text:   subagentStatusLabel(rec.Status),
		},
	}
	if rec.AgentType != "" {
		titleKids = append(titleKids, ui.Badge{
			Common: ui.Common{Key: "type", Tone: ui.ToneInfo},
			Text:   rec.AgentType,
		})
	}
	if rec.Workspace != "" && rec.Workspace != "inherit" {
		titleKids = append(titleKids, ui.Badge{
			Common: ui.Common{Key: "ws", Tone: ui.ToneMuted},
			Text:   "ws:" + rec.Workspace,
		})
	}
	titleKids = append(titleKids, ui.Row{Common: ui.Common{Key: "fill", Grow: 1}})
	if rec.ConversationID != "" {
		cid := rec.ConversationID
		label := rec.DisplayName
		titleKids = append(titleKids, ui.Button{
			Common: ui.Common{
				Key:   "load_live",
				Title: "Switch the active ACP session directly into this subagent conversation",
				OnClick: func(*tern.Action) {
					go a.JumpToSwarmSession(cid, label)
				},
			},
			Text:    "Open Session",
			Icon:    ui.IconOpen,
			Variant: ui.ButtonQuiet,
			Size:    ui.SizeSM,
		})
	}
	titleKids = append(titleKids, ui.Button{
		Common: ui.Common{
			Key:   "back",
			Title: "Return to main session transcript (Esc)",
			OnClick: func(*tern.Action) {
				a.mu.Lock()
				a.closeSubagentViewLocked()
				a.mu.Unlock()
				a.requestRedraw()
				a.focusComposer()
			},
		},
		Text:    "Main session",
		Icon:    ui.IconBack,
		Keys:    []string{"esc"},
		Variant: ui.ButtonDefault,
		Size:    ui.SizeSM,
	})

	subNote := "Read-only live transcript · main session stays connected"
	if len(metaParts) > 0 {
		subNote = strings.Join(metaParts, " · ") + " · " + subNote
	}
	header := ui.Col{
		Common: ui.Common{Key: "subagent_head", Role: "tagy.subagent.head"},
		Gap:    ui.GapXS,
		Children: ui.Nodes(
			ui.Row{
				Common:   ui.Common{Key: "top"},
				Align:    ui.AlignCenter,
				Gap:      ui.GapXS,
				Wrap:     true,
				Children: titleKids,
			},
			ui.Text{
				Common: ui.Common{Key: "meta"},
				Wrap:   ui.WrapWord,
				Spans:  []ui.Span{{T: subNote, S: "dim mono"}},
			},
		),
	}

	nodes := tern.Nodes{header}
	if rec.Truncated {
		nodes = append(nodes, ui.Text{
			Common: ui.Common{Key: "subagent_trunc"},
			Spans:  []ui.Span{{T: "Showing the latest 4 MB of transcript.jsonl.", S: "muted"}},
		})
	}

	prefix := "sav_" + sanitizeKey(rec.ID) + "_"
	var assistantKids []tern.Element
	flushAssistant := func(seq int) {
		if len(assistantKids) == 0 {
			return
		}
		nodes = append(nodes, ui.Col{
			Common:   ui.Common{Key: fmt.Sprintf("%sa_%d", prefix, seq), Role: "omp.assistant"},
			Children: assistantKids,
		})
		assistantKids = nil
	}

	for i, m := range rec.Messages {
		itemKey := prefix + m.ID
		switch m.Kind {
		case SubagentMsgTask:
			flushAssistant(i)
			nodes = append(nodes, ui.Card{
				Common: ui.Common{Key: itemKey, Role: "omp.user", Tone: ui.ToneUser},
				Children: ui.Nodes(
					ui.Md{
						Common: ui.Common{
							Key:     "text",
							Actions: &ui.Actions{Menu: []ui.MenuEntry{ui.MenuAct("copy")}},
						},
						Cwd:  a.cwd,
						Text: m.Text,
					},
				),
			})

		case SubagentMsgMessage:
			flushAssistant(i)
			head := "Message"
			if m.Sender != "" {
				if m.Sender == a.sessionID {
					head = "From main session"
				} else if senderRec := a.subagents.RecordByRef(m.Sender); senderRec != nil {
					head = "From " + senderRec.DisplayName
				} else {
					head = "From " + shortSessionPrefix(m.Sender)
				}
			}
			nodes = append(nodes, ui.Card{
				Common: ui.Common{Key: itemKey, Role: "tagy.subagent.msg", Tone: ui.ToneInfo},
				Head:   ui.Spans(ui.Span{T: head, S: "strong"}),
				Meta:   ui.T(m.Time),
				Children: ui.Nodes(
					ui.Md{
						Common: ui.Common{
							Key:     "text",
							Actions: &ui.Actions{Menu: []ui.MenuEntry{ui.MenuAct("copy")}},
						},
						Cwd:  a.cwd,
						Text: m.Text,
					},
				),
			})

		case SubagentMsgThought:
			open := m.Status == "running" || a.expandAll
			if ov, ok := a.foldOverrides[itemKey]; ok {
				open = ov
			}
			foldKey := itemKey
			st := ui.Done
			title := ui.T("Thought")
			if m.Status == "running" {
				st = ui.Running
				title = ui.Spans(ui.Span{T: "Thinking…", S: "muted", Fx: ui.FxShimmer})
			}
			assistantKids = append(assistantKids, ui.Trace{
				CommonWithoutTitle: ui.CommonWithoutTitle{
					Key: itemKey,
					OnToggle: func(ev *tern.Toggle) {
						a.mu.Lock()
						a.foldOverrides[foldKey] = ev.Open
						a.mu.Unlock()
						a.requestRedraw()
					},
				},
				Variant: ui.TraceCard,
				Icon:    ui.IconSparkle,
				Title:   title,
				Summary: title,
				Status:  st,
				Open:    &open,
				Children: ui.Nodes(ui.Md{
					Common: ui.Common{Key: "body"},
					Text:   m.Text,
				}),
			})

		case SubagentMsgTool:
			if strings.EqualFold(m.ToolName, "send_message") && strings.TrimSpace(m.Text) != "" {
				assistantKids = append(assistantKids, ui.Card{
					Common: ui.Common{Key: itemKey, Role: "tagy.subagent.reply", Tone: ui.ToneSuccess},
					Icon:   ui.IconCheck,
					Head:   ui.Spans(ui.Span{T: "Reported to parent", S: "strong"}),
					Meta:   ui.T(m.Time),
					Children: ui.Nodes(
						ui.Md{
							Common: ui.Common{
								Key:     "body",
								Actions: &ui.Actions{Menu: []ui.MenuEntry{ui.MenuAct("copy")}},
							},
							Cwd:  a.cwd,
							Text: m.Text,
						},
					),
				})
				continue
			}
			assistantKids = append(assistantKids, a.buildSubagentToolNodeLocked(itemKey, m))

		case SubagentMsgAssistant:
			assistantKids = append(assistantKids, ui.Md{
				Common: ui.Common{
					Key:     itemKey,
					Actions: &ui.Actions{Menu: []ui.MenuEntry{ui.MenuAct("copy")}},
				},
				Cwd:  a.cwd,
				Text: m.Text,
			})
		}
	}

	if rec.isActive() {
		line := "Subagent working…"
		if rec.DoingLine != "" {
			line = rec.DoingLine
		}
		assistantKids = append(assistantKids, ui.Row{
			Common: ui.Common{Key: prefix + "live", Role: "tagy.inline.working"},
			Align:  ui.AlignCenter,
			Gap:    ui.GapSM,
			Children: ui.Nodes(
				ui.Spinner{Common: ui.Common{Key: "sp", Tone: ui.ToneAccent}, Style: ui.SpinnerDots},
				ui.Shimmer{Common: ui.Common{Key: "lbl"}, Text: truncateSingleLine(line, 96)},
			),
		})
	}
	flushAssistant(len(rec.Messages))

	if len(rec.Messages) == 0 {
		if strings.TrimSpace(rec.Task) != "" {
			nodes = append(nodes, ui.Card{
				Common: ui.Common{Key: prefix + "task_fallback", Role: "omp.user", Tone: ui.ToneUser},
				Children: ui.Nodes(ui.Md{
					Common: ui.Common{Key: "text"},
					Cwd:    a.cwd,
					Text:   rec.Task,
				}),
			})
		}
		if fallback := strings.TrimSpace(firstNonEmptyStr(rec.ParentMessage, rec.FinalReply)); fallback != "" {
			nodes = append(nodes, ui.Card{
				Common: ui.Common{Key: prefix + "reply_fallback", Role: "tagy.subagent.reply"},
				Head:   ui.Spans(ui.Span{T: "Latest message", S: "strong"}),
				Children: ui.Nodes(ui.Md{
					Common: ui.Common{Key: "text"},
					Cwd:    a.cwd,
					Text:   fallback,
				}),
			})
		} else if !rec.isActive() {
			nodes = append(nodes, ui.Empty{
				CommonWithoutTitle: ui.CommonWithoutTitle{Key: prefix + "empty"},
				Icon:               new(ui.IconBranch),
				Title:              ui.T("Transcript not found yet"),
				Text:               ui.T("No local transcript.jsonl steps have been written for this subagent."),
			})
		}
	}

	return nodes
}

func (a *App) buildSubagentToolNodeLocked(key string, m SubagentMessage) tern.Element {
	probe := &ToolEntry{Name: m.ToolName, Target: m.Target, Command: m.Command}
	iconName, verb := classifyToolVerb(probe)
	runState := ui.Done
	switch m.Status {
	case "running":
		runState = ui.Running
	case "error":
		runState = ui.Errored
	}

	var body []tern.Element
	if m.Command != "" {
		body = append(body, ui.Code{
			Common: ui.Common{Key: "cmd"},
			Lang:   "bash",
			Text:   m.Command,
			Wrap:   true,
		})
	}
	if out := strings.TrimRight(m.Output, "\r\n"); out != "" {
		body = append(body, ui.Code{
			Common: ui.Common{Key: "out"},
			Text:   limitLines(stripANSICodes(out), subagentMaxToolOutputLines),
			Wrap:   true,
		})
	}

	hasError := runState == ui.Errored || (m.ExitCode != nil && *m.ExitCode != 0)
	collapsed := !a.expandAll && !hasError && runState != ui.Running
	if ov, ok := a.foldOverrides[key]; ok {
		collapsed = !ov
	}
	foldKey := key

	target := firstNonEmptyStr(m.Target, firstLineOnly(m.Command))
	var targetKind ui.TargetKind
	if m.Command != "" {
		targetKind = ui.TargetCommand
	} else if iconName == "read" || iconName == "edit" {
		targetKind = ui.TargetPath
	}

	node := ui.Tool{
		CommonWithoutTitle: ui.CommonWithoutTitle{
			Key: key,
			OnToggle: func(ev *tern.Toggle) {
				a.mu.Lock()
				a.foldOverrides[foldKey] = !ev.Collapsed
				a.mu.Unlock()
				a.requestRedraw()
			},
		},
		Name:        iconName,
		Title:       ui.T(verb),
		Target:      ui.T(truncateSingleLine(target, 96)),
		TargetKind:  targetKind,
		Status:      runState,
		Collapsible: len(body) > 0,
		Collapsed:   &collapsed,
		Children:    body,
	}
	if m.ExitCode != nil && *m.ExitCode != 0 {
		node.Exit = *m.ExitCode
	}
	if runState == ui.Running && !m.StartedAt.IsZero() {
		node.Age = a.liveAgeMsLocked("satool:"+key, m.StartedAt)
	} else if !m.StartedAt.IsZero() && !m.EndedAt.IsZero() && m.EndedAt.After(m.StartedAt) {
		took := float64(m.EndedAt.Sub(m.StartedAt).Milliseconds())
		node.Took = &took
	}
	return node
}

// buildSubagentTapeOverlayLocked builds Tern's native full-screen Work Tape
// overlay (`omp.overlay.tape` > `omp.tape`) triggered from the tray's Tape button.
func (a *App) buildSubagentTapeOverlayLocked() tern.Element {
	if !a.subagents.TapeOpen {
		return nil
	}
	visible := a.subagents.VisibleRecords()
	now := time.Now()
	nowMs := now.UnixMilli()
	var startMs int64

	lanes := make([]tern.Element, 0, len(visible))
	for _, rec := range visible {
		var spanNodes []tern.Element
		for _, sp := range rec.Spans {
			if sp.T0Ms <= 0 {
				continue
			}
			if startMs == 0 || sp.T0Ms < startMs {
				startMs = sp.T0Ms
			}
			spProps := map[string]any{
				"t0":    sp.T0Ms,
				"state": sp.State,
				"label": sp.Label,
			}
			if sp.T1Ms > 0 {
				spProps["t1"] = sp.T1Ms
			}
			if sp.FilePath != "" {
				spProps["target"] = map[string]any{
					"kind":  "file",
					"value": pathutil.DisplayPath(sp.FilePath, a.cwd),
				}
			}
			spanNodes = append(spanNodes, ui.Row{
				Common: ui.Common{
					Key:   sp.ID,
					Role:  "omp.tape.span",
					Props: spProps,
				},
			})
		}
		if len(spanNodes) == 0 && !rec.StartedAt.IsZero() {
			t0 := rec.StartedAt.UnixMilli()
			if startMs == 0 || t0 < startMs {
				startMs = t0
			}
			st := "ok"
			if rec.isActive() {
				st = "run"
			} else if rec.Status == "failed" {
				st = "err"
			}
			spProps := map[string]any{
				"t0":    t0,
				"state": st,
				"label": firstNonEmptyStr(rec.DoingLine, rec.DisplayName),
			}
			if !rec.isActive() {
				t1 := max(t0, firstNonZeroTime(rec.EndedAt, rec.LastActiveAt, rec.StartedAt).UnixMilli())
				spProps["t1"] = t1
			}
			spanNodes = append(spanNodes, ui.Row{
				Common: ui.Common{
					Key:   "summary",
					Role:  "omp.tape.span",
					Props: spProps,
				},
			})
		}

		var metaParts []string
		if rec.ToolCount > 0 {
			metaParts = append(metaParts, fmt.Sprintf("%d tools", rec.ToolCount))
		}
		if st := rec.statsLine(); st != "" {
			metaParts = append(metaParts, st)
		}
		laneProps := map[string]any{
			"ref":    rec.Ref,
			"name":   rec.DisplayName,
			"kind":   "agent",
			"status": rec.Status,
		}
		if len(metaParts) > 0 {
			laneProps["meta"] = strings.Join(metaParts, " · ")
		}
		lanes = append(lanes, ui.Col{
			Common: ui.Common{
				Key:   "lane_" + sanitizeKey(rec.ID),
				Role:  "omp.tape.lane",
				Props: laneProps,
			},
			Children: spanNodes,
		})
	}
	if startMs == 0 {
		startMs = nowMs - 1000
	}

	closeTape := func() {
		a.mu.Lock()
		a.subagents.TapeOpen = false
		a.forceFocus = true
		a.mu.Unlock()
		a.requestRedraw()
		a.focusComposer()
	}

	return ui.Overlay{
		Common: ui.Common{
			Key:  "subagent_tape",
			Role: "omp.overlay.tape",
			OnAction: map[string]func(*tern.Action){
				"close": func(*tern.Action) { closeTape() },
			},
		},
		Anchor: ui.AnchorCenter,
		Size:   ui.SizeFull,
		Modal:  true,
		Children: ui.Nodes(
			ui.Col{
				Common: ui.Common{
					Key:  "tape",
					Role: "omp.tape",
					Props: map[string]any{
						"start":  startMs,
						"now":    nowMs,
						"follow": true,
					},
					OnAction: map[string]func(*tern.Action){
						"tray.thread": func(ev *tern.Action) {
							ref := actionStringValue(ev.Value)
							a.mu.Lock()
							a.subagents.TapeOpen = false
							if ref != "" {
								a.openSubagentViewLocked(ref)
							}
							a.mu.Unlock()
							a.requestRedraw()
						},
						"fleet.tape": func(ev *tern.Action) {
							if strings.EqualFold(actionStringValue(ev.Value), "off") {
								closeTape()
							}
						},
					},
				},
				Children: lanes,
			},
		),
	}
}
