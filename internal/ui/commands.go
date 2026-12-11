package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

const maxExportToolOutputBytes = 16 * 1024

// handleLocalSlashLocked intercepts genuine client-side `agy` TUI slash commands
// (session pickers, quota `/usage`, inline `/context`, `/diff`, `/mcp`, `/plugin`,
// `/agents`, `/skills`, `/fork`, `/continue`, `/rename`, `/add-dir`, `/export`,
// `/login`, `/logout`, clipboard, and lifecycle controls) while letting every
// agent workflow and `SKILL.md` prompt (`/plan`, `/compact`, `/swarm`,
// `/teamwork`, `/grill-me`, `/boost`, `/goal`, `/learn`, `/browser`, `/schedule`,
// custom skills, etc.) return false so `SubmitPrompt` passes it 100% unmodified
// to `agy acp`.
func (a *App) handleLocalSlashLocked(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return false
	}
	cmd := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	arg := strings.TrimSpace(strings.TrimPrefix(text, fields[0]))

	switch cmd {
	case "model", "models":
		if arg != "" {
			go a.SetOptionByUser("model", arg)
		} else {
			go a.OpenConfigPicker("model", "Select Model", ui.IconSparkle, "Search models…")
		}
		return true

	case "effort", "thinking":
		if len(a.configOpts) > 0 {
			if _, ok := acp.FindConfig(a.configOpts, "thought_level"); !ok {
				a.enqueueToastLocked(ui.ToneInfo, firstNonEmptyStr(a.modelLabel, "Current model")+" does not use configurable thinking levels")
				return true
			}
		}
		if arg != "" {
			go a.SetOptionByUser("thought_level", arg)
		} else {
			go a.OpenConfigPicker("thought_level", "Thinking Level", ui.IconSparkle, "Search thinking levels…")
		}
		return true

	case "mode", "permissions":
		if arg != "" {
			go a.SetOptionByUser("mode", arg)
		} else {
			go a.OpenConfigPicker("mode", "Agent Mode", ui.IconSliders, "Search agent modes…")
		}
		return true

	case "resume", "conversations", "load":
		if arg != "" {
			go func() {
				if err := a.ensureConnectedAndLoad(a.ctx, arg); err != nil {
					a.pushToast("error", "Resume failed: "+err.Error())
				}
			}()
		} else {
			go a.OpenResumePicker()
		}
		return true

	case "continue":
		go a.ContinueLatestConversation()
		return true

	case "fork":
		go a.ForkCurrentConversation()
		return true

	case "rename", "title":
		go a.RenameConversation(arg)
		return true

	case "add-dir":
		go a.AddWorkspaceDirectory(arg)
		return true

	case "usage", "quota", "credits":
		a.StartAccountUsageLocked("")
		return true

	case "context":
		go a.ShowContextCard()
		return true

	case "skills":
		if strings.EqualFold(arg, "reload") {
			go a.ReloadLocalSkills()
		} else {
			go a.OpenSkillsPicker()
		}
		return true

	case "mcp":
		a.StartMCPCardLocked(arg)
		return true

	case "plugin", "plugins":
		a.StartPluginCardLocked(arg)
		return true

	case "agents", "agent":
		a.StartAgentsCardLocked(arg)
		return true

	case "swarm":
		switch strings.ToLower(arg) {
		case "board", "pane":
			a.openSwarmWorkspaceLocked(SwarmTabBoard)
			return true
		case "overview":
			a.openSwarmWorkspaceLocked(SwarmTabOverview)
			return true
		case "agents", "workers", "roster":
			a.openSwarmWorkspaceLocked(SwarmTabAgents)
			return true
		}
		return false

	case "queue":
		go a.SetQueuedMessagesMode(arg)
		return true

	case "diff":
		a.StartWorkspaceDiffWithArgsLocked("", arg)
		return true

	case "new", "clear":
		go a.ResetToNewSession()
		return true

	case "copy":
		go a.CopyAssistantResponse(arg)
		return true

	case "paste":
		go a.HandleClipboardPaste(true)
		return true

	case "export":
		go a.ExportTranscriptMarkdown(arg)
		return true

	case "login":
		go a.OpenAuthPicker()
		return true

	case "logout":
		go func() {
			_ = a.LogoutAccount()
		}()
		return true

	case "exit", "quit":
		a.requestExitLocked()
		return true
	}

	return false
}

