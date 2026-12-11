package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

const (
	frameCoalesceInterval = 16 * time.Millisecond
	maxEmbeddedFileBytes  = 128 * 1024
	maxImageAttachBytes   = 5 * 1024 * 1024

	composerNodeID      = "dock.composer"
	composerEditorID    = "dock.composer.body.input"
	pickerNodeID        = "layer.picker"
	questionsNodePrefix = "dock.questions."
	elicPromptInputID   = "dock.elic_prompt.ans"
)

var fallbackModeCycle = []string{"auto", "accept-edits", "plan", "default"}

// BackendStarter launches or attaches an ACP client. Defaults to acp.StartProcess.
type BackendStarter func(ctx context.Context, cfg acp.Config) (*acp.Client, error)

// Options configures an App instance.
type Options struct {
	Cwd             string
	HomeDir         string
	StateDir        string
	BrainRoots      []string
	AddDirs         []string
	Agent           string
	Sandbox         bool
	SkipPermissions bool
	InitialModel    string
	InitialEffort   string
	InitialMode     string
	ResumeID        string
	ContinueLast    bool
	OpenResume      bool
	InitialPrompt   string
	Version         string
	AgyBinary       string
	Logger          *slog.Logger
	StartBackend    BackendStarter
	ReadClipboard   func(ctx context.Context, preferImage bool) (ClipboardPayload, error)
	RunAgyCLI       func(ctx context.Context, cwd string, args ...string) ([]byte, error)
}

type toastNotice struct {
	ID      int
	Tone    ui.Tone
	Message string
	Expires time.Time
}

// App owns the live UI state, ACP session lifecycle, and TSP surface rendering.
type App struct {
	opts         Options
	logger       *slog.Logger
	startBackend BackendStarter

	ctx           context.Context
	cancel        context.CancelFunc
	backendCtx    context.Context
	backendCancel context.CancelFunc

	session *tern.Session
	surface *tern.Surface
	tty     *TTYWriter
	redraw  chan struct{}

	files WorkspaceFiles

	connectMu        sync.Mutex
	sessionMu        sync.Mutex
	mu               sync.Mutex
	cwd              string
	gitBranch        string
	gitBranchChecked time.Time

	client          *acp.Client
	connEpoch       uint64
	sessionEpoch    uint64
	canLoadSession  bool
	canCloseSession bool
	canAddDirs      bool
	canLogout       bool
	authMethods     []acp.AuthMethod
	authRequired    bool
	authErr         string
	authInFlight    bool
	reconnecting    bool
	stateDir        string
	logoBlobID      string
	agentVer        string
	welcomeModel    string
	tierName        string
	sessionID       string
	lastSessionID   string // retained across unexpected backend exits to reconnect via session/resume
	sessionName     string
	connState       string // "idle", "starting", "ready", "error"
	connErr         string
	exitRequested   bool
	forceFocus      bool
	pendingRevealID string

	configOpts      []acp.ConfigOption
	availableModels []acp.ModelDescriptor
	availableModes  []acp.ModeDescriptor
	modelThoughts   map[string]ModelThoughtSpec
	commands        []acp.SlashCommand
	localSkills     []LocalSkillSpec

	preferredModel     string
	preferredEffort    string
	preferredMode      string
	queuedMessagesMode string

	modelValue  string
	modelLabel  string
	effortValue string
	effortLabel string
	modeValue             string
	modeLabel             string
	skipPerms             bool
	backendSkipPerms      bool
	bypassBannerDismissed bool

	usedTokens    int64
	contextWindow int64

	turns           []*ConversationTurn
	toolIndex       map[string]*TurnItem
	foldOverrides   map[string]bool
	viewCacheEpoch  uint64
	liveTimers      map[string]float64
	activeTimerPass map[string]bool
	plan            []acp.PlanEntry
	showPlan        bool
	expandAll       bool
	autoFold        bool
	replaying       bool
	creatingSession bool
	running         bool
	bangRunning     bool
	promptSeq       uint64
	inFlightPrompts map[uint64]*inFlightPrompt
	turnStart       time.Time
	seqCounter      int

	queue             []queuedPrompt
	pendingImages     []ImageAttachment
	blobCache         map[string]string
	refreshingNotices map[string]bool
	usageReports      map[string]*UsageReport
	latestUsage       *UsageReport
	latestUsageAt     time.Time
	quotaInFlight     bool
	localCmdCancel    context.CancelFunc
	permQueue         []*pendingPermission
	elicQueue         []*elicitationSession

	composer       Composer
	completion     CompletionState
	picker         *PickerMenu
	swarm          SwarmState
	subagents      SubagentState
	showShortcuts  bool
	toasts         []toastNotice
	toastSeq       int
	lastCtrlC      time.Time
	lastNativeEdit time.Time
	lastNativeSend time.Time
	readClipboard  func(ctx context.Context, preferImage bool) (ClipboardPayload, error)
	lastAct        Activity
}

