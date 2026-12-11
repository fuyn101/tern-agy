package ui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

var canonicalThoughtOrder = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// ModelThoughtSpec holds the per-model `thought_level` capability dynamically
// derived at runtime from live `agy acp` `SessionState` (`Models.AvailableModels`
// and `ConfigOptions`).
type ModelThoughtSpec struct {
	Supported    bool
	DefaultValue string
	Options      []acp.ConfigChoice
}

func thoughtDisplayName(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "minimal":
		return "Minimal"
	case "low":
		return "Low"
	case "medium":
		return "Medium"
	case "high":
		return "High"
	case "xhigh":
		return "Extra"
	case "max":
		return "Max"
	default:
		if value == "" {
			return ""
		}
		return strings.ToUpper(value[:1]) + value[1:]
	}
}

// warmupSessionOnStartup connects and initializes `agy acp` immediately on `RunTSP`
// startup in the background (`NewSession`, `LoadSession`/`ResumeSession` when
// `--continue` or `--resume` was passed, or opening the `/resume` picker when
// `--open-resume` was requested) while the composer stays editable.
func (a *App) warmupSessionOnStartup() {
	switch {
	case a.opts.OpenResume:
		a.OpenResumePicker()
		return
	case a.opts.ResumeID != "":
		if err := a.ensureConnectedAndLoad(a.ctx, a.opts.ResumeID); err != nil && !errors.Is(err, context.Canceled) {
			a.pushToast("error", "Resume failed: "+err.Error())
		}
	case a.opts.ContinueLast:
		if err := a.continueLatestSession(a.ctx); err != nil && !errors.Is(err, context.Canceled) {
			a.pushToast("info", err.Error())
			_, _, _ = a.ensureSession(a.ctx)
		}
	default:
		_, _, _ = a.ensureSession(a.ctx)
	}

	if initPrompt := strings.TrimSpace(a.opts.InitialPrompt); initPrompt != "" {
		a.SubmitPrompt(initPrompt)
	}
}

func (a *App) recordConnectionErrorLocked(err error) {
	if err == nil {
		return
	}
	a.connState = "error"
	a.connErr = err.Error()
	if acp.IsAuthRequiredError(err) {
		a.authRequired = true
		a.authErr = err.Error()
	}
}

func (a *App) clearAuthErrorLocked() {
	a.authRequired = false
	a.authErr = ""
	if a.client != nil && a.connState == "error" {
		a.connState = "ready"
		a.connErr = ""
	}
}

func (a *App) closeSessionBestEffort(cl *acp.Client, sid string) {
	if cl == nil || strings.TrimSpace(sid) == "" {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = cl.CloseSession(closeCtx, sid)
}

// ensureClient connects and initializes `agy acp` if not already running.
func (a *App) ensureClient(ctx context.Context) (*acp.Client, error) {
	a.mu.Lock()
	if a.client != nil {
		cl := a.client
		a.mu.Unlock()
		return cl, nil
	}
	a.mu.Unlock()

	a.connectMu.Lock()
	defer a.connectMu.Unlock()

	a.mu.Lock()
	if a.client != nil {
		cl := a.client
		a.mu.Unlock()
		return cl, nil
	}
	a.connEpoch++
	connEpoch := a.connEpoch
	addDirs := slices.Clone(a.opts.AddDirs)
	skipPerms := a.skipPerms
	a.connState = "starting"
	a.connErr = ""
	a.mu.Unlock()
	a.requestRedraw()

	cl, err := a.startBackend(a.backendCtx, acp.Config{
		Binary:          a.opts.AgyBinary,
		Cwd:             a.cwd,
		AddDirs:         addDirs,
		Sandbox:         a.opts.Sandbox,
		SkipPermissions: skipPerms,
		Agent:           a.opts.Agent,
		ClientName:      "tagy",
		ClientVersion:   a.opts.Version,
		Callbacks: acp.Callbacks{
			OnUpdate:      a.onSessionUpdate,
			OnPermission:  a.onPermissionRequest,
			OnElicitation: a.onElicitationRequest,
			OnExit: func(exitErr error) {
				a.onBackendExitForEpoch(connEpoch, exitErr)
			},
		},
	})
	if err != nil {
		a.mu.Lock()
		if a.connEpoch == connEpoch {
			a.recordConnectionErrorLocked(err)
		}
		a.mu.Unlock()
		a.requestRedraw()
		return nil, err
	}

	initRes, err := cl.Initialize(ctx)
	if err != nil {
		_ = cl.Close()
		a.mu.Lock()
		if a.connEpoch == connEpoch {
			a.recordConnectionErrorLocked(err)
		}
		a.mu.Unlock()
		a.requestRedraw()
		return nil, err
	}

	a.mu.Lock()
	if a.connEpoch != connEpoch || a.exitRequested {
		a.mu.Unlock()
		_ = cl.Close()
		return nil, context.Canceled
	}
	a.client = cl
	a.backendSkipPerms = skipPerms
	if a.skipPerms == a.backendSkipPerms {
		a.bypassBannerDismissed = false
	}
	if initRes.AgentInfo.Version != "" {
		a.agentVer = initRes.AgentInfo.Version
	}
	// Default to true unless explicitly false when AgentInfo is populated; `session/load`
	// gracefully falls back to `session/resume` on RPC method-not-found as well.
	a.canLoadSession = initRes.AgentCapabilities.SupportsLoadSession() || initRes.AgentInfo.Name != ""
	a.canCloseSession = initRes.AgentCapabilities.SupportsClose()
	a.canAddDirs = initRes.AgentCapabilities.SupportsAdditionalDirectories()
	a.canLogout = initRes.AgentCapabilities.SupportsLogout()
	a.authMethods = slices.Clone(initRes.AuthMethods)
	a.connState = "ready"
	a.connErr = ""
	a.mu.Unlock()
	a.requestRedraw()
	return cl, nil
}

// ensureSession guarantees both a live `agy acp` client and an active `sessionId`,
// serializing concurrent callers so background warmup and user prompts share one session.
func (a *App) ensureSession(ctx context.Context) (*acp.Client, string, error) {
	cl, err := a.ensureClient(ctx)
	if err != nil {
		return nil, "", err
	}

	a.mu.Lock()
	if a.sessionID != "" {
		sid := a.sessionID
		a.mu.Unlock()
		return cl, sid, nil
	}
	a.mu.Unlock()

	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()

	a.mu.Lock()
	if a.client != nil && a.sessionID != "" {
		cl = a.client
		sid := a.sessionID
		a.mu.Unlock()
		return cl, sid, nil
	}
	reconnectID := a.lastSessionID
	a.sessionEpoch++
	sessEpoch := a.sessionEpoch
	a.creatingSession = true
	a.mu.Unlock()

	var st *acp.SessionState
	if reconnectID != "" {
		st, err = cl.ResumeSession(ctx, reconnectID, a.cwd)
		if err != nil {
			// Fall back to a fresh session if the previous conversation is no longer resumable.
			st, err = cl.NewSession(ctx, a.cwd)
		}
	} else {
		st, err = cl.NewSession(ctx, a.cwd)
	}
	if err != nil {
		a.mu.Lock()
		if a.sessionEpoch == sessEpoch {
			a.creatingSession = false
			if acp.IsAuthRequiredError(err) {
				a.recordConnectionErrorLocked(err)
			}
		}
		a.mu.Unlock()
		a.requestRedraw()
		return nil, "", err
	}

	a.mu.Lock()
	if a.sessionEpoch != sessEpoch {
		a.mu.Unlock()
		a.closeSessionBestEffort(cl, st.SessionID)
		return nil, "", context.Canceled
	}
	sid := st.SessionID
	a.sessionID = sid
	a.lastSessionID = ""
	a.clearAuthErrorLocked()
	wantModel := a.preferredModel
	wantEffort := a.preferredEffort
	wantMode := a.preferredMode
	a.observeSessionCatalogLocked(st)
	a.mu.Unlock()

	a.syncSessionPreferencesOnState(ctx, cl, st, wantModel, wantEffort, wantMode)
	cl.FlushNotifications(ctx)

	a.mu.Lock()
	if a.sessionEpoch != sessEpoch {
		a.mu.Unlock()
		a.closeSessionBestEffort(cl, sid)
		return nil, "", context.Canceled
	}
	a.creatingSession = false
	a.applySessionStateLocked(st)
	a.scheduleQuotaRefreshLocked(false)
	a.mu.Unlock()
	a.requestRedraw()

	return cl, sid, nil
}

func (a *App) ensureConnectedAndLoad(ctx context.Context, targetSessionID string) error {
	cl, err := a.ensureClient(ctx)
	if err != nil {
		return err
	}

	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()

	a.mu.Lock()
	prevSID := a.sessionID
	stateDir := a.stateDir
	wantModel := a.preferredModel
	wantEffort := a.preferredEffort
	wantMode := a.preferredMode
	a.turns = nil
	a.toolIndex = make(map[string]*TurnItem)
	a.refreshingNotices = nil
	a.usageReports = nil
	a.liveTimers = nil
	a.plan = nil
	a.usedTokens = 0
	a.contextWindow = 0
	a.sessionName = ""
	a.replaying = true
	a.creatingSession = true
	a.sessionEpoch++
	sessEpoch := a.sessionEpoch
	a.sessionID = targetSessionID
	a.lastSessionID = ""
	a.swarm.Reset()
	a.swarm.SyncFromDiskWithWorkspace(targetSessionID, a.opts.HomeDir, a.opts.BrainRoots, a.cwd)
	a.subagents.Reset()
	a.subagents.SyncFromDisk(targetSessionID, a.opts.HomeDir, a.opts.BrainRoots, &a.swarm, false)
	a.applyParentTranscriptTelemetryLocked()
	clear(a.inFlightPrompts)
	a.bangRunning = false
	a.running = false
	a.mu.Unlock()
	a.requestRedraw()

	if prevSID != "" && prevSID != targetSessionID {
		a.closeSessionBestEffort(cl, prevSID)
	}

	st, err := cl.LoadSession(ctx, targetSessionID, a.cwd)
	if err != nil {
		var rpcErr *acp.RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == -32601 {
			st, err = cl.ResumeSession(ctx, targetSessionID, a.cwd)
		}
	}
	if err == nil && st != nil {
		a.mu.Lock()
		stale := a.sessionEpoch != sessEpoch
		if !stale {
			a.observeSessionCatalogLocked(st)
		}
		a.mu.Unlock()
		if !stale {
			a.syncSessionPreferencesOnState(ctx, cl, st, wantModel, wantEffort, wantMode)
		}
	}
	cl.FlushNotifications(ctx)

	var customTitle string
	if err == nil && stateDir != "" {
		if titles, loadErr := acp.LoadSessionTitles(stateDir); loadErr == nil {
			customTitle = strings.TrimSpace(firstLineOnly(titles[targetSessionID]))
		}
	}

	var tty *TTYWriter
	a.mu.Lock()
	if a.sessionEpoch != sessEpoch {
		a.mu.Unlock()
		return nil
	}
	a.replaying = false
	a.creatingSession = false
	if err == nil {
		a.clearAuthErrorLocked()
		a.applySessionStateLocked(st)
		a.scheduleQuotaRefreshLocked(false)
		if customTitle != "" {
			a.sessionName = customTitle
			tty = a.tty
		}
		a.finalizeReplayedTurnsLocked()
	} else {
		a.sessionID = ""
		if acp.IsAuthRequiredError(err) {
			a.recordConnectionErrorLocked(err)
		}
	}
	a.mu.Unlock()
	if tty != nil && customTitle != "" {
		tty.SetTitle("Antigravity · " + customTitle)
	}
	a.requestRedraw()
	return err
}

func (a *App) continueLatestSession(ctx context.Context) error {
	cl, err := a.ensureClient(ctx)
	if err != nil {
		return err
	}
	list, err := cl.ListSessions(ctx, a.cwd)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return errors.New("no saved conversations found; starting fresh")
	}
	chosen := ""
	for _, s := range list {
		if pathutil.SameDir(s.Cwd, a.cwd) {
			chosen = s.SessionID
			break
		}
	}
	if chosen == "" {
		chosen = list[0].SessionID
	}
	return a.ensureConnectedAndLoad(ctx, chosen)
}