// ContinueLatestConversation loads the most recently updated saved conversation
// for the active workspace directory.
func (a *App) ContinueLatestConversation() {
	if err := a.continueLatestSession(a.ctx); err != nil {
		a.pushToast("warning", err.Error())
		return
	}
	a.pushToast("success", "Resumed latest conversation")
}

// ForkCurrentConversation branches the active ACP session into a new session ID
// while preserving the current transcript on screen.
func (a *App) ForkCurrentConversation() {
	cl, sid, err := a.ensureSession(a.ctx)
	if err != nil {
		a.pushToast("error", "Fork failed: "+err.Error())
		return
	}

	a.mu.Lock()
	cwd := a.cwd
	a.mu.Unlock()

	st, err := cl.ForkSession(a.ctx, sid, cwd)
	if err != nil {
		a.pushToast("error", "Fork failed: "+err.Error())
		return
	}

	a.mu.Lock()
	a.applySessionStateLocked(st)
	newID := a.sessionID
	a.mu.Unlock()
	a.requestRedraw()
	a.pushToast("success", "Forked conversation to "+firstNonEmptyStr(newID, "new session"))
}

// RenameConversation updates and persists the display title and terminal tab
// title for the active conversation.
func (a *App) RenameConversation(rawTitle string) {
	title := strings.TrimSpace(firstLineOnly(rawTitle))
	if title == "" {
		a.pushToast("warning", "Usage: /rename <title>")
		return
	}
	a.mu.Lock()
	sid := a.sessionID
	a.sessionName = title
	tty := a.tty
	a.mu.Unlock()

	if sid != "" {
		a.SaveSessionCustomTitle(sid, title)
	} else {
		if tty != nil {
			tty.SetTitle("Antigravity · " + title)
		}
		a.requestRedraw()
	}
	a.pushToast("success", "Renamed conversation to "+title)
}

// AddWorkspaceDirectory grants the active ACP session file-system and `@file`
// indexing access to an additional root directory and syncs live ACP
// `additionalDirectories` when idle.
func (a *App) AddWorkspaceDirectory(rawPath string) {
	trimmed := strings.Trim(strings.TrimSpace(rawPath), `"'`)
	if trimmed == "" {
		a.pushToast("warning", "Usage: /add-dir <directory>")
		return
	}

	a.mu.Lock()
	cwd := a.cwd
	homeDir := a.opts.HomeDir
	a.mu.Unlock()

	absDir, err := resolveUserPath(trimmed, cwd, homeDir)
	if err != nil {
		a.pushToast("error", "Invalid directory path: "+err.Error())
		return
	}
	info, err := os.Stat(absDir)
	if err != nil || !info.IsDir() {
		a.pushToast("error", "Directory not found: "+pathutil.DisplayPath(absDir, cwd))
		return
	}

	a.mu.Lock()
	already := slices.ContainsFunc(a.opts.AddDirs, func(existing string) bool {
		return pathutil.SameDir(existing, absDir)
	}) || pathutil.SameDir(a.cwd, absDir)
	a.mu.Unlock()

	disp := pathutil.DisplayPath(absDir, cwd)
	if already {
		a.pushToast("info", "Workspace already includes "+disp)
		return
	}
	if err := a.AddSessionDirectory(a.ctx, absDir); err != nil {
		a.pushToast("warning", "Added workspace directory "+disp+" locally (live sync failed: "+truncateSingleLine(err.Error(), 80)+")")
		return
	}
	a.pushToast("success", "Added workspace directory "+disp)
}

