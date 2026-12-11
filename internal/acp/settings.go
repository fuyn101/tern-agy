package acp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var settingsFileMu sync.Mutex

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// UserPreferences holds user defaults synced with `~/.gemini/antigravity-cli/settings.json`.
type UserPreferences struct {
	// Model is the raw `"model"` label in settings.json, e.g. "Gemini 4 Carbon (High)".
	Model string
	// BaseModel is the model label stripped of any trailing thinking-level suffix,
	// e.g. "Gemini 4 Carbon" or "Orchestrator (Neon)".
	BaseModel string
	// Effort is the normalized thinking level ("minimal", "low", "medium", "high", "xhigh", "max"), or "".
	Effort string
	// Mode is the normalized execution mode ("default", "accept-edits", "auto", "plan"),
	// or "" when omitted from settings.json.
	Mode string
	// QueuedMessages controls behavior when submitting while a turn is active:
	// "queue" (default, buffer locally) or "send-immediately" (steer active turn).
	QueuedMessages string
	// ClearEffort forces SaveUserPreferences to omit any `(Level)` suffix on `"model"`
	// even when Model previously carried one (used for models without thinking levels).
	ClearEffort bool

	Exists            bool
	HasModel          bool
	HasMode           bool
	HasQueuedMessages bool
	ModTime           time.Time
}

// NormalizeQueuedMessages maps user/config aliases to "queue" or "send-immediately".
func NormalizeQueuedMessages(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "queue", "queued", "wait":
		return "queue"
	case "send-immediately", "immediate", "immediately", "steer":
		return "send-immediately"
	default:
		return ""
	}
}

// SettingsPath resolves `<homeDir>/.gemini/antigravity-cli/settings.json`,
// falling back to os.UserHomeDir() when homeDir is blank.
func SettingsPath(homeDir string) (string, error) {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		resolved, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve user home directory: %w", err)
		}
		home = strings.TrimSpace(resolved)
	}
	if home == "" {
		return "", errors.New("acp: user home directory is empty")
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), nil
}

// LoadUserPreferences reads `~/.gemini/antigravity-cli/settings.json`.
// When the file does not exist, it returns (UserPreferences{}, nil) with Exists == false.
// When the file contains malformed JSON, it returns an error.
func LoadUserPreferences(homeDir string) (UserPreferences, error) {
	settingsPath, err := SettingsPath(homeDir)
	if err != nil {
		return UserPreferences{}, err
	}

	var prefs UserPreferences
	info, statErr := os.Stat(settingsPath)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return prefs, nil
		}
		return prefs, fmt.Errorf("stat %s: %w", settingsPath, statErr)
	}
	prefs.ModTime = info.ModTime()

	raw, readErr := os.ReadFile(settingsPath)
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			return UserPreferences{}, nil
		}
		return prefs, fmt.Errorf("read %s: %w", settingsPath, readErr)
	}
	prefs.Exists = true

	trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, utf8BOM))
	if len(trimmed) == 0 {
		return prefs, nil
	}

	var doc struct {
		Model          string  `json:"model"`
		Effort         string  `json:"effort"`
		AgentMode      *string `json:"agentMode"`
		Mode           *string `json:"mode"`
		QueuedMessages *string `json:"queuedMessages"`
	}
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return UserPreferences{}, fmt.Errorf("parse %s: %w", settingsPath, err)
	}

	fullModel := strings.TrimSpace(doc.Model)
	baseModel, parsedEffort := SplitModelLabel(fullModel)
	effort := normalizeEffortValue(doc.Effort)
	if effort == "" {
		effort = parsedEffort
	}

	prefs.Model = fullModel
	prefs.BaseModel = baseModel
	prefs.Effort = effort
	prefs.HasModel = baseModel != ""

	// Native `agy` stores `"agentMode": ""` for standard `default` mode and omits
	// `"agentMode"` when unset (defaulting to `"auto"` when available).
	var rawMode *string
	if doc.AgentMode != nil {
		rawMode = doc.AgentMode
	} else if doc.Mode != nil {
		rawMode = doc.Mode
	}
	if rawMode != nil {
		prefs.HasMode = true
		v := strings.ToLower(strings.TrimSpace(*rawMode))
		if v == "" {
			prefs.Mode = "default"
		} else {
			prefs.Mode = v
		}
	}

	if doc.QueuedMessages != nil {
		if qm := NormalizeQueuedMessages(*doc.QueuedMessages); qm != "" {
			prefs.HasQueuedMessages = true
			prefs.QueuedMessages = qm
		}
	}

	return prefs, nil
}