func (a *App) syncSessionPreferencesOnState(ctx context.Context, cl *acp.Client, st *acp.SessionState, wantModel, wantEffort, wantMode string) {
	if cl == nil || st == nil || st.SessionID == "" {
		return
	}
	if len(st.ConfigOptions) > 0 {
		st.ConfigOptions = a.syncSessionConfigOptions(ctx, cl, st.SessionID, st.ConfigOptions, st.Models.CurrentModelID, wantModel, wantEffort, wantMode)
		if m, ok := acp.FindConfig(st.ConfigOptions, "model"); ok && m.CurrentValue != "" {
			st.Models.CurrentModelID = m.CurrentValue
		}
		if md, ok := acp.FindConfig(st.ConfigOptions, "mode"); ok && md.CurrentValue != "" {
			st.Modes.CurrentModeID = md.CurrentValue
		}
		return
	}
	wantMode = strings.TrimSpace(wantMode)
	if wantMode != "" && st.Modes.CurrentModeID != "" && !strings.EqualFold(st.Modes.CurrentModeID, wantMode) {
		if len(st.Modes.AvailableModes) == 0 || modeExistsInDescriptors(st.Modes.AvailableModes, wantMode) {
			if updated, setErr := cl.SetConfigOption(ctx, st.SessionID, "mode", wantMode); setErr == nil {
				if len(updated) > 0 {
					st.ConfigOptions = updated
				}
				st.Modes.CurrentModeID = wantMode
			}
		}
	}
}

func (a *App) syncSessionConfigOptions(ctx context.Context, cl *acp.Client, sid string, serverOpts []acp.ConfigOption, fallbackModelID, wantModel, wantEffort, wantMode string) []acp.ConfigOption {
	if cl == nil || sid == "" {
		return serverOpts
	}
	if strings.TrimSpace(wantModel) != "" {
		curModel := fallbackModelID
		if m, ok := acp.FindConfig(serverOpts, "model"); ok {
			curModel = m.CurrentValue
		}
		if targetModel := resolveConfigChoice(serverOpts, "model", wantModel); targetModel != "" && targetModel != curModel {
			if updated, setErr := cl.SetConfigOption(ctx, sid, "model", targetModel); setErr == nil && len(updated) > 0 {
				serverOpts = updated
			}
		}
	}
	if tl, hasTL := acp.FindConfig(serverOpts, "thought_level"); hasTL && strings.TrimSpace(wantEffort) != "" {
		targetEffort := resolveThoughtChoiceWithClamp(tl.Options, wantEffort)
		if targetEffort != "" && targetEffort != tl.CurrentValue {
			if updated, setErr := cl.SetConfigOption(ctx, sid, "thought_level", targetEffort); setErr == nil && len(updated) > 0 {
				serverOpts = updated
			}
		}
	}
	wantMode = strings.TrimSpace(wantMode)
	if wantMode != "" {
		if md, hasMode := acp.FindConfig(serverOpts, "mode"); hasMode {
			if targetMode := resolveConfigChoice(serverOpts, "mode", wantMode); targetMode != "" && targetMode != md.CurrentValue {
				if updated, setErr := cl.SetConfigOption(ctx, sid, "mode", targetMode); setErr == nil && len(updated) > 0 {
					serverOpts = updated
				}
			}
		}
	}
	return serverOpts
}

func (a *App) observeSessionCatalogLocked(st *acp.SessionState) {
	if st == nil {
		return
	}
	if st.Meta.Antigravity.Tier.Name != "" {
		a.tierName = st.Meta.Antigravity.Tier.Name
	}
	if len(st.Models.AvailableModels) > 0 {
		a.availableModels = slices.Clone(st.Models.AvailableModels)
	}
	if len(st.Modes.AvailableModes) > 0 {
		a.availableModes = slices.Clone(st.Modes.AvailableModes)
	}
	if len(st.ConfigOptions) > 0 {
		a.observeLiveConfigOptionsLocked(st.ConfigOptions)
	}
	if len(a.availableModels) > 0 {
		a.deriveModelThoughtsLocked(a.availableModels)
	}
}

func (a *App) applySessionStateLocked(st *acp.SessionState) {
	if st == nil {
		return
	}
	a.swarm.SetWorkspaceDir(a.cwd)
	if st.SessionID != "" {
		changedSID := a.sessionID != st.SessionID
		a.sessionID = st.SessionID
		if changedSID && a.swarm.InspectSessionID == "" {
			a.swarm.SyncFromDiskWithWorkspace(st.SessionID, a.opts.HomeDir, a.opts.BrainRoots, a.cwd)
		}
		if changedSID {
			a.subagents.SyncFromDisk(st.SessionID, a.opts.HomeDir, a.opts.BrainRoots, &a.swarm, false)
			a.applyParentTranscriptTelemetryLocked()
		}
	}
	a.observeSessionCatalogLocked(st)
	if len(st.ConfigOptions) > 0 {
		a.syncDisplayFromConfigOptionsLocked()
		return
	}
	if st.Models.CurrentModelID != "" && a.modelValue == "" {
		a.modelValue = st.Models.CurrentModelID
		a.modelLabel = st.Models.CurrentModelID
	}
	if st.Modes.CurrentModeID != "" {
		a.modeValue = st.Modes.CurrentModeID
		a.modeLabel = a.lookupModeDisplayNameLocked(st.Modes.CurrentModeID)
	}
}

func (a *App) updateConfigOptionsLocked(opts []acp.ConfigOption) {
	if len(opts) == 0 {
		return
	}
	a.observeLiveConfigOptionsLocked(opts)
	a.syncDisplayFromConfigOptionsLocked()
}

func (a *App) observeLiveConfigOptionsLocked(opts []acp.ConfigOption) {
	a.configOpts = cloneConfigOptions(opts)
	if a.modelThoughts == nil {
		a.modelThoughts = make(map[string]ModelThoughtSpec)
	}
	modelOpt, hasModel := acp.FindConfig(opts, "model")
	if !hasModel || modelOpt.CurrentValue == "" {
		return
	}
	curModel := modelOpt.CurrentValue
	if tl, hasTL := acp.FindConfig(opts, "thought_level"); hasTL && len(tl.Options) > 0 {
		prev := a.modelThoughts[curModel]
		defVal := prev.DefaultValue
		if defVal == "" || matchChoiceValue(tl.Options, defVal) == "" {
			defVal = tl.CurrentValue
		}
		a.modelThoughts[curModel] = ModelThoughtSpec{
			Supported:    true,
			DefaultValue: defVal,
			Options:      slices.Clone(tl.Options),
		}
	} else {
		a.modelThoughts[curModel] = ModelThoughtSpec{Supported: false}
	}
}