type osDiscard struct{}

func (osDiscard) Write(p []byte) (int, error) { return len(p), nil }

// NewApp creates a new chat frontend state machine initialized from CLI flags
// and `~/.gemini/antigravity-cli/settings.json`.
func NewApp(parent context.Context, opts Options) *App {
	ctx, cancel := context.WithCancel(parent)
	backendCtx, backendCancel := context.WithCancel(parent)
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(osDiscard{}, nil))
	}
	starter := opts.StartBackend
	if starter == nil {
		starter = acp.StartProcess
	}
	if opts.Version == "" {
		opts.Version = "0.1.0"
	}

	var prefs acp.UserPreferences
	var initialSkills []LocalSkillSpec
	if opts.StartBackend == nil || opts.HomeDir != "" {
		if loaded, err := acp.LoadUserPreferences(opts.HomeDir); err == nil {
			prefs = loaded
		}
		initialSkills = DiscoverLocalSkills(opts.Cwd, opts.HomeDir)
	} else {
		initialSkills = DiscoverLocalSkills(opts.Cwd, opts.Cwd)
	}

	stateDir := resolveAppStateDir(opts)

	prefModel, prefEffort, prefMode := resolveInitialPreferences(opts, prefs)
	baseLabel, _ := acp.SplitModelLabel(prefModel)
	displayModel := firstNonEmptyStr(baseLabel, prefModel, "Auto")
	welcomeModel := firstNonEmptyStr(
		acp.FormatSettingsModel(displayModel, prefEffort),
		prefs.Model,
		displayModel,
	)

	queuedMode := "queue"
	if prefs.HasQueuedMessages {
		queuedMode = firstNonEmptyStr(acp.NormalizeQueuedMessages(prefs.QueuedMessages), "queue")
	}

	a := &App{
		opts:            opts,
		logger:          logger,
		startBackend:    starter,
		readClipboard:   opts.ReadClipboard,
		ctx:             ctx,
		cancel:          cancel,
		backendCtx:      backendCtx,
		backendCancel:   backendCancel,
		redraw:          make(chan struct{}, 1),
		cwd:             opts.Cwd,
		stateDir:        stateDir,
		agentVer:        strings.TrimSpace(os.Getenv("TAGY_AGY_VERSION")),
		welcomeModel:    welcomeModel,
		connState:       "idle",
		canLoadSession:  true,
		modelThoughts:   make(map[string]ModelThoughtSpec),
		localSkills:     initialSkills,
		preferredModel:     prefModel,
		preferredEffort:    prefEffort,
		preferredMode:      prefMode,
		queuedMessagesMode: queuedMode,
		modelValue:         prefModel,
		modelLabel:      displayModel,
		effortValue:     prefEffort,
		effortLabel:     strings.ToLower(prefEffort),
		modeValue:        prefMode,
		modeLabel:        prettyModeName(prefMode),
		skipPerms:        opts.SkipPermissions,
		backendSkipPerms: opts.SkipPermissions,
		toolIndex:       make(map[string]*TurnItem),
		foldOverrides:   make(map[string]bool),
		inFlightPrompts: make(map[uint64]*inFlightPrompt),
		swarm:           newSwarmState(),
		subagents:       newSubagentState(),
		autoFold:        true,
		lastAct:         Activity{State: "idle"},
	}
	a.swarm.SetWorkspaceDir(a.cwd)
	if stateDir != "" && strings.TrimSpace(opts.Cwd) != "" {
		if hist, err := acp.LoadPromptHistory(stateDir, opts.Cwd); err == nil && len(hist) > 0 {
			a.composer.SetHistory(hist)
		}
	}
	go a.probeGitBranchAsync()
	return a
}