func resolveUserPath(rawPath, cwd, homeDir string) (string, error) {
	trimmed := strings.Trim(strings.TrimSpace(rawPath), `"'`)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "~") {
		home := homeDir
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home != "" {
			if trimmed == "~" {
				trimmed = home
			} else if strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
				trimmed = filepath.Join(home, trimmed[2:])
			}
		}
	}
	if !filepath.IsAbs(trimmed) && cwd != "" {
		trimmed = filepath.Join(cwd, trimmed)
	}
	return filepath.Abs(trimmed)
}

// ExportTranscriptMarkdown renders the current conversation turns to Markdown
// and writes them to rawPath (defaulting to `<cwd>/antigravity-export-<ts>.md`).
func (a *App) ExportTranscriptMarkdown(rawPath string) {
	now := time.Now()
	a.mu.Lock()
	cwd := a.cwd
	homeDir := a.opts.HomeDir
	title := a.sessionName
	turns := a.snapshotTurnsForExportLocked()
	a.mu.Unlock()

	if len(turns) == 0 {
		a.pushToast("warning", "No conversation messages to export yet")
		return
	}

	defaultName := fmt.Sprintf("antigravity-export-%s.md", now.Format("20060102-150405"))
	trimmed := strings.Trim(strings.TrimSpace(rawPath), `"'`)
	var target string
	if trimmed == "" {
		target = filepath.Join(cwd, defaultName)
	} else {
		resolved, err := resolveUserPath(trimmed, cwd, homeDir)
		if err != nil {
			a.pushToast("error", "Invalid export path: "+err.Error())
			return
		}
		target = resolved
		if st, err := os.Stat(target); err == nil && st.IsDir() {
			target = filepath.Join(target, defaultName)
		}
	}

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		a.pushToast("error", "Export failed: "+err.Error())
		return
	}
	md := FormatTranscriptMarkdown(title, cwd, turns, now)
	if err := writeFileAtomic(target, []byte(md), 0o644); err != nil {
		a.pushToast("error", "Export failed: "+err.Error())
		return
	}
	a.pushToast("success", "Exported conversation to "+pathutil.DisplayPath(target, cwd))
}

func writeFileAtomic(target string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".tagy-export-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (a *App) snapshotTurnsForExportLocked() []*ConversationTurn {
	if len(a.turns) == 0 {
		return nil
	}
	out := make([]*ConversationTurn, 0, len(a.turns))
	for _, t := range a.turns {
		cp := &ConversationTurn{ID: t.ID}
		if t.User != nil {
			u := *t.User
			u.Files = slices.Clone(t.User.Files)
			u.Images = slices.Clone(t.User.Images)
			cp.User = &u
		}
		if len(t.Items) > 0 {
			cp.Items = make([]*TurnItem, 0, len(t.Items))
			for _, it := range t.Items {
				if it == nil || it.Kind == ItemNotice {
					continue
				}
				ic := *it
				ic.Files = slices.Clone(it.Files)
				ic.Images = slices.Clone(it.Images)
				if it.Tool != nil {
					tc := *it.Tool
					tc.Diffs = slices.Clone(it.Tool.Diffs)
					tc.Images = slices.Clone(it.Tool.Images)
					tc.QuestionPrompts = slices.Clone(it.Tool.QuestionPrompts)
					tc.QuestionSummary = slices.Clone(it.Tool.QuestionSummary)
					if it.Tool.ExitCode != nil {
						code := *it.Tool.ExitCode
						tc.ExitCode = &code
					}
					ic.Tool = &tc
				}
				cp.Items = append(cp.Items, &ic)
			}
		}
		if t.Footer != nil {
			f := *t.Footer
			cp.Footer = &f
		}
		if cp.User == nil && len(cp.Items) == 0 && cp.Footer == nil {
			continue
		}
		out = append(out, cp)
	}
	return out
}