// SaveUserPreferences losslessly updates `"model"` and/or `"agentMode"` in
// `~/.gemini/antigravity-cli/settings.json` using map[string]json.RawMessage
// and an atomic temp-file rename, preserving 100% of unrelated keys (MCP, auth,
// permissions, trustedWorkspaces, gcp, customModelsConfig, etc.).
func SaveUserPreferences(homeDir string, patch UserPreferences) error {
	settingsPath, err := SettingsPath(homeDir)
	if err != nil {
		return err
	}

	settingsFileMu.Lock()
	defer settingsFileMu.Unlock()

	doc := make(map[string]json.RawMessage)
	raw, readErr := os.ReadFile(settingsPath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", settingsPath, readErr)
	}
	if readErr == nil {
		trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, utf8BOM))
		if len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &doc); err != nil {
				// Never clobber a user's malformed settings.json.
				return fmt.Errorf("parse existing %s: %w", settingsPath, err)
			}
		}
	}
	if doc == nil {
		doc = make(map[string]json.RawMessage)
	}

	changed := false

	// 1. Compute desired `"model"` label update (if requested in patch).
	if nextModel, shouldSetModel := resolvePatchedModel(doc["model"], patch); shouldSetModel && nextModel != "" {
		if !rawJSONStringEquals(doc["model"], nextModel) {
			encodedVal, err := marshalStringRaw(nextModel)
			if err != nil {
				return err
			}
			doc["model"] = encodedVal
			changed = true
		}
	}

	// 2. Compute desired `"agentMode"` update (if requested in patch).
	if modeInput := strings.ToLower(strings.TrimSpace(patch.Mode)); modeInput != "" {
		storedMode := modeInput
		if storedMode == "default" {
			storedMode = ""
		}
		_, hadLegacyMode := doc["mode"]
		if hadLegacyMode || !rawJSONStringEquals(doc["agentMode"], storedMode) {
			encodedMode, err := marshalStringRaw(storedMode)
			if err != nil {
				return err
			}
			doc["agentMode"] = encodedMode
			delete(doc, "mode")
			changed = true
		}
	}

	// 3. Compute desired `"queuedMessages"` mode update (if requested in patch).
	if qm := NormalizeQueuedMessages(patch.QueuedMessages); qm != "" {
		if !rawJSONStringEquals(doc["queuedMessages"], qm) {
			encodedVal, err := marshalStringRaw(qm)
			if err != nil {
				return err
			}
			doc["queuedMessages"] = encodedVal
			changed = true
		}
	}

	if !changed {
		return nil
	}

	var outBuf bytes.Buffer
	enc := json.NewEncoder(&outBuf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return fmt.Errorf("marshal %s: %w", settingsPath, err)
	}
	encoded := outBuf.Bytes()

	dir := filepath.Dir(settingsPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create settings dir %s: %w", dir, err)
	}

	tmpFile, err := os.CreateTemp(dir, ".settings-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp settings file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(encoded); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp settings file: %w", err)
	}
	_ = tmpFile.Chmod(0o600)
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp settings file: %w", err)
	}
	if err := os.Rename(tmpPath, settingsPath); err != nil {
		return fmt.Errorf("replace %s: %w", settingsPath, err)
	}
	cleanupTmp = false
	return nil
}

// SplitModelLabel splits a native `agy` model label such as "Gemini 4 Neon (XHigh)"
// into ("Gemini 4 Neon", "xhigh"). Non-effort parentheticals such as
// "Orchestrator (Neon)" are preserved intact as ("Orchestrator (Neon)", "").
func SplitModelLabel(label string) (baseLabel string, effort string) {
	label = strings.TrimSpace(label)
	if label == "" {
		return "", ""
	}
	openIdx := strings.LastIndexByte(label, '(')
	if openIdx > 0 && strings.HasSuffix(label, ")") {
		inside := normalizeEffortValue(label[openIdx+1 : len(label)-1])
		if inside != "" {
			return strings.TrimSpace(label[:openIdx]), inside
		}
	}
	return label, ""
}

// FormatSettingsModel formats a base model display name and thinking level into
// the exact `"Model Name (Level)"` string stored by native `agy` in
// `~/.gemini/antigravity-cli/settings.json` (verified against `agy models`).
func FormatSettingsModel(baseLabel, effort string) string {
	base, _ := SplitModelLabel(baseLabel)
	if base == "" {
		return ""
	}
	rawEffort := strings.TrimSpace(effort)
	if rawEffort == "" {
		return base
	}
	var suffix string
	switch strings.ToLower(rawEffort) {
	case "minimal":
		suffix = "Minimal"
	case "low":
		suffix = "Low"
	case "medium":
		suffix = "Medium"
	case "high":
		suffix = "High"
	case "xhigh", "extra":
		suffix = "XHigh"
	case "max":
		suffix = "Max"
	default:
		lower := strings.ToLower(rawEffort)
		suffix = strings.ToUpper(lower[:1]) + lower[1:]
	}
	return base + " (" + suffix + ")"
}

func resolvePatchedModel(existingRaw json.RawMessage, patch UserPreferences) (string, bool) {
	baseInput := strings.TrimSpace(patch.BaseModel)
	modelInput := strings.TrimSpace(patch.Model)
	effortInput := strings.TrimSpace(patch.Effort)

	switch {
	case baseInput != "":
		eff := effortInput
		if patch.ClearEffort {
			eff = ""
		}
		return FormatSettingsModel(baseInput, eff), true

	case modelInput != "":
		base, parsedEffort := SplitModelLabel(modelInput)
		eff := effortInput
		if patch.ClearEffort {
			eff = ""
		} else if eff == "" {
			eff = parsedEffort
		}
		return FormatSettingsModel(base, eff), true

	case patch.ClearEffort || effortInput != "":
		var curModel string
		if len(existingRaw) > 0 && json.Unmarshal(existingRaw, &curModel) == nil {
			base, _ := SplitModelLabel(curModel)
			if base != "" {
				eff := effortInput
				if patch.ClearEffort {
					eff = ""
				}
				return FormatSettingsModel(base, eff), true
			}
		}
	}
	return "", false
}

func normalizeEffortValue(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "minimal":
		return "minimal"
	case "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "extra":
		return "xhigh"
	case "max":
		return "max"
	default:
		return ""
	}
}

func rawJSONStringEquals(raw json.RawMessage, target string) bool {
	if len(raw) == 0 {
		return false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return false
	}
	return s == target
}

func marshalStringRaw(s string) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n")), nil
}