// deriveModelThoughtsLocked derives per-model `thought_level` support and choices
// directly from `SessionState.Models.AvailableModels` + `ConfigOptions` with zero
// hardcoded model tables.
func (a *App) deriveModelThoughtsLocked(available []acp.ModelDescriptor) {
	modelOpt, ok := acp.FindConfig(a.configOpts, "model")
	if !ok || len(modelOpt.Options) == 0 {
		return
	}
	if a.modelThoughts == nil {
		a.modelThoughts = make(map[string]ModelThoughtSpec, len(modelOpt.Options))
	}

	exactModels := make(map[string]bool, len(modelOpt.Options))
	for _, ch := range modelOpt.Options {
		exactModels[ch.Value] = true
	}

	for _, ch := range modelOpt.Options {
		base := ch.Value
		sawExact := false
		defaultVal := ""
		var seenLevels []string

		for _, desc := range available {
			if desc.ModelID == base {
				sawExact = true
				continue
			}
			if exactModels[desc.ModelID] || !strings.HasPrefix(desc.ModelID, base+"-") {
				continue
			}
			lvl := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(desc.ModelID, base+"-")))
			if !isKnownThoughtSuffix(lvl, desc.Name) {
				continue
			}
			if defaultVal == "" {
				defaultVal = lvl
			}
			if !slices.Contains(seenLevels, lvl) {
				seenLevels = append(seenLevels, lvl)
			}
		}

		switch {
		case len(seenLevels) > 0:
			a.modelThoughts[base] = ModelThoughtSpec{
				Supported:    true,
				DefaultValue: defaultVal,
				Options:      orderThoughtChoices(seenLevels),
			}
		case sawExact:
			a.modelThoughts[base] = ModelThoughtSpec{Supported: false}
		}
	}
}

func (a *App) syncDisplayFromConfigOptionsLocked() {
	if m, ok := acp.FindConfig(a.configOpts, "model"); ok && m.CurrentValue != "" {
		a.modelValue = m.CurrentValue
		rawLbl := m.CurrentLabel()
		short, _ := acp.SplitModelLabel(rawLbl)
		a.modelLabel = firstNonEmptyStr(short, rawLbl, m.CurrentValue)
		a.welcomeModel = rawLbl
	}
	if eff, ok := acp.FindConfig(a.configOpts, "thought_level"); ok {
		a.effortValue = eff.CurrentValue
		a.effortLabel = strings.ToLower(eff.CurrentValue)
	} else {
		a.effortValue = ""
		a.effortLabel = ""
	}
	if md, ok := acp.FindConfig(a.configOpts, "mode"); ok && md.CurrentValue != "" {
		a.modeValue = md.CurrentValue
		a.modeLabel = firstNonEmptyStr(md.CurrentLabel(), prettyModeName(md.CurrentValue))
	}
}

func (a *App) lookupModeDisplayNameLocked(modeID string) string {
	if mdOpt, ok := acp.FindConfig(a.configOpts, "mode"); ok {
		for _, ch := range mdOpt.Options {
			if strings.EqualFold(ch.Value, modeID) && ch.Name != "" {
				return ch.Name
			}
		}
	}
	for _, d := range a.availableModes {
		if strings.EqualFold(d.ID, modeID) && d.Name != "" {
			return d.Name
		}
	}
	return prettyModeName(modeID)
}

func (a *App) canPersistSettingsLocked() bool {
	return a.opts.StartBackend == nil || a.opts.HomeDir != ""
}

func (a *App) persistUserPreferencesAsync(configID, baseModelLabel, effortVal, modeVal string) {
	a.mu.Lock()
	ok := a.canPersistSettingsLocked()
	homeDir := a.opts.HomeDir
	a.mu.Unlock()
	if !ok {
		return
	}
	var patch acp.UserPreferences
	switch configID {
	case "model", "thought_level":
		if strings.TrimSpace(baseModelLabel) == "" {
			return
		}
		patch = acp.UserPreferences{
			BaseModel:   baseModelLabel,
			Effort:      effortVal,
			ClearEffort: strings.TrimSpace(effortVal) == "",
		}
	case "mode":
		if strings.TrimSpace(modeVal) == "" {
			return
		}
		patch = acp.UserPreferences{Mode: modeVal}
	default:
		return
	}
	_ = acp.SaveUserPreferences(homeDir, patch)
}

const bypassPermissionsModeID = "bypass-permissions"

func isBypassModeAlias(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case bypassPermissionsModeID, "bypass", "dangerous", "dangerously-skip-permissions", "yolo":
		return true
	default:
		return false
	}
}

func (a *App) needsBypassRestartLocked() bool {
	return a.client != nil && a.skipPerms != a.backendSkipPerms
}

// SetBypassPermissions toggles runtime `--dangerously-skip-permissions` mode.
// When enabled, incoming and already-queued ACP permission requests are
// auto-approved immediately, and a non-modal restart prompt lets the user
// restart the `agy acp` subprocess in place (resuming the same conversation) so
// backend/subagent checks match.
func (a *App) SetBypassPermissions(enabled bool) {
	var pendingSteers []promptLaunch
	a.mu.Lock()
	a.skipPerms = enabled
	a.bypassBannerDismissed = false
	needsRestart := a.needsBypassRestartLocked()
	if enabled {
		for len(a.permQueue) > 0 {
			a.resolvePermissionLocked(true, false, false)
		}
		pendingSteers = a.dispatchPendingSteersLocked()
		if needsRestart {
			a.enqueueToastLocked(ui.ToneWarning, "Bypass active for ACP prompts — click Restart agy & resume to apply --dangerously-skip-permissions")
		} else {
			a.enqueueToastLocked(ui.ToneWarning, "Bypass permissions enabled — tool calls will be auto-approved")
		}
	} else {
		if needsRestart {
			a.enqueueToastLocked(ui.ToneInfo, "Bypass disabled — click Restart agy & resume to restore backend permission prompts")
		} else {
			a.enqueueToastLocked(ui.ToneInfo, "Bypass permissions disabled")
		}
	}
	a.bumpViewCacheLocked()
	a.mu.Unlock()
	a.requestRedraw()
	if enabled {
		a.focusComposer()
	}
	a.launchPrompts(pendingSteers)
}

// RestartBackendForPermissions cleanly restarts the `agy acp` child process with
// the current `skipPerms` flag and resumes the active session in place.
func (a *App) RestartBackendForPermissions() error {
	a.mu.Lock()
	cl := a.client
	sid := a.sessionID
	wasRunning := a.running
	targetSkip := a.skipPerms
	a.bypassBannerDismissed = false
	a.drainBlockedRequestsLocked(true)
	a.mu.Unlock()

	if wasRunning && cl != nil && sid != "" {
		_ = cl.Cancel(sid)
	}
	if err := a.Reconnect(); err != nil {
		return err
	}
	if targetSkip {
		a.pushToast("warning", "Restarted agy acp with --dangerously-skip-permissions (session resumed)")
	} else {
		a.pushToast("success", "Restarted agy acp with permission prompts enabled (session resumed)")
	}
	return nil
}

// CycleMode steps through real available execution modes (`Shift+Tab`) reported
// by live `agy acp` `SessionState` (`ConfigOptions` / `Modes.AvailableModes`).
// Exiting Bypass permissions returns to normal ACP modes without cycling back
// into Bypass automatically.
func (a *App) CycleMode() {
	a.mu.Lock()
	if a.skipPerms {
		a.skipPerms = false
		a.bypassBannerDismissed = false
	}
	var modes []string
	if opt, ok := acp.FindConfig(a.configOpts, "mode"); ok && len(opt.Options) > 0 {
		for _, ch := range opt.Options {
			if ch.Value != "" {
				modes = append(modes, ch.Value)
			}
		}
	} else if len(a.availableModes) > 0 {
		for _, m := range a.availableModes {
			if m.ID != "" {
				modes = append(modes, m.ID)
			}
		}
	}
	if len(modes) == 0 {
		modes = fallbackModeCycle
	}
	idx := slices.IndexFunc(modes, func(m string) bool { return strings.EqualFold(m, a.modeValue) })
	next := modes[(idx+1)%len(modes)]
	a.applyOptimisticOptionLocked("mode", next)
	a.preferredMode = a.modeValue
	modeVal := a.modeValue
	cl := a.client
	sid := a.sessionID
	a.mu.Unlock()

	a.persistUserPreferencesAsync("mode", "", "", modeVal)
	a.requestRedraw()

	if cl != nil && sid != "" {
		if err := a.applyConfigOption(a.ctx, cl, sid, "mode", next); err != nil {
			a.pushToast("error", "Failed to switch mode: "+err.Error())
		} else {
			a.mu.Lock()
			a.preferredMode = a.modeValue
			confirmedMode := a.modeValue
			a.mu.Unlock()
			a.persistUserPreferencesAsync("mode", "", "", confirmedMode)
		}
	}
}