// FormatTranscriptMarkdown renders conversation turns into clean Markdown.
func FormatTranscriptMarkdown(title, cwd string, turns []*ConversationTurn, exportedAt time.Time) string {
	var b strings.Builder
	heading := firstNonEmptyStr(strings.TrimSpace(title), "Antigravity Conversation")
	fmt.Fprintf(&b, "# %s\n\n", heading)
	if !exportedAt.IsZero() {
		fmt.Fprintf(&b, "- Exported: %s\n", exportedAt.Local().Format("2006-01-02 15:04:05"))
	}
	if strings.TrimSpace(cwd) != "" {
		fmt.Fprintf(&b, "- Workspace: `%s`\n", filepath.ToSlash(filepath.Clean(cwd)))
	}
	b.WriteByte('\n')

	for i, turn := range turns {
		if i > 0 {
			b.WriteString("---\n\n")
		}
		fmt.Fprintf(&b, "## Turn %d\n\n", i+1)

		if turn.User != nil {
			u := turn.User
			if !u.StartedAt.IsZero() {
				fmt.Fprintf(&b, "### User (%s)\n\n", u.StartedAt.Local().Format("15:04:05"))
			} else {
				b.WriteString("### User\n\n")
			}
			if len(u.Files) > 0 {
				var refs []string
				for _, f := range u.Files {
					refs = append(refs, "`"+formatAtMentionToken(f)+"`")
				}
				fmt.Fprintf(&b, "Files: %s\n\n", strings.Join(refs, ", "))
			}
			if len(u.Images) > 0 {
				writeExportImages(&b, u.Images, cwd)
			}
			if txt := strings.TrimSpace(u.Text); txt != "" {
				b.WriteString(txt)
				b.WriteString("\n\n")
			}
		}

		if len(turn.Items) > 0 {
			b.WriteString("### Assistant\n\n")
			for _, it := range turn.Items {
				if it == nil {
					continue
				}
				switch it.Kind {
				case ItemThought:
					if txt := strings.TrimSpace(it.Text); txt != "" {
						b.WriteString("<details>\n<summary>Reasoning</summary>\n\n")
						b.WriteString(txt)
						b.WriteString("\n\n</details>\n\n")
					}
				case ItemMessage:
					if txt := strings.TrimSpace(it.Text); txt != "" {
						b.WriteString(txt)
						b.WriteString("\n\n")
					}
					if len(it.Images) > 0 {
						writeExportImages(&b, it.Images, cwd)
					}
				case ItemTool, ItemSubagent:
					if it.Tool != nil {
						writeExportTool(&b, it.Tool, cwd)
					}
				}
			}
		}

		if f := turn.Footer; f != nil {
			switch {
			case f.ErrorText != "":
				fmt.Fprintf(&b, "> **Error:** %s\n\n", strings.TrimSpace(f.ErrorText))
			case f.Aborted:
				b.WriteString("> *Interrupted*\n\n")
			default:
				var meta []string
				if f.Duration > 0 {
					meta = append(meta, formatDuration(f.Duration))
				}
				if f.Usage.TotalTokens > 0 {
					meta = append(meta, formatWithCommas(f.Usage.TotalTokens)+" tokens")
				}
				if len(meta) > 0 {
					fmt.Fprintf(&b, "*%s*\n\n", strings.Join(meta, " · "))
				}
			}
		}
	}
	return b.String()
}

func writeExportImages(b *strings.Builder, imgs []ImageAttachment, cwd string) {
	for i, img := range imgs {
		name := firstNonEmptyStr(img.Name, fmt.Sprintf("Image #%d", i+1))
		dims := ""
		if img.Width > 0 && img.Height > 0 {
			dims = fmt.Sprintf(" (%d×%d)", img.Width, img.Height)
		}
		if img.Path != "" {
			fmt.Fprintf(b, "- Image: %s%s — `%s`\n", name, dims, pathutil.DisplayPath(img.Path, cwd))
		} else {
			fmt.Fprintf(b, "- Image: %s%s\n", name, dims)
		}
	}
	b.WriteByte('\n')
}