func resolveAppStateDir(opts Options) string {
	if explicit := strings.TrimSpace(opts.StateDir); explicit != "" {
		return filepath.Clean(explicit)
	}
	if opts.StartBackend == nil {
		if resolved, err := acp.ResolveStateDir("", opts.HomeDir); err == nil {
			return resolved
		}
		return ""
	}
	// Under custom mock backends (unit tests), keep state isolated inside HomeDir
	// unless StateDir was explicitly specified so host TAGY_DATA_DIR never leaks.
	if home := strings.TrimSpace(opts.HomeDir); home != "" {
		return filepath.Join(home, ".gemini", "antigravity-cli", "tagy")
	}
	return ""
}

// StateDir returns the resolved local state directory used for session titles
// and per-cwd prompt history persistence (may be empty if disabled in tests).
func (a *App) StateDir() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stateDir
}

// PersistPromptHistory appends prompt to the per-cwd persisted prompt history.
func (a *App) PersistPromptHistory(prompt string) {
	a.mu.Lock()
	stateDir := a.stateDir
	cwd := a.cwd
	a.mu.Unlock()
	if stateDir == "" || strings.TrimSpace(cwd) == "" || strings.TrimSpace(prompt) == "" {
		return
	}
	if err := acp.AppendPromptHistory(stateDir, cwd, prompt); err != nil {
		a.logger.Warn("persist prompt history failed", "err", err)
	}
}

// SaveSessionCustomTitle persists a custom display title for sessionID and
// updates the active window/session title when sessionID matches the open chat.
func (a *App) SaveSessionCustomTitle(sessionID, title string) {
	title = strings.TrimSpace(firstLineOnly(title))
	a.mu.Lock()
	stateDir := a.stateDir
	if sessionID == "" {
		sessionID = a.sessionID
	}
	var tty *TTYWriter
	if sessionID != "" && sessionID == a.sessionID {
		a.sessionName = title
		tty = a.tty
	}
	a.mu.Unlock()

	if stateDir != "" && sessionID != "" {
		if err := acp.SaveSessionTitle(stateDir, sessionID, title); err != nil {
			a.logger.Warn("save session custom title failed", "sessionId", sessionID, "err", err)
		}
	}
	if tty != nil && title != "" {
		tty.SetTitle("Antigravity · " + title)
	}
	a.requestRedraw()
}

func resolveInitialPreferences(opts Options, prefs acp.UserPreferences) (modelVal, effortVal, modeVal string) {
	cliModel := strings.TrimSpace(opts.InitialModel)
	cliEffort := strings.ToLower(strings.TrimSpace(opts.InitialEffort))
	cliMode := strings.ToLower(strings.TrimSpace(opts.InitialMode))

	switch {
	case cliModel != "":
		base, parsedEff := acp.SplitModelLabel(cliModel)
		modelVal = firstNonEmptyStr(base, cliModel)
		effortVal = firstNonEmptyStr(cliEffort, parsedEff, prefs.Effort)
	case prefs.HasModel:
		modelVal = prefs.BaseModel
		effortVal = firstNonEmptyStr(cliEffort, prefs.Effort)
	default:
		effortVal = cliEffort
	}

	switch {
	case cliMode != "":
		modeVal = cliMode
	case prefs.HasMode:
		modeVal = firstNonEmptyStr(prefs.Mode, "default")
	default:
		modeVal = "auto"
	}
	return modelVal, effortVal, modeVal
}

// RunTSP attaches App to an open Tern Session, immediately warms up `agy acp`
// asynchronously in the background while keeping the composer responsive, and
// drives the TSP event loop until exit.
func (a *App) RunTSP(s *tern.Session, tty *TTYWriter) error {
	a.mu.Lock()
	a.session = s
	a.tty = tty
	cwd := a.cwd
	addDirs := slices.Clone(a.opts.AddDirs)
	a.mu.Unlock()

	title := "Antigravity · " + filepath.Base(cwd)
	if blobID, blobErr := s.Blob(AgyRainbowLogoSVG(), "image/svg+xml"); blobErr == nil {
		a.mu.Lock()
		a.logoBlobID = blobID
		a.mu.Unlock()
	}

	// Open with `Chat: true` and `Role: "tagy.chat"` — styling comes purely from
	// the plugin's `styles.css` (scoped to `.sf-region[data-surface='tagy.chat']`).
	sf, err := s.Open(tern.SurfaceOptions{
		Mode:  tern.Inline,
		Title: title,
		Role:  "tagy.chat",
		Chat:  true,
		Font:  tern.FontSans,
	})
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.surface = sf
	a.mu.Unlock()
	// Emit OSC 2 after s.Open so Tern does not discard a pre-open pane title.
	if tty != nil {
		tty.SetTitle(title)
	}

	go a.renderLoop()
	go a.syncAllImageBlobs()
	go func() {
		a.files.MatchInRoots(cwd, addDirs, "", nil)
	}()

	// Render the initial frame immediately and focus the main composer editor.
	a.mu.Lock()
	a.forceFocus = true
	a.mu.Unlock()
	a.requestRedraw()

	// Immediately connect and warm up `agy acp` (`Initialize` + `NewSession` /
	// `LoadSession` / `ResumeSession`) in the background without blocking typing.
	go a.warmupSessionOnStartup()

	runErr := s.Run(a.ctx, func(in tern.Input) error {
		switch ev := in.(type) {
		case tern.Key:
			return a.HandleKey(ev)
		case *tern.Resize, *tern.Theme, *tern.Features:
			a.requestRedraw()
		case *tern.ErrorEvent:
			a.logger.Warn("tsp surface error", "msg", ev.Msg, "id", ev.ID, "sheet", ev.Sheet)
		}
		return nil
	})

	a.Shutdown()
	if errors.Is(runErr, tern.ErrStop) || errors.Is(runErr, context.Canceled) {
		return nil
	}
	return runErr
}