// SetOptionByUser updates `model`, `thought_level`, or `mode`, synchronizing with
// the active `agy acp` session via `SetConfigOption` and persisting losslessly to
// `~/.gemini/antigravity-cli/settings.json`.
func (a *App) SetOptionByUser(configID, value string) {
	if configID == "mode" && isBypassModeAlias(value) {
		a.SetBypassPermissions(true)
		return
	}
	a.mu.Lock()
	if configID == "mode" && a.skipPerms {
		a.skipPerms = false
		a.bypassBannerDismissed = false
	}
	hasLiveOpts := len(a.configOpts) > 0
	if configID == "thought_level" && hasLiveOpts {
		if _, ok := acp.FindConfig(a.configOpts, "thought_level"); !ok {
			modelName := firstNonEmptyStr(a.modelLabel, "Current model")
			a.enqueueToastLocked(ui.ToneInfo, modelName+" does not use configurable thinking levels")
			a.mu.Unlock()
			a.requestRedraw()
			return
		}
	}

	resolved := strings.TrimSpace(value)
	if hasLiveOpts {
		matched := resolveConfigChoice(a.configOpts, configID, value)
		if matched == "" {
			if cfg, ok := acp.FindConfig(a.configOpts, configID); ok && len(cfg.Options) > 0 {
				a.enqueueToastLocked(ui.ToneWarning, fmt.Sprintf("%q is not available for %s", resolved, firstNonEmptyStr(a.modelLabel, cfg.Name)))
				a.mu.Unlock()
				a.requestRedraw()
				return
			}
		} else {
			resolved = matched
		}
	} else if configID == "mode" && len(a.availableModes) > 0 {
		if mID := matchModeDescriptor(a.availableModes, value); mID != "" {
			resolved = mID
		}
	}

	prevPreferredEffort := a.preferredEffort
	a.applyOptimisticOptionLocked(configID, resolved)
	switch configID {
	case "model":
		a.preferredModel = a.modelValue
		if a.effortValue != "" {
			a.preferredEffort = a.effortValue
		}
	case "thought_level":
		a.preferredEffort = a.effortValue
	case "mode":
		a.preferredMode = a.modeValue
	}
	modelLbl := a.modelLabel
	effVal := a.effortValue
	modeVal := a.modeValue
	cl := a.client
	sid := a.sessionID
	a.mu.Unlock()

	a.persistUserPreferencesAsync(configID, modelLbl, effVal, modeVal)
	a.requestRedraw()

	if cl != nil && sid != "" {
		if err := a.applyConfigOption(a.ctx, cl, sid, configID, resolved); err != nil {
			a.pushToast("error", err.Error())
			return
		}
		// When switching models, if the user had a preferred effort level that differs
		// from the new model's backend default, apply or clamp it cleanly.
		if configID == "model" && prevPreferredEffort != "" {
			a.mu.Lock()
			tlOpt, hasTL := acp.FindConfig(a.configOpts, "thought_level")
			a.mu.Unlock()
			if hasTL {
				targetEff := resolveThoughtChoiceWithClamp(tlOpt.Options, prevPreferredEffort)
				if targetEff != "" && targetEff != tlOpt.CurrentValue {
					_ = a.applyConfigOption(a.ctx, cl, sid, "thought_level", targetEff)
				}
			}
		}
		a.mu.Lock()
		switch configID {
		case "model":
			a.preferredModel = a.modelValue
			if a.effortValue != "" {
				a.preferredEffort = a.effortValue
			}
		case "thought_level":
			a.preferredEffort = a.effortValue
		case "mode":
			a.preferredMode = a.modeValue
		}
		cModelLbl := a.modelLabel
		cEffVal := a.effortValue
		cModeVal := a.modeValue
		a.mu.Unlock()
		a.persistUserPreferencesAsync(configID, cModelLbl, cEffVal, cModeVal)
	}
}

func (a *App) applyConfigOption(ctx context.Context, cl *acp.Client, sid, configID, value string) error {
	opts, err := cl.SetConfigOption(ctx, sid, configID, value)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.updateConfigOptionsLocked(opts)
	a.mu.Unlock()
	a.requestRedraw()
	return nil
}

func (a *App) applyOptimisticOptionLocked(configID, value string) {
	switch configID {
	case "model":
		for i := range a.configOpts {
			if strings.EqualFold(a.configOpts[i].ID, "model") {
				a.configOpts[i].CurrentValue = value
				break
			}
		}
		a.modelValue = value
		if mOpt, ok := acp.FindConfig(a.configOpts, "model"); ok {
			lbl := mOpt.CurrentLabel()
			short, _ := acp.SplitModelLabel(lbl)
			a.modelLabel = firstNonEmptyStr(short, lbl, value)
			a.welcomeModel = firstNonEmptyStr(lbl, value)
		} else {
			base, _ := acp.SplitModelLabel(value)
			a.modelLabel = firstNonEmptyStr(base, value)
			a.welcomeModel = value
		}

		if spec, known := a.modelThoughts[value]; known {
			if !spec.Supported || len(spec.Options) == 0 {
				a.removeThoughtConfigOptionLocked()
				a.effortValue = ""
				a.effortLabel = ""
			} else {
				wantEff := firstNonEmptyStr(a.effortValue, a.preferredEffort, spec.DefaultValue)
				chosen := resolveThoughtChoiceWithClamp(spec.Options, wantEff)
				if chosen == "" {
					chosen = firstNonEmptyStr(matchChoiceValue(spec.Options, spec.DefaultValue), spec.Options[0].Value)
				}
				a.setThoughtConfigOptionLocked(chosen, spec.Options)
				a.effortValue = chosen
				a.effortLabel = strings.ToLower(chosen)
			}
		}

	case "thought_level":
		norm := strings.ToLower(strings.TrimSpace(value))
		if norm == "extra" {
			norm = "xhigh"
		}
		for i := range a.configOpts {
			if strings.EqualFold(a.configOpts[i].ID, "thought_level") {
				a.configOpts[i].CurrentValue = norm
				break
			}
		}
		a.effortValue = norm
		a.effortLabel = norm

	case "mode":
		for i := range a.configOpts {
			if strings.EqualFold(a.configOpts[i].ID, "mode") {
				a.configOpts[i].CurrentValue = value
				break
			}
		}
		a.modeValue = value
		a.modeLabel = a.lookupModeDisplayNameLocked(value)
	}
}

func (a *App) removeThoughtConfigOptionLocked() {
	a.configOpts = slices.DeleteFunc(a.configOpts, func(opt acp.ConfigOption) bool {
		return strings.EqualFold(opt.ID, "thought_level") || strings.EqualFold(opt.Category, "thought_level")
	})
}

func (a *App) setThoughtConfigOptionLocked(current string, choices []acp.ConfigChoice) {
	tl := acp.ConfigOption{
		ID:           "thought_level",
		Name:         "Thinking Level",
		Category:     "thought_level",
		Type:         "select",
		CurrentValue: current,
		Options:      slices.Clone(choices),
	}
	for i := range a.configOpts {
		if strings.EqualFold(a.configOpts[i].ID, "thought_level") || strings.EqualFold(a.configOpts[i].Category, "thought_level") {
			a.configOpts[i] = tl
			return
		}
	}
	for i := range a.configOpts {
		if strings.EqualFold(a.configOpts[i].ID, "model") {
			a.configOpts = slices.Insert(a.configOpts, i+1, tl)
			return
		}
	}
	a.configOpts = append(a.configOpts, tl)
}

// OpenConfigPicker opens the native `ui.Picker` directly at the `Layer` root for
// `/model`, `/effort` (`thought_level`), or `/mode`.
// CycleEffort advances the active `thought_level` option to the next supported
// rung when the active model exposes configurable reasoning effort.
func (a *App) CycleEffort() {
	a.mu.Lock()
	opt, ok := acp.FindConfig(a.configOpts, "thought_level")
	if !ok || len(opt.Options) == 0 {
		a.mu.Unlock()
		return
	}
	levels := make([]string, 0, len(opt.Options))
	for _, ch := range opt.Options {
		if ch.Value != "" {
			levels = append(levels, ch.Value)
		}
	}
	cur := firstNonEmptyStr(opt.CurrentValue, a.effortValue)
	a.mu.Unlock()
	if len(levels) == 0 {
		return
	}
	idx := slices.IndexFunc(levels, func(v string) bool { return strings.EqualFold(v, cur) })
	next := levels[(idx+1)%len(levels)]
	a.SetOptionByUser("thought_level", next)
}

func (a *App) buildModelPickerColumnsLocked() []ui.PickerColumn {
	ctxPriority := 80.0
	cols := []ui.PickerColumn{
		{ID: "ctx", Head: "Context", Format: ui.FormatNum, Priority: &ctxPriority},
	}
	if a.latestUsage != nil && len(a.latestUsage.Groups) > 0 {
		q5hPriority := 65.0
		qWkPriority := 70.0
		cols = append(cols,
			ui.PickerColumn{ID: "q5h", Head: "5h", Format: ui.FormatDim, Priority: &q5hPriority, Min: 4},
			ui.PickerColumn{ID: "qwk", Head: "Week", Format: ui.FormatDim, Priority: &qWkPriority, Min: 4},
		)
	}
	return cols
}