func writeExportTool(b *strings.Builder, t *ToolEntry, cwd string) {
	_, verb := classifyToolVerb(t)
	target := firstNonEmptyStr(firstLineOnly(t.Target), t.Title)
	header := verb
	if t.IsSubagent {
		header = firstNonEmptyStr(t.SubagentRole, "Subagent")
		target = firstNonEmptyStr(t.SubagentTask, target)
	}
	if target != "" {
		fmt.Fprintf(b, "#### %s: `%s`", header, target)
	} else {
		fmt.Fprintf(b, "#### %s", header)
	}
	var statusParts []string
	if t.Status != "" {
		statusParts = append(statusParts, t.Status)
	}
	if t.ExitCode != nil && *t.ExitCode != 0 {
		statusParts = append(statusParts, fmt.Sprintf("exit %d", *t.ExitCode))
	}
	if len(statusParts) > 0 {
		fmt.Fprintf(b, " (%s)", strings.Join(statusParts, ", "))
	}
	b.WriteString("\n\n")

	if t.IsQuestion && len(t.QuestionSummary) > 0 {
		for _, qa := range t.QuestionSummary {
			ans := qa.Answer
			if qa.Skipped {
				ans = firstNonEmptyStr(ans, "Skipped")
			}
			fmt.Fprintf(b, "- **Q:** %s\n  - **A:** %s\n", qa.Prompt, ans)
		}
		b.WriteByte('\n')
	}

	if cmd := strings.TrimSpace(t.Command); cmd != "" {
		fence := markdownFenceFor(cmd)
		fmt.Fprintf(b, "%sbash\n%s\n%s\n\n", fence, cmd, fence)
	}

	for _, d := range t.Diffs {
		if d.Path != "" {
			fmt.Fprintf(b, "Diff `%s` (+%d / -%d):\n\n", d.Path, d.Added, d.Deleted)
		}
		if unified := strings.TrimRight(d.Unified, "\r\n"); unified != "" {
			fence := markdownFenceFor(unified)
			fmt.Fprintf(b, "%sdiff\n%s\n%s\n\n", fence, unified, fence)
		}
	}

	if cleanOut := t.cleanOutputText(); cleanOut != "" {
		if len(cleanOut) > maxExportToolOutputBytes {
			cleanOut = truncateUTF8Bytes(cleanOut, maxExportToolOutputBytes) + "\n… [truncated]"
		}
		fence := markdownFenceFor(cleanOut)
		fmt.Fprintf(b, "%s\n%s\n%s\n\n", fence, cleanOut, fence)
	}

	if len(t.Images) > 0 {
		writeExportImages(b, t.Images, cwd)
	}
}

// CopyAssistantResponse copies the nth most recent assistant response (1-based, default 1)
// to the system clipboard.
func (a *App) CopyAssistantResponse(arg string) {
	nth := 1
	if trimmed := strings.TrimSpace(arg); trimmed != "" {
		if v, err := strconv.Atoi(trimmed); err == nil && v > 0 {
			nth = v
		}
	}

	a.mu.Lock()
	var responses []string
	for i := len(a.turns) - 1; i >= 0; i-- {
		var parts []string
		for _, it := range a.turns[i].Items {
			if it.Kind == ItemMessage && strings.TrimSpace(it.Text) != "" {
				parts = append(parts, strings.TrimSpace(it.Text))
			}
		}
		if len(parts) > 0 {
			responses = append(responses, strings.Join(parts, "\n\n"))
		}
	}
	a.mu.Unlock()

	if len(responses) == 0 {
		a.pushToast("warning", "No assistant response available to copy yet")
		return
	}
	if nth > len(responses) {
		nth = len(responses)
	}
	if err := writeSystemClipboard(responses[nth-1]); err != nil {
		a.pushToast("error", "Clipboard copy failed: "+err.Error())
		return
	}
	a.pushToast("success", "Copied assistant response to clipboard")
}

func (a *App) insertTextIntoComposer(token string) {
	a.mu.Lock()
	a.composer.Set(token)
	a.completion.Close()
	a.forceFocus = true
	a.mu.Unlock()
	a.requestRedraw()
	a.focusComposer()
}