func (a *App) requestExitLocked() {
	a.exitRequested = true
	a.cancel()
}

// Shutdown closes the TSP surface first (so in-flight replies are drained before
// stdin reading stops), clears OSC 7501 status, closes the active ACP session,
// cancels work, and stops `agy acp`.
func (a *App) Shutdown() {
	a.mu.Lock()
	a.exitRequested = true
	sf := a.surface
	tty := a.tty
	cl := a.client
	activeSID := a.sessionID
	a.client = nil
	a.connEpoch++
	a.sessionEpoch++
	clear(a.inFlightPrompts)
	bangCancel := a.localCmdCancel
	a.localCmdCancel = nil
	a.drainBlockedRequestsLocked(true)
	a.mu.Unlock()

	if sf != nil && !sf.Closed() {
		_ = sf.Close()
	}
	if tty != nil {
		tty.Clear()
	}
	if bangCancel != nil {
		bangCancel()
	}
	if cl != nil && activeSID != "" {
		a.closeSessionBestEffort(cl, activeSID)
	}

	a.cancel()
	a.backendCancel()
	if cl != nil {
		_ = cl.Close()
	}
}

// SessionID returns the active conversation ID (if any) for exit resume hints.
func (a *App) SessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessionID
}

// SnapshotView returns a thread-safe snapshot of the current 3-region TSP View.
func (a *App) SnapshotView() tern.View {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.BuildViewLocked()
}

func (a *App) requestRedraw() {
	select {
	case a.redraw <- struct{}{}:
	default:
	}
}

func (a *App) bumpViewCacheLocked() {
	a.viewCacheEpoch++
}

func (a *App) effectiveContextUsageLocked() (used, win int64, subagentName string) {
	win = a.contextWindow
	if a.subagents.ViewingRef != "" {
		if rec := a.subagents.RecordByRef(a.subagents.ViewingRef); rec != nil && rec.ContextTokens > 0 {
			if win <= 0 {
				win = inferDefaultContextWindow(rec.Model, a.modelValue, a.modelLabel)
			}
			return rec.ContextTokens, win, rec.DisplayName
		}
	}
	used = a.usedTokens
	if used <= 0 && a.subagents.ParentContextTokens > 0 {
		used = a.subagents.ParentContextTokens
	}
	if used > 0 && win <= 0 {
		win = inferDefaultContextWindow(a.modelValue, a.modelLabel)
	}
	return used, win, ""
}

func inferDefaultContextWindow(models ...string) int64 {
	for _, model := range models {
		lower := strings.ToLower(strings.TrimSpace(model))
		if strings.Contains(lower, "gemini") {
			return 1_048_576
		}
	}
	return 0
}

func (a *App) applyParentTranscriptTelemetryLocked() bool {
	changed := false
	if pCtx := a.subagents.ParentContextTokens; pCtx > 0 {
		if a.usedTokens <= 0 {
			a.usedTokens = pCtx
			if a.contextWindow <= 0 {
				a.contextWindow = inferDefaultContextWindow(a.modelValue, a.modelLabel)
			}
			changed = true
		} else if a.subagents.HasActive() && a.usedTokens < pCtx/2 {
			// Restore parent context when `agy acp` emits a smaller child subagent usage_update.
			a.usedTokens = pCtx
			changed = true
		}
	}
	if len(a.plan) == 0 && len(a.subagents.ParentPlan) > 0 && planHasOpenEntries(a.subagents.ParentPlan) {
		a.plan = slices.Clone(a.subagents.ParentPlan)
		changed = true
	}
	return changed
}