func (a *App) OpenConfigPicker(configID, title string, icon ui.IconName, placeholder string) {
	menu := &PickerMenu{
		ConfigID:    configID,
		Title:       title,
		Subtitle:    "Antigravity ACP",
		Icon:        icon,
		Placeholder: placeholder,
		Noun:        "options",
		Loading:     true,
	}
	switch configID {
	case "model":
		menu.Title = ""
		menu.Subtitle = ""
		menu.Icon = ui.IconCpu
		menu.Size = ui.SizeMD
		menu.Layout = ui.LayoutRows
		menu.Anchor = "composer"
		menu.Density = "snug"
		menu.Search = "list"
		menu.Noun = "models"
		menu.Placeholder = "Search models…"
		menu.PrimaryLabel = "Use"
		menu.LevelFn = a.buildModelPickerLevelLocked
		menu.OnLevel = func(val string) {
			a.SetOptionByUser("thought_level", val)
		}
	case "mode":
		menu.Title = "Execution Mode"
		menu.Subtitle = ""
		menu.Icon = ui.IconSliders
		menu.Size = ui.SizeMD
		menu.Layout = ui.LayoutRows
		menu.Anchor = "composer"
		menu.Density = "snug"
		menu.HideQuery = true
		menu.Noun = "modes"
		menu.PrimaryLabel = "Switch"
	case "thought_level":
		menu.Title = "Thinking Level"
		menu.Subtitle = ""
		menu.Icon = ui.IconBrain
		menu.Size = ui.SizeMD
		menu.Layout = ui.LayoutRows
		menu.Anchor = "composer"
		menu.Density = "snug"
		menu.HideQuery = true
		menu.Noun = "levels"
		menu.PrimaryLabel = "Apply"
	}
	a.mu.Lock()
	if configID == "model" {
		menu.Columns = a.buildModelPickerColumnsLocked()
		a.scheduleQuotaRefreshLocked(false)
	}
	choices := a.buildConfigChoicesLocked(configID)
	hasOpts := len(choices) > 0
	if !hasOpts && configID == "thought_level" && len(a.configOpts) > 0 {
		if _, ok := acp.FindConfig(a.configOpts, "thought_level"); !ok {
			a.enqueueToastLocked(ui.ToneInfo, firstNonEmptyStr(a.modelLabel, "Current model")+" does not use configurable thinking levels")
			a.mu.Unlock()
			a.requestRedraw()
			return
		}
	}
	if hasOpts {
		menu.Loading = false
		menu.Items = choices
		menu.SelectCurrent()
	}
	a.closeTransientPanelsLocked()
	a.picker = menu
	a.mu.Unlock()
	a.requestRedraw()

	if hasOpts {
		return
	}

	_, _, err := a.ensureSession(a.ctx)
	a.mu.Lock()
	shouldClose := false
	if a.picker == menu {
		menu.Loading = false
		if err != nil {
			menu.Error = err.Error()
		} else if configID == "thought_level" {
			if _, ok := acp.FindConfig(a.configOpts, "thought_level"); !ok {
				a.enqueueToastLocked(ui.ToneInfo, firstNonEmptyStr(a.modelLabel, "Current model")+" does not use configurable thinking levels")
				a.picker = nil
				a.forceFocus = true
				shouldClose = true
			}
		}
		if !shouldClose && err == nil {
			menu.Items = a.buildConfigChoicesLocked(configID)
			menu.SelectCurrent()
		}
	}
	a.mu.Unlock()
	a.requestRedraw()
	if shouldClose {
		a.focusComposer()
	}
}

func isOrchestratorModel(id, label string) bool {
	return strings.Contains(strings.ToLower(id+" "+label), "orchestrator")
}

func formatOrchestratorLabel(label string) string {
	trimmed := strings.TrimSpace(label)
	if strings.HasPrefix(strings.ToLower(trimmed), "orchestrator (") && strings.HasSuffix(trimmed, ")") {
		tier := strings.TrimSpace(trimmed[len("orchestrator (") : len(trimmed)-1])
		if tier != "" {
			return "Orchestrator · " + tier
		}
	}
	return trimmed
}

func (a *App) buildModelPickerLevelLocked(selectedID string) *PickerLevel {
	selLabel := ""
	if opt, ok := acp.FindConfig(a.configOpts, "model"); ok && selectedID != "" {
		for _, ch := range opt.Options {
			if ch.Value == selectedID {
				selLabel = ch.Name
				break
			}
		}
	}
	if selectedID != "" && isOrchestratorModel(selectedID, selLabel) {
		return &PickerLevel{
			Label:    "Thinking",
			Icon:     ui.IconBrain,
			Value:    "auto",
			Detail:   "managed automatically",
			Steps:    []PickerLevelStep{{ID: "auto", Label: "auto"}},
			Disabled: "Orchestrator manages reasoning effort and routing automatically",
		}
	}
	if opt, ok := acp.FindConfig(a.configOpts, "thought_level"); ok && len(opt.Options) > 0 {
		steps := make([]PickerLevelStep, 0, len(opt.Options))
		for _, ch := range opt.Options {
			if ch.Value == "" {
				continue
			}
			steps = append(steps, PickerLevelStep{
				ID:    ch.Value,
				Label: firstNonEmptyStr(ch.Name, ch.Value),
			})
		}
		if len(steps) > 0 {
			return &PickerLevel{
				Label: "Thinking",
				Icon:  ui.IconBrain,
				Value: firstNonEmptyStr(opt.CurrentValue, a.effortValue, steps[0].ID),
				Steps: steps,
				Keys:  []string{"left", "right"},
			}
		}
	}
	if isOrchestratorModel(a.modelValue, a.modelLabel) {
		return &PickerLevel{
			Label:    "Thinking",
			Icon:     ui.IconBrain,
			Value:    "auto",
			Detail:   "managed automatically",
			Steps:    []PickerLevelStep{{ID: "auto", Label: "auto"}},
			Disabled: "Orchestrator manages reasoning effort and routing automatically",
		}
	}
	return nil
}

func (a *App) buildModelChoicesLocked(opt acp.ConfigOption) []PickerChoice {
	type rankedChoice struct {
		bucket int
		orig   int
		choice PickerChoice
	}
	ranked := make([]rankedChoice, 0, len(opt.Options))
	for i, ch := range opt.Options {
		val := ch.Value
		rawLabel := firstNonEmptyStr(ch.Name, ch.Value)
		label := rawLabel
		desc := strings.TrimSpace(ch.Description)
		lower := strings.ToLower(val + " " + rawLabel)
		isCurrent := val == opt.CurrentValue

		pc := PickerChoice{
			ID:         val,
			Label:      label,
			Detail:     firstNonEmptyStr(desc, val),
			SearchText: joinNonEmptyStr(" ", rawLabel, val, desc),
			Current:    isCurrent,
			Title:      joinNonEmptyStr(" — ", rawLabel+" ("+val+")", desc),
			OnPick: func() {
				a.SetOptionByUser(opt.ID, val)
			},
		}
		if isCurrent {
			pc.Dot = ui.ToneSuccess
		}
		if ctxWin := inferDefaultContextWindow(val, rawLabel); ctxWin > 0 {
			pc.Facts = map[string]any{"ctx": ctxWin}
		}
		if g := matchUsageGroupForModel(a.latestUsage, val, rawLabel); g != nil {
			fiveH, weekly := extractQuotaWindowBuckets(g)
			if fiveH != nil || weekly != nil {
				if pc.Facts == nil {
					pc.Facts = make(map[string]any, 2)
				}
				pc.Facts["q5h"] = quotaFactRich(fiveH)
				pc.Facts["qwk"] = quotaFactRich(weekly)
				if qSummary := formatQuotaGroupSummary(g, time.Now()); qSummary != "" {
					pc.Title = joinNonEmptyStr("\n", pc.Title, "Quota ("+g.Name+"): "+qSummary)
				}
			}
		}

		bucket := 4
		switch {
		case isOrchestratorModel(val, rawLabel):
			bucket = 1
			pc.Group = "orchestrator"
			pc.GroupLabel = "Orchestrator"
			pc.Label = formatOrchestratorLabel(rawLabel)
			pc.Mark = &ui.Face{Text: "OR", Seed: "orchestrator", Icon: ui.IconLayers}
			pc.BadgeChips = []ui.Chip{{Text: "multi-agent", Tone: ui.ToneAccent, Title: "Automatically coordinates planning, reasoning effort, and subagent delegation"}}
			if desc == "" {
				pc.Detail = "Auto-routing & effort · " + val
			} else {
				pc.Detail = desc
			}
			pc.SearchText = joinNonEmptyStr(" ", pc.SearchText, "multi-agent", "auto-routing", "orchestration")
		case strings.Contains(lower, "gemini"):
			bucket = 0
			pc.Group = "google"
			pc.GroupLabel = "Google Gemini"
			pc.Mark = &ui.Face{Text: "G", Seed: "google", Icon: "provider:google"}
			if desc != "" && !strings.EqualFold(desc, val) {
				pc.Detail = desc
			} else if !strings.EqualFold(rawLabel, val) {
				pc.Detail = val
			} else {
				pc.Detail = ""
			}
		case strings.Contains(lower, "claude"):
			bucket = 2
			pc.Group = "anthropic"
			pc.GroupLabel = "Anthropic Claude"
			pc.Mark = &ui.Face{Text: "A", Seed: "anthropic", Icon: "provider:anthropic"}
			if desc != "" {
				pc.Detail = desc
			} else if !strings.EqualFold(rawLabel, val) {
				pc.Detail = val
			} else {
				pc.Detail = ""
			}
		case strings.Contains(lower, "openai") || strings.Contains(lower, "gpt"):
			bucket = 3
			pc.Group = "openai"
			pc.GroupLabel = "OpenAI"
			pc.Mark = &ui.Face{Text: "O", Seed: "openai", Icon: "provider:openai"}
			if desc != "" {
				pc.Detail = desc
			} else if !strings.EqualFold(rawLabel, val) {
				pc.Detail = val
			} else {
				pc.Detail = ""
			}
		default:
			pc.Group = "other"
			pc.GroupLabel = "Other"
			pc.Icon = ui.IconSparkle
		}
		ranked = append(ranked, rankedChoice{bucket: bucket, orig: i, choice: pc})
	}
	slices.SortStableFunc(ranked, func(a, b rankedChoice) int {
		if a.bucket != b.bucket {
			return a.bucket - b.bucket
		}
		return a.orig - b.orig
	})
	out := make([]PickerChoice, len(ranked))
	for i, r := range ranked {
		out[i] = r.choice
	}
	return out
}

