package ui

import (
	"slices"
	"strings"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

// HandleKey routes keyboard input across:
//  1. Full-screen Swarm Workspace (`Alt+S` / `/swarm board`)
//  2. Active transcript tool permission (`ToolAsk`) shortcuts (`y`/`a`/`n`/`Enter`/`Esc`)
//  3. Dock structured elicitation (`ui.Questions` / prompt row)
//  4. Layer-root `ui.Picker` (`/model`, `/effort`, `/mode`, `/resume`)
//  5. Global chords (`Ctrl+C`, `Ctrl+D`, `Ctrl+V`, `Alt+V`, `Ctrl+O`, `Alt+S`, `Alt+X`, `?` hint)
//  6. Caret autocomplete popup (`/` commands & `@file` / `@worker`)
//  7. Multi-line `Composer` editing
func (a *App) HandleKey(k tern.Key) error {
	var restoreFocus bool
	var swarmSubmitText string
	var swarmOpenSessionID string
	var swarmOpenSessionLabel string
	var pendingSteers []promptLaunch
	a.mu.Lock()
	defer func() {
		a.mu.Unlock()
		a.requestRedraw()
		if restoreFocus {
			a.focusComposer()
		}
		a.launchPrompts(pendingSteers)
		if swarmSubmitText != "" {
			a.pushToast("info", "Sent message to swarm")
			go a.SubmitPrompt(swarmSubmitText)
		}
		if swarmOpenSessionID != "" {
			go a.JumpToSwarmSession(swarmOpenSessionID, swarmOpenSessionLabel)
		}
	}()

	// 0. Full-screen Swarm Workspace overlay (`Alt+S` / `/swarm board`).
	if a.swarm.BoardOpen {
		if (a.swarm.SearchFocused || a.swarm.ReplyFocused) && (k.Is("ctrl+v") || k.Is("meta+v")) {
			a.mu.Unlock()
			txt := a.ReadClipboardText()
			a.mu.Lock()
			if !a.swarm.BoardOpen {
				return nil
			}
			if txt != "" {
				k = tern.Key{Name: "paste", Text: txt}
			}
		}
		consumed, restore, submitTxt, openCID, openLbl := a.handleSwarmWorkspaceKeyLocked(k)
		if consumed {
			restoreFocus = restore
			swarmSubmitText = submitTxt
			swarmOpenSessionID = openCID
			swarmOpenSessionLabel = openLbl
			return nil
		}
	}

	// 0b. Full-screen Work Tape modal overlay (`omp.overlay.tape`).
	if a.subagents.TapeOpen {
		if k.Is("escape") || k.Is("ctrl+c") {
			a.subagents.TapeOpen = false
			a.forceFocus = true
			restoreFocus = true
		}
		return nil
	}

	// 1. Transcript `ui.Tool` (`ToolAsk`) permission confirmation shortcuts.
	if len(a.permQueue) > 0 {
		front := a.permQueue[0]
		offersAlways := slices.ContainsFunc(front.Req.Options, func(o acp.PermissionOption) bool {
			return strings.Contains(o.Kind, "allow_always")
		})
		switch {
		case k.Is("y"), k.Is("enter"), k.Is("1"):
			a.resolvePermissionLocked(true, false, false)
			restoreFocus = len(a.permQueue) == 0
			pendingSteers = a.dispatchPendingSteersLocked()
		case (k.Is("a") || k.Is("2")) && offersAlways:
			a.resolvePermissionLocked(true, true, false)
			restoreFocus = len(a.permQueue) == 0
			pendingSteers = a.dispatchPendingSteersLocked()
		case k.Is("n"), k.Is("3"):
			a.resolvePermissionLocked(false, false, false)
			restoreFocus = len(a.permQueue) == 0
			pendingSteers = a.dispatchPendingSteersLocked()
		case k.Is("escape"):
			a.resolvePermissionLocked(false, false, true)
			restoreFocus = len(a.permQueue) == 0
		case k.Is("ctrl+c"):
			go a.Interrupt()
		}
		return nil
	}

	// 2. Dock structured elicitation / `ui.Questions` interview.
	if len(a.elicQueue) > 0 {
		if k.Is("ctrl+c") {
			go a.Interrupt()
			return nil
		}
		if k.Is("ctrl+v") || k.Is("meta+v") {
			a.mu.Unlock()
			txt := a.ReadClipboardText()
			a.mu.Lock()
			if len(a.elicQueue) == 0 {
				return nil
			}
			if txt != "" {
				k = tern.Key{Name: "paste", Text: txt}
			}
		}
		front := a.elicQueue[0]
		if done, accept := front.HandleKey(k); done {
			a.resolveElicitationLocked(accept)
			restoreFocus = len(a.elicQueue) == 0
			if accept {
				pendingSteers = a.dispatchPendingSteersLocked()
			}
		}
		return nil
	}

	// 3. Layer-root searchable `ui.Picker` (`/model`, `/effort`, `/mode`, `/resume`).
	if a.picker != nil {
		if k.Is("ctrl+v") || k.Is("meta+v") {
			a.mu.Unlock()
			txt := a.ReadClipboardText()
			a.mu.Lock()
			if a.picker == nil {
				return nil
			}
			if txt != "" {
				k = tern.Key{Name: "paste", Text: txt}
			}
		}
		closeMenu, onPick := a.picker.HandleKey(k)
		if closeMenu {
			a.picker = nil
			a.forceFocus = true
			restoreFocus = true
		}
		if onPick != nil {
			go onPick()
		}
		return nil
	}

	// 4. Global shortcuts & non-modal `?` hint toggle.
	empty := a.composer.Empty()
	switch {
	case k.Is("ctrl+c"):
		switch {
		case !empty:
			a.composer.Reset()
			a.completion.Close()
			a.showShortcuts = false
		case time.Since(a.lastCtrlC) < 2*time.Second:
			return tern.ErrStop
		case a.running:
			a.lastCtrlC = time.Now()
			go a.Interrupt()
		default:
			a.lastCtrlC = time.Now()
			a.enqueueToastLocked(ui.ToneInfo, "Press Ctrl+C again to exit")
		}
		return nil

	case k.Is("ctrl+d") && empty:
		return tern.ErrStop

	case k.Is("ctrl+v"), k.Is("meta+v"):
		go a.HandleClipboardPaste(false)
		return nil

	case k.Is("alt+v"):
		go a.HandleClipboardPaste(true)
		return nil

	case k.Is("ctrl+p") && !a.completion.Open():
		go a.OpenConfigPicker("model", "Select Model", ui.IconCpu, "Search models…")
		return nil

	case k.Is("ctrl+o"):
		a.expandAll = !a.expandAll
		clear(a.foldOverrides)
		a.bumpViewCacheLocked()
		return nil

	case k.Is("alt+s"):
		a.openSwarmWorkspaceLocked("")
		return nil

	case k.Is("alt+x"):
		if a.swarm.Active {
			a.swarm.Hidden = !a.swarm.Hidden
			if a.swarm.Hidden {
				a.swarm.WorkersExpanded = false
				a.enqueueToastLocked(ui.ToneInfo, "Swarm bar hidden (Alt+X to restore)")
			} else {
				a.enqueueToastLocked(ui.ToneInfo, "Swarm bar restored")
			}
		} else {
			a.enqueueToastLocked(ui.ToneInfo, "No active swarm bar in this conversation (press Alt+S for Swarm Workspace)")
		}
		return nil

	case empty && k.Text == "?" && !k.Ctrl && !k.Alt && !k.Meta:
		a.completion.Close()
		a.showShortcuts = !a.showShortcuts
		return nil
	}

	// 5. Caret autocomplete popup (`/` slash commands & `@` workspace files).
	if a.completion.Open() {
		switch {
		case k.Is("up"), k.Is("ctrl+p"):
			n := len(a.completion.Items)
			a.completion.Sel = (a.completion.Sel - 1 + n) % n
			return nil
		case k.Is("down"), k.Is("ctrl+n"):
			n := len(a.completion.Items)
			a.completion.Sel = (a.completion.Sel + 1) % n
			return nil
		case k.Is("tab"):
			a.acceptCompletionLocked()
			return nil
		case k.Is("enter"):
			kind := a.completion.Kind
			chosen := a.completion.Items[a.completion.Sel]
			a.acceptCompletionLocked()
			if kind == "command" && !strings.HasSuffix(chosen.Replacement, " ") {
				text := a.composer.String()
				a.composer.Reset()
				go a.SubmitPrompt(text)
			}
			return nil
		case k.Is("escape"):
			a.completion.Close()
			return nil
		}
	}

	// 6. Multi-line Composer keys.
	switch {
	case k.Is("alt+m"):
		text := a.composer.String()
		if strings.TrimSpace(text) != "" || len(a.pendingImages) > 0 {
			a.composer.Reset()
			a.completion.Close()
			a.showShortcuts = false
			go a.SubmitPromptAlternate(text)
		} else if a.running && len(a.queue) > 0 {
			go a.SteerFirstQueued()
		}
		return nil

	case k.Is("enter"):
		if time.Since(a.lastNativeSend) < 80*time.Millisecond {
			return nil
		}
		text := a.composer.String()
		if strings.TrimSpace(text) != "" || len(a.pendingImages) > 0 {
			a.composer.Reset()
			a.completion.Close()
			a.showShortcuts = false
			go a.SubmitPrompt(text)
		}
		return nil

	case k.Is("shift+enter"), k.Is("alt+enter"), k.Is("ctrl+j"):
		a.showShortcuts = false
		a.composer.Insert("\n")

	case k.Is("shift+tab"):
		go a.CycleMode()
		return nil

	case k.Is("escape"):
		if a.showShortcuts {
			a.showShortcuts = false
			return nil
		}
		if a.subagents.PeekRef != "" {
			a.subagents.PeekRef = ""
			return nil
		}
		if a.subagents.ViewingRef != "" {
			a.closeSubagentViewLocked()
			restoreFocus = true
			return nil
		}
		if a.running {
			go a.Interrupt()
		}
		return nil

	case k.Is("tab"):
		a.refreshCompletionLocked(true)
		return nil

	case k.Is("ctrl+y"), k.Is("ctrl+shift+z"), k.Is("shift+meta+z"):
		a.composer.Redo()
	case k.Is("ctrl+z"), k.Is("meta+z"):
		a.composer.Undo()

	case k.Is("backspace"):
		if time.Since(a.lastNativeEdit) < 50*time.Millisecond {
			return nil
		}
		if a.composer.Empty() && len(a.pendingImages) > 0 {
			a.pendingImages = a.pendingImages[:len(a.pendingImages)-1]
			return nil
		}
		a.composer.DeleteRange(a.composer.PrevChar(), a.composer.cursor)

	case k.Is("alt+backspace"), k.Is("ctrl+backspace"), k.Is("ctrl+w"):
		a.composer.DeleteRange(a.composer.PrevWord(), a.composer.cursor)

	case k.Is("delete"):
		if time.Since(a.lastNativeEdit) < 50*time.Millisecond {
			return nil
		}
		a.composer.DeleteRange(a.composer.cursor, a.composer.NextChar())

	case k.Is("alt+delete"), k.Is("ctrl+delete"), k.Is("alt+d"):
		a.composer.DeleteRange(a.composer.cursor, a.composer.NextWord())

	case k.Is("ctrl+u"), k.Is("meta+backspace"):
		a.composer.DeleteRange(a.composer.LineStart(), a.composer.cursor)

	case k.Is("ctrl+k"):
		end := a.composer.LineEnd()
		if end == a.composer.cursor {
			end = a.composer.NextChar()
		}
		a.composer.DeleteRange(a.composer.cursor, end)

	case k.Is("left"), k.Is("ctrl+b"):
		a.composer.cursor = a.composer.PrevChar()
	case k.Is("right"), k.Is("ctrl+f"):
		a.composer.cursor = a.composer.NextChar()
	case k.Is("alt+left"), k.Is("ctrl+left"), k.Is("alt+b"):
		a.composer.cursor = a.composer.PrevWord()
	case k.Is("alt+right"), k.Is("ctrl+right"), k.Is("alt+f"):
		a.composer.cursor = a.composer.NextWord()
	case k.Is("home"), k.Is("ctrl+a"), k.Is("meta+left"):
		a.composer.cursor = a.composer.LineStart()
	case k.Is("end"), k.Is("ctrl+e"), k.Is("meta+right"):
		a.composer.cursor = a.composer.LineEnd()

	case k.Is("up"):
		if a.composer.Empty() && len(a.queue) > 0 {
			a.RecallLastQueuedLocked()
			return nil
		}
		if !a.composer.MoveLine(-1) {
			a.composer.BrowseHistory(-1)
		}
	case k.Is("down"):
		if !a.composer.MoveLine(1) {
			a.composer.BrowseHistory(1)
		}

	case k.Name == "paste":
		if k.Text == "" {
			go a.HandleClipboardPaste(true)
			return nil
		}
		if time.Since(a.lastNativeEdit) < 60*time.Millisecond {
			return nil
		}
		a.showShortcuts = false
		a.composer.Insert(k.Text)

	case k.Text != "" && !k.Ctrl && !k.Alt && !k.Meta:
		if time.Since(a.lastNativeEdit) < 60*time.Millisecond {
			return nil
		}
		a.showShortcuts = false
		a.composer.Insert(k.Text)

	default:
		return nil
	}

	a.refreshCompletionLocked(false)
	return nil
}