func planHasOpenEntries(entries []acp.PlanEntry) bool {
	for _, p := range entries {
		switch strings.ToLower(strings.TrimSpace(p.Status)) {
		case "completed", "done", "dropped", "skipped", "cancelled":
		default:
			return true
		}
	}
	return false
}

func (a *App) isComposerActiveLocked() bool {
	return len(a.permQueue) == 0 &&
		len(a.elicQueue) == 0 &&
		a.picker == nil &&
		!a.swarm.BoardOpen &&
		!a.subagents.TapeOpen
}

func (a *App) closeTransientPanelsLocked() {
	if a.picker != nil {
		a.picker = nil
		a.forceFocus = true
	}
	if a.swarm.BoardOpen {
		a.swarm.BoardOpen = false
		a.swarm.SearchFocused = false
		a.swarm.ReplyFocused = false
		a.swarm.LightboxIndex = -1
		a.forceFocus = true
	}
	if a.subagents.TapeOpen {
		a.subagents.TapeOpen = false
		a.forceFocus = true
	}
	a.subagents.PeekRef = ""
	a.showShortcuts = false
	a.completion.Close()
}

func (a *App) activeFocusTargetLocked() string {
	switch {
	case a.swarm.BoardOpen:
		if a.swarm.Tab == SwarmTabBoard && a.swarm.LightboxIndex < 0 {
			if a.swarm.SearchFocused {
				return swarmSearchInputID
			}
			if a.swarm.ReplyFocused {
				return swarmReplyInputID
			}
		}
		return ""
	case a.subagents.TapeOpen:
		return ""
	case len(a.permQueue) > 0:
		return ""
	case len(a.elicQueue) > 0:
		return a.elicQueue[0].ActiveFocusTarget()
	case a.picker != nil:
		return pickerNodeID
	default:
		return composerEditorID
	}
}

func (a *App) focusComposer() {
	a.mu.Lock()
	sf := a.surface
	canFocus := a.isComposerActiveLocked()
	a.mu.Unlock()
	if canFocus && sf != nil && !sf.Closed() {
		_ = sf.Focus(composerEditorID)
	}
}

// FocusSyncForTest returns the active focus target ID for deterministic unit testing.
func (a *App) FocusSyncForTest() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeFocusTargetLocked()
}