func modeChoiceIcon(val string) ui.IconName {
	lower := strings.ToLower(strings.TrimSpace(val))
	switch {
	case strings.Contains(lower, "plan"):
		return ui.IconList
	case strings.Contains(lower, "auto") || strings.Contains(lower, "accept") || strings.Contains(lower, "bypass"):
		return ui.IconBolt
	default:
		return ui.IconShield
	}
}

func (a *App) buildConfigChoicesLocked(configID string) []PickerChoice {
	if opt, ok := acp.FindConfig(a.configOpts, configID); ok && len(opt.Options) > 0 {
		if configID == "model" {
			return a.buildModelChoicesLocked(opt)
		}
		out := make([]PickerChoice, 0, len(opt.Options))
		for _, ch := range opt.Options {
			val := ch.Value
			label := firstNonEmptyStr(ch.Name, ch.Value)
			detail := strings.TrimSpace(ch.Description)
			isCurrent := val == opt.CurrentValue
			pc := PickerChoice{
				ID:      val,
				Label:   label,
				Detail:  detail,
				Current: isCurrent,
				OnPick: func() {
					a.SetOptionByUser(opt.ID, val)
				},
			}
			if isCurrent {
				pc.Dot = ui.ToneSuccess
			}
			switch configID {
			case "mode":
				pc.Group = "modes"
				pc.GroupLabel = "Execution Modes"
				pc.Icon = modeChoiceIcon(val)
				pc.Current = !a.skipPerms && isCurrent
				if pc.Current {
					pc.Dot = ui.ToneSuccess
				} else {
					pc.Dot = ""
				}
				if pc.Detail == "" && !strings.EqualFold(label, val) {
					pc.Detail = val
				}
			case "thought_level":
				pc.Icon = ui.IconBrain
			default:
				if ch.Name != "" && ch.Value != "" && !strings.EqualFold(ch.Name, ch.Value) {
					pc.Badges = []string{ch.Value}
				}
			}
			out = append(out, pc)
		}
		if configID == "mode" {
			out = append(out, a.buildBypassModeChoiceLocked())
		}
		return out
	}

	if configID == "mode" {
		out := make([]PickerChoice, 0, len(a.availableModes)+1)
		for _, md := range a.availableModes {
			val := md.ID
			label := firstNonEmptyStr(md.Name, prettyModeName(val))
			isCurrent := !a.skipPerms && strings.EqualFold(val, a.modeValue)
			detail := strings.TrimSpace(md.Description)
			if detail == "" && !strings.EqualFold(label, val) {
				detail = val
			}
			pc := PickerChoice{
				ID:         val,
				Group:      "modes",
				GroupLabel: "Execution Modes",
				Label:      label,
				Detail:     detail,
				Icon:       modeChoiceIcon(val),
				Current:    isCurrent,
				OnPick: func() {
					a.SetOptionByUser("mode", val)
				},
			}
			if isCurrent {
				pc.Dot = ui.ToneSuccess
			}
			out = append(out, pc)
		}
		if len(out) > 0 || a.client != nil || a.skipPerms {
			out = append(out, a.buildBypassModeChoiceLocked())
			return out
		}
	}
	return nil
}

func (a *App) buildBypassModeChoiceLocked() PickerChoice {
	pc := PickerChoice{
		ID:         bypassPermissionsModeID,
		Group:      "elevated",
		GroupLabel: "Dangerous",
		Label:      "Bypass permissions",
		Detail:     "Auto-approve all tool calls · prompts to restart agy acp",
		Icon:       ui.IconShieldAlert,
		Tone:       ui.ToneError,
		BadgeChips: []ui.Chip{{Text: "dangerous", Tone: ui.ToneError, Title: "Passes --dangerously-skip-permissions on restart and auto-approves ACP requests immediately"}},
		SearchText: "bypass dangerous dangerously-skip-permissions yolo skip auto approve",
		Current:    a.skipPerms,
		OnPick: func() {
			a.SetBypassPermissions(true)
		},
	}
	if a.skipPerms {
		pc.Dot = ui.ToneError
	}
	return pc
}

// OpenResumePicker opens the native `ui.Picker` directly at the `Layer` root
// listing saved conversations from `agy acp` `session/list`.
func (a *App) OpenResumePicker() {
	menu := &PickerMenu{
		Title:        "Resume Conversation",
		Subtitle:     pathutil.DisplayPath(a.cwd, ""),
		Icon:         ui.IconHistory,
		Size:         ui.SizeLG,
		Layout:       ui.LayoutCards,
		Placeholder:  "Search saved conversations…",
		PrimaryLabel: "Resume",
		EmptyText:    "No sessions in this folder (press Tab for all projects)",
		Noun:         "conversations",
		Columns:      []ui.PickerColumn{{ID: "when", Format: ui.FormatTime}},
		Loading:      true,
	}
	a.mu.Lock()
	a.closeTransientPanelsLocked()
	a.picker = menu
	a.mu.Unlock()
	a.requestRedraw()

	cl, err := a.ensureClient(a.ctx)
	if err != nil {
		a.mu.Lock()
		if a.picker == menu {
			menu.Loading = false
			menu.Error = err.Error()
		}
		a.mu.Unlock()
		a.requestRedraw()
		return
	}

	sessions, err := cl.ListSessions(a.ctx, a.cwd)
	a.mu.Lock()
	stateDir := a.stateDir
	a.mu.Unlock()
	var customTitles map[string]string
	if err == nil && stateDir != "" {
		if loaded, loadErr := acp.LoadSessionTitles(stateDir); loadErr == nil {
			customTitles = loaded
		}
	}
	a.mu.Lock()
	if err != nil && acp.IsAuthRequiredError(err) {
		a.recordConnectionErrorLocked(err)
	} else if err == nil {
		a.clearAuthErrorLocked()
	}
	if a.picker == menu {
		menu.Loading = false
		if err != nil {
			menu.Error = err.Error()
		} else {
			curID := a.sessionID
			var localList, otherList []acp.SessionSummary
			for _, s := range sessions {
				if pathutil.SameDir(s.Cwd, a.cwd) {
					localList = append(localList, s)
				} else {
					otherList = append(otherList, s)
				}
			}
			ordered := append(localList, otherList...)
			folderCount := len(localList)
			allCount := len(ordered)
			menu.Tabs = []ui.Tab{
				{ID: "folder", Label: ui.T("Current folder"), Count: &folderCount},
				{ID: "all", Label: ui.T("All projects"), Count: &allCount},
			}
			if folderCount > 0 {
				menu.ActiveTab = "folder"
			} else {
				menu.ActiveTab = "all"
			}
			for _, s := range ordered {
				sid := s.SessionID
				serverTitle := firstLineOnly(strings.TrimSpace(s.Title))
				customTitle := firstLineOnly(strings.TrimSpace(customTitles[sid]))
				title := firstNonEmptyStr(customTitle, serverTitle, sid)
				dispDir := pathutil.DisplayPath(s.Cwd, "")
				ts := shortTimestamp(strings.TrimSpace(s.UpdatedAt))
				inFolder := pathutil.SameDir(s.Cwd, a.cwd)
				tabID := "other"
				var badges []string
				if inFolder {
					tabID = "folder"
					badges = append(badges, "this folder")
				}
				var facts map[string]any
				if ts != "" {
					facts = map[string]any{"when": ts}
				}
				var dot ui.Tone
				if sid == curID {
					dot = ui.ToneSuccess
				}
				var pvLines []string
				pvLines = append(pvLines, "### "+title, "", "- **Session ID**: `"+sid+"`")
				if customTitle != "" && serverTitle != "" && !strings.EqualFold(customTitle, serverTitle) {
					pvLines = append(pvLines, "- **Original Title**: "+serverTitle)
				}
				if dispDir != "" {
					pvLines = append(pvLines, "- **Directory**: `"+dispDir+"`")
				}
				if ts != "" {
					pvLines = append(pvLines, "- **Updated**: `"+ts+"`")
				}
				menu.Items = append(menu.Items, PickerChoice{
					ID:      sid,
					Tab:     tabID,
					Label:   title,
					Detail:  dispDir,
					Dot:     dot,
					Facts:   facts,
					Badges:  badges,
					Current: sid == curID,
					Preview: strings.Join(pvLines, "\n"),
					OnPick: func() {
						if err := a.ensureConnectedAndLoad(a.ctx, sid); err != nil {
							a.pushToast("error", "Failed to load conversation: "+err.Error())
						}
					},
				})
			}
			menu.SelectCurrent()
		}
	}
	a.mu.Unlock()
	a.requestRedraw()
}

// ResetToNewSession clears the transcript, preserves the user's active model,
// thinking effort, and execution mode (re-reading `settings.json` when present),
// and warms up a fresh session asynchronously when an ACP client is already live.
func (a *App) ResetToNewSession() {
	a.mu.Lock()
	cl := a.client
	oldSid := a.sessionID
	wasRunning := a.running
	bangCancel := a.localCmdCancel
	tty := a.tty
	cwdBase := filepath.Base(a.cwd)

	a.drainBlockedRequestsLocked(true)
	a.turns = nil
	a.toolIndex = make(map[string]*TurnItem)
	a.refreshingNotices = nil
	a.usageReports = nil
	clear(a.foldOverrides)
	clear(a.liveTimers)
	a.plan = nil
	a.showPlan = false
	a.picker = nil
	a.showShortcuts = false
	a.completion.Close()
	a.sessionEpoch++
	a.replaying = false
	a.creatingSession = false
	a.sessionID = ""
	a.lastSessionID = ""
	a.sessionName = ""
	a.swarm.Reset()
	a.swarm.SetWorkspaceDir(a.cwd)
	a.subagents.Reset()
	a.usedTokens = 0
	a.contextWindow = 0
	a.queue = nil
	a.pendingImages = nil
	a.localCmdCancel = nil
	clear(a.inFlightPrompts)
	a.bangRunning = false
	a.running = false
	a.forceFocus = true
	a.lastAct = Activity{State: "idle"}

	if a.canPersistSettingsLocked() {
		if prefs, err := acp.LoadUserPreferences(a.opts.HomeDir); err == nil && prefs.Exists {
			if prefs.HasModel {
				a.preferredModel = prefs.BaseModel
				if prefs.Effort != "" {
					a.preferredEffort = prefs.Effort
				}
			}
			if prefs.HasMode {
				a.preferredMode = firstNonEmptyStr(prefs.Mode, "default")
			} else {
				a.preferredMode = "auto"
			}
		}
	}

	if a.preferredModel != "" {
		resolvedModel := resolveConfigChoice(a.configOpts, "model", a.preferredModel)
		if resolvedModel == "" {
			resolvedModel = a.preferredModel
		}
		a.applyOptimisticOptionLocked("model", resolvedModel)
	}
	if a.preferredEffort != "" {
		if tlOpt, ok := acp.FindConfig(a.configOpts, "thought_level"); ok {
			if targetEff := resolveThoughtChoiceWithClamp(tlOpt.Options, a.preferredEffort); targetEff != "" {
				a.applyOptimisticOptionLocked("thought_level", targetEff)
			}
		} else if len(a.configOpts) == 0 {
			a.applyOptimisticOptionLocked("thought_level", a.preferredEffort)
		}
	}
	if a.preferredMode != "" {
		resolvedMode := resolveConfigChoice(a.configOpts, "mode", a.preferredMode)
		if resolvedMode == "" {
			resolvedMode = a.preferredMode
		}
		a.applyOptimisticOptionLocked("mode", resolvedMode)
	}
	a.mu.Unlock()

	if bangCancel != nil {
		bangCancel()
	}
	if wasRunning && cl != nil && oldSid != "" {
		_ = cl.Cancel(oldSid)
	}
	if tty != nil {
		tty.SetTitle("Antigravity · " + cwdBase)
	}
	a.requestRedraw()
	a.focusComposer()

	// Close the previous session cleanly on the ACP server, then pre-warm the
	// replacement session asynchronously when an ACP client is already running.
	if cl != nil {
		go func() {
			if oldSid != "" {
				a.closeSessionBestEffort(cl, oldSid)
			}
			_, _, _ = a.ensureSession(a.ctx)
		}()
	}
}

// SyncAdditionalDirectories updates the live ACP client's tracked
// `additionalDirectories` from `a.opts.AddDirs`. When the session is idle and
// the server advertises both `additionalDirectories` and `resume`, it re-attaches
// the active session via `session/resume` without replaying history so the new
// directories take effect immediately; otherwise it updates client roots cleanly
// for the next session open.
func (a *App) SyncAdditionalDirectories(ctx context.Context) error {
	a.mu.Lock()
	cl := a.client
	sid := a.sessionID
	cwd := a.cwd
	running := a.running
	dirs := slices.Clone(a.opts.AddDirs)
	a.mu.Unlock()

	if cl == nil {
		return nil
	}
	cl.SetAdditionalDirectories(dirs)

	caps := cl.Capabilities()
	if running || sid == "" || !caps.SupportsAdditionalDirectories() || !caps.SupportsResume() {
		return nil
	}

	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()

	a.mu.Lock()
	curClient := a.client
	curSID := a.sessionID
	curRunning := a.running
	a.mu.Unlock()
	if curClient != cl || curSID != sid || curRunning {
		return nil
	}

	st, err := cl.ResumeSession(ctx, sid, cwd)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.applySessionStateLocked(st)
	a.mu.Unlock()
	a.requestRedraw()
	return nil
}

// AddSessionDirectory appends dir to the workspace's additional directories and
// synchronizes it with the active ACP client/session.
func (a *App) AddSessionDirectory(ctx context.Context, dir string) error {
	norm := pathutil.NormalizeACPPath(dir)
	if norm == "" {
		return errors.New("directory path cannot be empty")
	}
	a.mu.Lock()
	already := pathutil.SameDir(a.cwd, norm) || slices.ContainsFunc(a.opts.AddDirs, func(existing string) bool {
		return pathutil.SameDir(existing, norm)
	})
	if !already {
		a.opts.AddDirs = append(a.opts.AddDirs, norm)
	}
	a.mu.Unlock()
	if !already {
		a.files.Invalidate()
	}
	return a.SyncAdditionalDirectories(ctx)
}

// Reconnect tears down any disconnected or error-state ACP client and establishes
// a fresh connection and session immediately.
func (a *App) Reconnect() error {
	a.mu.Lock()
	if a.reconnecting {
		a.mu.Unlock()
		return nil
	}
	a.reconnecting = true
	oldClient := a.client
	oldSID := a.sessionID
	if oldSID != "" {
		a.lastSessionID = oldSID
	}
	a.client = nil
	a.connEpoch++
	a.sessionEpoch++
	clear(a.inFlightPrompts)
	a.running = a.bangRunning
	a.sessionID = ""
	a.connState = "starting"
	a.connErr = ""
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.reconnecting = false
		a.mu.Unlock()
	}()
	a.requestRedraw()

	if oldClient != nil {
		if oldSID != "" {
			a.closeSessionBestEffort(oldClient, oldSID)
		}
		_ = oldClient.Close()
	}

	_, _, err := a.ensureSession(a.ctx)
	if err != nil {
		a.mu.Lock()
		a.recordConnectionErrorLocked(err)
		a.mu.Unlock()
		a.requestRedraw()
		a.pushToast("error", "Reconnect failed: "+truncateSingleLine(err.Error(), 90))
		return err
	}

	a.mu.Lock()
	a.clearAuthErrorLocked()
	a.mu.Unlock()
	a.requestRedraw()
	a.pushToast("success", "Reconnected to Antigravity")
	return nil
}

// AuthenticateWithMethod invokes the ACP `authenticate` RPC for methodID and
// immediately opens/restores a session on success.
func (a *App) AuthenticateWithMethod(methodID string) error {
	methodID = strings.TrimSpace(methodID)
	if methodID == "" {
		return errors.New("authentication method cannot be empty")
	}

	a.mu.Lock()
	if a.authInFlight {
		a.mu.Unlock()
		return nil
	}
	a.authInFlight = true
	a.mu.Unlock()
	a.requestRedraw()
	clearedAuthInFlight := false
	defer func() {
		if clearedAuthInFlight {
			return
		}
		a.mu.Lock()
		a.authInFlight = false
		a.mu.Unlock()
		a.requestRedraw()
	}()

	cl, err := a.ensureClient(a.ctx)
	if err != nil {
		a.pushToast("error", "Sign-in failed: "+truncateSingleLine(err.Error(), 90))
		return err
	}
	if err := cl.Authenticate(a.ctx, methodID); err != nil {
		a.mu.Lock()
		a.authInFlight = false
		clearedAuthInFlight = true
		a.recordConnectionErrorLocked(err)
		a.enqueueToastLocked(ui.ToneWarning, "Authentication failed; run `agy acp --login` in a terminal to sign in.")
		a.mu.Unlock()
		a.requestRedraw()
		return err
	}

	a.mu.Lock()
	a.clearAuthErrorLocked()
	a.mu.Unlock()
	a.requestRedraw()

	if _, _, sessErr := a.ensureSession(a.ctx); sessErr != nil {
		a.mu.Lock()
		a.authInFlight = false
		clearedAuthInFlight = true
		a.recordConnectionErrorLocked(sessErr)
		a.enqueueToastLocked(ui.ToneError, "Signed in, but session start failed: "+truncateSingleLine(sessErr.Error(), 90))
		a.mu.Unlock()
		a.requestRedraw()
		return sessErr
	}
	a.mu.Lock()
	a.authInFlight = false
	clearedAuthInFlight = true
	a.enqueueToastLocked(ui.ToneSuccess, "Signed in to Antigravity")
	a.mu.Unlock()
	a.requestRedraw()
	return nil
}