func (a *App) renderLoop() {
	lastFocusTarget := "__init__"
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
			a.mu.Lock()
			pruned := a.pruneToastsLocked(time.Now())
			a.mu.Unlock()
			swarmChanged := a.pollSwarmUnlocked()
			subagentsChanged := a.pollSubagentsUnlocked()
			if !pruned && !swarmChanged && !subagentsChanged {
				continue
			}
		case <-a.redraw:
		}

		a.mu.Lock()
		view := a.BuildViewLocked()
		act := a.computeActivityLocked()
		isStreaming := a.running
		targetFocus := a.activeFocusTargetLocked()
		forceFocus := a.forceFocus
		a.forceFocus = false
		revealID := a.pendingRevealID
		a.pendingRevealID = ""
		sf := a.surface
		tty := a.tty
		a.mu.Unlock()

		if tty != nil {
			tty.Report("tagy", act)
		}
		if sf != nil && !sf.Closed() {
			if err := sf.Render(view); err != nil && !errors.Is(err, tern.ErrClosed) {
				a.logger.Warn("render failed", "err", err)
			}
			if revealID != "" {
				_ = sf.Reveal(revealID, "nearest")
			}
			if forceFocus || targetFocus != lastFocusTarget {
				_ = sf.Focus(targetFocus)
				lastFocusTarget = targetFocus
			}
		}

		if isStreaming {
			timer := time.NewTimer(frameCoalesceInterval)
			select {
			case <-a.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

func (a *App) pushToast(level, msg string) {
	tone := ui.ToneInfo
	switch level {
	case "error":
		tone = ui.ToneError
	case "warning":
		tone = ui.ToneWarning
	case "success":
		tone = ui.ToneSuccess
	}
	a.mu.Lock()
	a.enqueueToastLocked(tone, msg)
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) enqueueToastLocked(tone ui.Tone, msg string) {
	a.toastSeq++
	a.toasts = append(a.toasts, toastNotice{
		ID:      a.toastSeq,
		Tone:    tone,
		Message: msg,
		Expires: time.Now().Add(4 * time.Second),
	})
	if len(a.toasts) > 3 {
		a.toasts = a.toasts[len(a.toasts)-3:]
	}
}

func (a *App) pruneToastsLocked(now time.Time) bool {
	if len(a.toasts) == 0 {
		return false
	}
	kept := a.toasts[:0]
	changed := false
	for _, t := range a.toasts {
		if now.Before(t.Expires) {
			kept = append(kept, t)
		} else {
			changed = true
		}
	}
	a.toasts = kept
	return changed
}

func (a *App) computeActivityLocked() Activity {
	if len(a.permQueue) > 0 {
		req := a.permQueue[0].Req
		title := firstNonEmptyStr(req.ToolCall.Title, req.ToolCall.Name, "tool execution")
		return Activity{
			State: "blocked",
			Kind:  "permission",
			Msg:   "Approve " + title + "?",
			Bell:  true,
		}
	}
	if len(a.elicQueue) > 0 {
		req := a.elicQueue[0].Req
		return Activity{
			State: "blocked",
			Kind:  "question",
			Msg:   firstNonEmptyStr(req.Message, req.Title, "Input required"),
			Bell:  true,
		}
	}
	if a.running {
		return Activity{State: "working"}
	}
	return a.lastAct
}

func (a *App) probeGitBranchAsync() {
	a.mu.Lock()
	cwd := a.cwd
	a.mu.Unlock()
	if strings.TrimSpace(cwd) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 400*time.Millisecond)
	defer cancel()
	out, err := pathutil.RunHiddenOutput(ctx, "", "git", "--no-optional-locks", "-C", cwd, "-c", "core.fsmonitor=false", "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return
	}
	b := strings.TrimSpace(string(out))
	if b != "" && b != "HEAD" {
		a.mu.Lock()
		a.gitBranch = b
		a.gitBranchChecked = time.Now()
		a.mu.Unlock()
		a.requestRedraw()
	}
}

func stripANSICodes(s string) string {
	var b bytes.Buffer
	inEsc := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == 0x1b {
			inEsc = true
			continue
		}
		if inEsc {
			if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
				inEsc = false
			}
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func limitLines(s string, maxLines int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	return strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n… (%d more lines)", len(lines)-maxLines)
}

func firstLineOnly(s string) string {
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		return s[:idx]
	}
	return s
}

func formatDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	default:
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	}
}

func compactCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return strconv.FormatInt(n, 10)
	}
}

func compactContextLimit(n int64) string {
	switch {
	case n >= 1_000_000:
		m := float64(n) / 1_048_576
		if m >= 0.95 && m <= 1.05 {
			return "1M"
		}
		if n%1_000_000 == 0 {
			return fmt.Sprintf("%dM", n/1_000_000)
		}
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		if n%1_000 == 0 {
			return fmt.Sprintf("%dk", n/1_000)
		}
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return strconv.FormatInt(n, 10)
	}
}

func formatWithCommas(n int64) string {
	if n < 0 {
		return "-" + formatWithCommas(-n)
	}
	raw := strconv.FormatInt(n, 10)
	if len(raw) <= 3 {
		return raw
	}
	var b strings.Builder
	rem := len(raw) % 3
	if rem > 0 {
		b.WriteString(raw[:rem])
		if len(raw) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(raw); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(raw[i : i+3])
	}
	return b.String()
}

func sanitizeKey(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "item"
	}
	return b.String()
}

func prettyModeName(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "default", "":
		return "Default"
	case "accept-edits":
		return "Accept edits"
	case "auto":
		return "Auto"
	case "plan":
		return "Plan"
	default:
		return mode
	}
}

func modeConsequenceHint(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "accept-edits":
		return "Workspace file edits run automatically; shell commands ask first."
	case "plan":
		return "Explores and drafts an implementation plan before making changes."
	case "default":
		return "Asks before file edits and shell commands."
	default:
		return "Workspace edits and safe sandboxed commands run automatically."
	}
}

func shortTimestamp(iso string) string {
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return iso
	}
	return t.Local().Format("2006-01-02 15:04")
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func joinNonEmptyStr(sep string, vals ...string) string {
	var parts []string
	for _, v := range vals {
		if v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, sep)
}