// LaunchTerminalLogin runs `agy acp --login` to complete interactive OAuth login,
// then reconnects the ACP session automatically on success.
func (a *App) LaunchTerminalLogin() error {
	a.mu.Lock()
	if a.authInFlight {
		a.mu.Unlock()
		return nil
	}
	a.authInFlight = true
	a.enqueueToastLocked(ui.ToneInfo, "Launching Google sign-in via `agy acp --login` (or run it in a terminal if headless)…")
	a.mu.Unlock()
	a.requestRedraw()

	loginCtx, cancel := context.WithTimeout(a.ctx, 2*time.Minute)
	out, err := a.execAgyCLI(loginCtx, false, "acp", "--login")
	cancel()

	a.mu.Lock()
	a.authInFlight = false
	a.mu.Unlock()
	a.requestRedraw()

	if err != nil {
		detail := firstLineOnly(strings.TrimSpace(string(out)))
		if detail == "" {
			detail = err.Error()
		}
		a.pushToast("error", "Login failed: "+truncateSingleLine(detail, 90))
		return err
	}
	return a.Reconnect()
}

// LogoutAccount signs out via the ACP `logout` RPC, closing any active session
// and surfacing auth recovery controls so the user can re-authenticate cleanly.
func (a *App) LogoutAccount() error {
	a.mu.Lock()
	if a.authInFlight {
		a.mu.Unlock()
		return nil
	}
	a.authInFlight = true
	a.mu.Unlock()
	a.requestRedraw()
	clearedAuthInFlight := false
	defer func() {
		if clearedAuthInFlight {
			return
		}
		a.mu.Lock()
		a.authInFlight = false
		a.mu.Unlock()
		a.requestRedraw()
	}()

	cl, err := a.ensureClient(a.ctx)
	if err != nil {
		a.pushToast("error", "Logout failed: "+truncateSingleLine(err.Error(), 90))
		return err
	}
	a.mu.Lock()
	activeSID := a.sessionID
	a.mu.Unlock()
	if activeSID != "" {
		a.closeSessionBestEffort(cl, activeSID)
	}
	if err := cl.Logout(a.ctx); err != nil {
		a.pushToast("error", "Logout failed: "+truncateSingleLine(err.Error(), 90))
		return err
	}

	a.mu.Lock()
	a.sessionEpoch++
	clear(a.inFlightPrompts)
	a.running = a.bangRunning
	a.sessionID = ""
	a.lastSessionID = ""
	a.latestUsage = nil
	a.latestUsageAt = time.Time{}
	a.authInFlight = false
	clearedAuthInFlight = true
	a.authRequired = true
	a.authErr = "Signed out of Antigravity"
	a.connState = "error"
	a.connErr = "Signed out"
	a.mu.Unlock()
	a.requestRedraw()
	a.pushToast("info", "Signed out of Antigravity")
	return nil
}

// OpenAuthPicker displays available ACP `authMethods`, terminal login
// (`agy acp --login`), and logout (when advertised) inside the native picker.
func (a *App) OpenAuthPicker() {
	a.mu.Lock()
	methods := slices.Clone(a.authMethods)
	canLogout := a.canLogout
	a.mu.Unlock()

	var items []PickerChoice
	for _, m := range methods {
		mid := m.ID
		label := firstNonEmptyStr(m.Name, m.ID)
		items = append(items, PickerChoice{
			ID:     mid,
			Label:  label,
			Detail: strings.TrimSpace(m.Description),
			Badges: []string{mid},
			OnPick: func() {
				_ = a.AuthenticateWithMethod(mid)
			},
		})
	}
	items = append(items, PickerChoice{
		ID:     "__terminal_login__",
		Label:  "Interactive login (agy acp --login)",
		Detail: "Run `agy acp --login` to authenticate with Google in browser/terminal",
		OnPick: func() {
			_ = a.LaunchTerminalLogin()
		},
	})
	if canLogout {
		items = append(items, PickerChoice{
			ID:     "__logout__",
			Label:  "Sign out",
			Detail: "Revoke active Antigravity credentials via ACP logout",
			OnPick: func() {
				_ = a.LogoutAccount()
			},
		})
	}

	menu := &PickerMenu{
		Title:       "Antigravity Authentication",
		Subtitle:    "ACP Auth",
		Icon:        ui.IconSparkle,
		Placeholder: "Select authentication action…",
		Noun:        "options",
		Items:       items,
	}
	a.mu.Lock()
	a.closeTransientPanelsLocked()
	a.picker = menu
	a.mu.Unlock()
	a.requestRedraw()
}

func (a *App) onBackendExit(err error) {
	a.mu.Lock()
	epoch := a.connEpoch
	a.mu.Unlock()
	a.onBackendExitForEpoch(epoch, err)
}

func (a *App) onBackendExitForEpoch(epoch uint64, err error) {
	a.mu.Lock()
	if a.connEpoch != epoch {
		a.mu.Unlock()
		return
	}
	a.client = nil
	if a.sessionID != "" {
		a.lastSessionID = a.sessionID
	}
	if !a.exitRequested {
		a.sessionID = ""
	}
	a.drainBlockedRequestsLocked(true)
	if err != nil && !errors.Is(err, acp.ErrClosed) && !errors.Is(err, context.Canceled) && !a.exitRequested {
		a.recordConnectionErrorLocked(err)
		a.enqueueToastLocked(ui.ToneError, "agy acp exited: "+truncateSingleLine(err.Error(), 90))
	} else {
		a.connState = "idle"
		a.connErr = ""
	}
	a.mu.Unlock()
	a.requestRedraw()
}

func resolveConfigChoice(opts []acp.ConfigOption, configID, desired string) string {
	desired = strings.TrimSpace(desired)
	if desired == "" {
		return ""
	}
	cfg, ok := acp.FindConfig(opts, configID)
	if !ok || len(cfg.Options) == 0 {
		return ""
	}
	if matched := matchChoiceValue(cfg.Options, desired); matched != "" {
		return matched
	}
	shortDesired, _ := acp.SplitModelLabel(desired)
	if shortDesired != "" && shortDesired != desired {
		if matched := matchChoiceValue(cfg.Options, shortDesired); matched != "" {
			return matched
		}
	}
	return ""
}

func resolveThoughtChoiceWithClamp(choices []acp.ConfigChoice, desired string) string {
	desired = strings.TrimSpace(desired)
	if desired == "" || len(choices) == 0 {
		return ""
	}
	if matched := matchChoiceValue(choices, desired); matched != "" {
		return matched
	}
	switch strings.ToLower(desired) {
	case "xhigh", "extra", "max":
		if hi := matchChoiceValue(choices, "high"); hi != "" {
			return hi
		}
	}
	return ""
}

func matchChoiceValue(choices []acp.ConfigChoice, desired string) string {
	desired = strings.TrimSpace(desired)
	if desired == "" {
		return ""
	}
	for _, ch := range choices {
		if strings.EqualFold(ch.Value, desired) || strings.EqualFold(ch.Name, desired) {
			return ch.Value
		}
		shortName, _ := acp.SplitModelLabel(ch.Name)
		if shortName != "" && strings.EqualFold(shortName, desired) {
			return ch.Value
		}
	}
	bareDesired := stripThinkingSuffix(desired)
	for _, ch := range choices {
		shortName, _ := acp.SplitModelLabel(ch.Name)
		if bareChoice := stripThinkingSuffix(firstNonEmptyStr(shortName, ch.Name)); bareChoice != "" && strings.EqualFold(bareChoice, bareDesired) {
			return ch.Value
		}
	}
	return ""
}

func stripThinkingSuffix(s string) string {
	s = strings.TrimSpace(s)
	for _, sfx := range []string{" (Thinking)", " (thinking)"} {
		if strings.HasSuffix(s, sfx) {
			return strings.TrimSpace(s[:len(s)-len(sfx)])
		}
	}
	return s
}

func modeExistsInDescriptors(modes []acp.ModeDescriptor, target string) bool {
	return matchModeDescriptor(modes, target) != ""
}

func matchModeDescriptor(modes []acp.ModeDescriptor, desired string) string {
	desired = strings.TrimSpace(desired)
	for _, m := range modes {
		if strings.EqualFold(m.ID, desired) || strings.EqualFold(m.Name, desired) {
			return m.ID
		}
	}
	return ""
}

func isKnownThoughtSuffix(lvl, displayName string) bool {
	if slices.Contains(canonicalThoughtOrder, lvl) {
		return true
	}
	_, parsed := acp.SplitModelLabel(displayName)
	return parsed != "" && strings.EqualFold(parsed, lvl)
}

func orderThoughtChoices(levels []string) []acp.ConfigChoice {
	var out []acp.ConfigChoice
	for _, canonical := range canonicalThoughtOrder {
		if slices.Contains(levels, canonical) {
			out = append(out, acp.ConfigChoice{
				Value: canonical,
				Name:  thoughtDisplayName(canonical),
			})
		}
	}
	for _, lvl := range levels {
		if !slices.Contains(canonicalThoughtOrder, lvl) {
			out = append(out, acp.ConfigChoice{
				Value: lvl,
				Name:  thoughtDisplayName(lvl),
			})
		}
	}
	return out
}

func cloneConfigOptions(opts []acp.ConfigOption) []acp.ConfigOption {
	out := make([]acp.ConfigOption, len(opts))
	for i, o := range opts {
		out[i] = o
		out[i].Options = slices.Clone(o.Options)
	}
	return out
}
