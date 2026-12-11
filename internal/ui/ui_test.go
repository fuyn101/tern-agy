package ui_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
	"github.com/XYZ1024-alt/tern-agy/internal/ui"
	"github.com/stencil-hq/tern-sdk/go/tern"
)

// samplePNGBytes encodes a valid WxH solid PNG image in memory.
func samplePNGBytes(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// wireSnapshot marshals a tern.View's regions into WireNode trees so tests can
// inspect exact TSP node IDs, kinds, props, and hierarchy without guessing.
type wireView struct {
	Main  []tern.WireNode
	Dock  []tern.WireNode
	Layer []tern.WireNode
}

func inspectView(t *testing.T, v tern.View) wireView {
	t.Helper()
	return wireView{
		Main:  elementToWireChildren(t, "main", v.Main),
		Dock:  elementToWireChildren(t, "dock", v.Dock),
		Layer: elementToWireChildren(t, "layer", v.Layer),
	}
}

func elementToWireChildren(t *testing.T, region string, el tern.Element) []tern.WireNode {
	t.Helper()
	if el == nil {
		return nil
	}
	var rec tern.Reconciler
	var view tern.View
	switch region {
	case "main":
		view.Main = el
	case "dock":
		view.Dock = el
	case "layer":
		view.Layer = el
	}
	ops, err := rec.Diff(view)
	if err != nil {
		t.Fatalf("Reconciler.Diff(%s): %v", region, err)
	}
	var roots []tern.WireNode
	for _, op := range ops {
		if len(op) >= 5 && op[0] == "add" && op[1] == region {
			raw, err := json.Marshal(op[4])
			if err != nil {
				t.Fatalf("marshal WireNode: %v", err)
			}
			var wn tern.WireNode
			if err := json.Unmarshal(raw, &wn); err != nil {
				t.Fatalf("unmarshal WireNode: %v", err)
			}
			roots = append(roots, wn.C...)
		}
	}
	return roots
}

func findWireNodeByID(nodes []tern.WireNode, id string) *tern.WireNode {
	for i := range nodes {
		if nodes[i].ID == id {
			return &nodes[i]
		}
		if hit := findWireNodeByID(nodes[i].C, id); hit != nil {
			return hit
		}
	}
	return nil
}

func findWireNodesByKind(nodes []tern.WireNode, kind string) []tern.WireNode {
	var out []tern.WireNode
	for _, n := range nodes {
		if n.K == kind {
			out = append(out, n)
		}
		out = append(out, findWireNodesByKind(n.C, kind)...)
	}
	return out
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, desc)
}

// tspHarness drives a real `tern.Session` over in-memory pipes, answering TSP
// `hello`, `blobs`, and frame `ack` messages while recording every SheetMsg,
// Blob upload, and FrameMsg (including `focus` ops) and allowing tests to inject
// native TSP events (`edit`, `send`, `action`, `change`, `activate`) or keys.
type tspHarness struct {
	session *tern.Session

	hostInW  *io.PipeWriter
	appOutR  *io.PipeReader
	done     chan struct{}
	closeErr error

	mu        sync.Mutex
	sfID      string
	openMsgs  []tern.OpenMsg
	sheets    []tern.SheetMsg
	blobs     []string
	frames    []tern.FrameMsg
	focusOps  []string
	liveNodes map[string]bool
}

func newTSPHarness(t *testing.T, ctx context.Context, extraFeatures ...string) *tspHarness {
	t.Helper()
	appInR, hostInW := io.Pipe()
	hostOutR, appOutW := io.Pipe()

	features := []string{
		tern.TermFeatureBlobs,
		tern.TermFeatureDock,
		tern.TermFeatureStyles,
		tern.TermFeatureFont,
		tern.TermFeatureScroll,
	}
	for _, f := range extraFeatures {
		if !slices.Contains(features, f) {
			features = append(features, f)
		}
	}

	h := &tspHarness{
		hostInW:   hostInW,
		appOutR:   hostOutR,
		done:      make(chan struct{}),
		liveNodes: make(map[string]bool),
	}

	go h.readLoop(features)

	t.Setenv("TERN_TSP", "1")
	t.Setenv("TMUX", "")
	t.Setenv("STY", "")
	t.Setenv("ZELLIJ", "")

	sess, err := tern.Connect(ctx, tern.Options{
		App:      "tagy-test",
		Version:  "0.1.0",
		Features: []string{tern.FeatureEdit, tern.FeatureUndo, tern.FeatureSend},
		In:       appInR,
		Out:      appOutW,
		NoPaste:  true,
		NoKitty:  true,
		MakeRaw: func() (func() error, error) {
			return func() error { return nil }, nil
		},
		CancelRead: func() error {
			_ = hostInW.Close()
			return appInR.Close()
		},
	})
	if err != nil {
		_ = hostInW.Close()
		_ = appOutW.Close()
		t.Fatalf("tern.Connect loopback failed: %v", err)
	}
	h.session = sess

	t.Cleanup(func() {
		_ = sess.Close()
		_ = hostInW.Close()
		_ = appOutW.Close()
		<-h.done
	})
	return h
}

func (h *tspHarness) readLoop(features []string) {
	defer close(h.done)
	var buf bytes.Buffer
	tmp := make([]byte, 8192)
	const apcPrefix = "\x1b_tsp;"
	const apcSuffix = "\x1b\\"

	for {
		n, err := h.appOutR.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
			for {
				data := buf.Bytes()
				start := bytes.Index(data, []byte(apcPrefix))
				if start < 0 {
					if len(data) > 16 {
						buf.Next(len(data) - 16)
					}
					break
				}
				if start > 0 {
					buf.Next(start)
					data = buf.Bytes()
				}
				end := bytes.Index(data[len(apcPrefix):], []byte(apcSuffix))
				if end < 0 {
					break
				}
				inner := bytes.Clone(data[len(apcPrefix) : len(apcPrefix)+end])
				buf.Next(len(apcPrefix) + end + len(apcSuffix))
				h.handleTSPMessage(inner, features)
			}
		}
		if err != nil {
			h.closeErr = err
			return
		}
	}
}

func (h *tspHarness) handleTSPMessage(inner []byte, features []string) {
	msg, ok := tern.SplitMessage(inner)
	if !ok {
		return
	}
	switch msg.Verb {
	case tern.VerbQuery:
		var q struct {
			Q   string   `json:"q"`
			IDs []string `json:"ids"`
		}
		if json.Unmarshal(msg.Body, &q) != nil {
			return
		}
		switch q.Q {
		case "hello":
			replyBody, _ := tern.Marshal(map[string]any{
				"r":        "hello",
				"v":        tern.ProtocolVersion,
				"term":     "tern-test",
				"ver":      "0.9.40",
				"kinds":    tern.Kinds,
				"features": features,
				"apc":      tern.DefaultAPC,
				"credits":  8,
				"cols":     120,
				"cell":     tern.Cell{W: 9, H: 18},
				"dark":     true,
			})
			_, _ = h.hostInW.Write(tern.Encode(tern.VerbReply, nil, replyBody, tern.DefaultAPC, "0"))
		case "blobs":
			replyBody, _ := tern.Marshal(map[string]any{
				"r":    "blobs",
				"have": []string{},
			})
			_, _ = h.hostInW.Write(tern.Encode(tern.VerbReply, nil, replyBody, tern.DefaultAPC, "0"))
		}

	case tern.VerbOpen:
		var o tern.OpenMsg
		if json.Unmarshal(msg.Body, &o) == nil {
			h.mu.Lock()
			h.sfID = o.ID
			h.openMsgs = append(h.openMsgs, o)
			h.mu.Unlock()
		}

	case tern.VerbSheet:
		var sm tern.SheetMsg
		if json.Unmarshal(msg.Body, &sm) == nil {
			h.mu.Lock()
			h.sheets = append(h.sheets, sm)
			h.mu.Unlock()
		}

	case tern.VerbBlob:
		raw, err := base64.StdEncoding.DecodeString(string(msg.Body))
		if err == nil {
			h.mu.Lock()
			h.blobs = append(h.blobs, tern.BlobID(raw))
			h.mu.Unlock()
		}

	case tern.VerbFrame:
		var fm tern.FrameMsg
		if json.Unmarshal(msg.Body, &fm) == nil {
			h.mu.Lock()
			h.frames = append(h.frames, fm)
			for _, op := range fm.Ops {
				if len(op) >= 2 && op[0] == "focus" {
					if target, _ := op[1].(string); target != "" {
						h.focusOps = append(h.focusOps, target)
					} else {
						h.focusOps = append(h.focusOps, "")
					}
				}
				if len(op) >= 5 && op[0] == "add" {
					h.indexWireOpLocked(op[4])
				}
				if len(op) >= 2 && op[0] == "del" {
					if delID, _ := op[1].(string); delID != "" {
						delete(h.liveNodes, delID)
						prefix := delID + "."
						for k := range h.liveNodes {
							if strings.HasPrefix(k, prefix) {
								delete(h.liveNodes, k)
							}
						}
					}
				}
			}
			h.mu.Unlock()
			ackBody, _ := tern.Marshal(map[string]any{
				"ev": "ack",
				"sf": fm.SF,
				"s":  fm.S,
			})
			_, _ = h.hostInW.Write(tern.Encode(tern.VerbEvent, nil, ackBody, tern.DefaultAPC, "0"))
		}
	}
}

func (h *tspHarness) sendEvent(payload map[string]any) {
	h.mu.Lock()
	sfID := h.sfID
	h.mu.Unlock()
	if _, hasSF := payload["sf"]; !hasSF && sfID != "" {
		payload["sf"] = sfID
	}
	raw, _ := tern.Marshal(payload)
	_, _ = h.hostInW.Write(tern.Encode(tern.VerbEvent, nil, raw, tern.DefaultAPC, "0"))
}

func (h *tspHarness) sheetCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sheets)
}

func (h *tspHarness) blobIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.blobs)
}

func (h *tspHarness) focusHistory() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.focusOps)
}

func (h *tspHarness) focusCountSince(offset int, target string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	cnt := 0
	for i := offset; i < len(h.focusOps); i++ {
		if h.focusOps[i] == target {
			cnt++
		}
	}
	return cnt
}

func (h *tspHarness) indexWireOpLocked(rawNode any) {
	b, err := json.Marshal(rawNode)
	if err != nil {
		return
	}
	var wn tern.WireNode
	if json.Unmarshal(b, &wn) != nil {
		return
	}
	var walk func(n tern.WireNode)
	walk = func(n tern.WireNode) {
		if n.ID != "" {
			h.liveNodes[n.ID] = true
		}
		for _, c := range n.C {
			walk(c)
		}
	}
	walk(wn)
}

func (h *tspHarness) hasRenderedNode(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.liveNodes[id]
}

// TestComposerUTF16DecorUndoAndHistory verifies UTF-16 surrogate pair indexing,
// native `tern.Edit` synchronization, semantic token decoration (`/cmd`, `!shell`,
// `@file`, `@mention`), multiline caret motion, undo/redo, and prompt history.
func TestComposerUTF16DecorUndoAndHistory(t *testing.T) {
	var c ui.Composer
	// 🚀 occupies 2 UTF-16 units (surrogate pair) + "hi" (2 units) = 4 units.
	c.Insert("🚀hi")
	if got := c.UTF16Len(); got != 4 {
		t.Fatalf("UTF16Len = %d, want 4", got)
	}
	if got := c.CursorUTF16(); got != 4 {
		t.Fatalf("CursorUTF16 = %d, want 4", got)
	}

	// Replace "hi" (UTF-16 range [2, 4)) with "go".
	if !c.ApplyNativeEdit(2, 4, "go", 4, 4) {
		t.Fatal("expected ApplyNativeEdit to succeed")
	}
	if c.String() != "🚀go" {
		t.Fatalf("buffer = %q, want 🚀go", c.String())
	}
	// Stale expectedLen must be rejected cleanly without corrupting buffer.
	if c.ApplyNativeEdit(0, 1, "x", 1, 99) {
		t.Fatal("expected stale ApplyNativeEdit to return false")
	}
	if !c.Undo() || c.String() != "🚀hi" {
		t.Fatalf("after Undo got %q, want 🚀hi", c.String())
	}
	if !c.Redo() || c.String() != "🚀go" {
		t.Fatalf("after Redo got %q, want 🚀go", c.String())
	}

	// Verify UTF-16 semantic decorations for /cmd + @file + @mention with surrogate pairs.
	c.Set("/plan 🚀 @internal/ui/app.go @verifier")
	decors := c.Decor()
	if len(decors) != 3 {
		t.Fatalf("expected 3 decor spans (/plan, @file, @mention), got %+v", decors)
	}
	if decors[0].From != 0 || decors[0].To != 5 || decors[0].S != "accent strong" {
		t.Fatalf("slash decor = %+v, want [0,5) accent strong", decors[0])
	}
	// "/plan " = 6 units, "🚀" = 2 units, " " = 1 unit -> "@internal/ui/app.go" starts at UTF-16 unit 9, length 19 -> [9, 28).
	if decors[1].From != 9 || decors[1].To != 28 || decors[1].S != "path accent" {
		t.Fatalf("file decor = %+v, want [9,28) path accent", decors[1])
	}
	if decors[2].From != 29 || decors[2].To != 38 || decors[2].S != "info strong" {
		t.Fatalf("mention decor = %+v, want [29,38) info strong", decors[2])
	}

	// Verify !shell decoration.
	c.Set("!git status -sb")
	bangDecors := c.Decor()
	if len(bangDecors) != 2 || bangDecors[0].S != "warning strong" || bangDecors[1].S != "code" {
		t.Fatalf("unexpected !shell decors: %+v", bangDecors)
	}

	// Multiline MoveLine & sent prompt history.
	c.Set("line one\nline two")
	if !c.MoveLine(-1) {
		t.Fatal("expected MoveLine(-1) from line 2 to move to line 1")
	}
	if c.MoveLine(-1) {
		t.Fatal("expected MoveLine(-1) at top line to return false for history fallback")
	}

	c.Remember("first prompt")
	c.Remember("second prompt")
	c.Reset()
	if !c.BrowseHistory(-1) || c.String() != "second prompt" {
		t.Fatalf("BrowseHistory(-1) = %q, want second prompt", c.String())
	}
	if !c.BrowseHistory(-1) || c.String() != "first prompt" {
		t.Fatalf("BrowseHistory(-1) #2 = %q, want first prompt", c.String())
	}
	if !c.BrowseHistory(1) || c.String() != "second prompt" {
		t.Fatalf("BrowseHistory(1) = %q, want second prompt", c.String())
	}
}

// TestCompletionLocalCommandsLiveACPAndSkills verifies the native client-side slash
// commands (including `/usage`, `/context`, `/diff`, `/skills`, `/mcp`, `/plugin`,
// `/fork`, `/continue`, `/rename`, `/add-dir`), live ACP command merging, SKILL.md
// YAML frontmatter discovery, and the anchored autocomplete overlay.
func TestCompletionLocalCommandsLiveACPAndSkills(t *testing.T) {
	wantLocal := []string{
		"model", "effort", "mode", "usage", "context",
		"resume", "continue", "fork", "rename", "add-dir",
		"diff", "skills", "swarm board", "mcp", "plugin", "agents",
		"new", "clear", "copy", "paste", "export", "login", "logout", "exit",
	}
	if len(ui.LocalUICommands) != len(wantLocal) {
		t.Fatalf("LocalUICommands count = %d, want %d", len(ui.LocalUICommands), len(wantLocal))
	}
	for i, name := range wantLocal {
		if ui.LocalUICommands[i].Name != name {
			t.Fatalf("LocalUICommands[%d] = %q, want %q", i, ui.LocalUICommands[i].Name, name)
		}
	}

	usageMatches := ui.MatchCommandCompletions("/us", nil)
	if len(usageMatches) == 0 || usageMatches[0].Label != "/usage" || usageMatches[0].Replacement != "/usage" {
		t.Fatalf("expected /us to match /usage (immediate execute replacement), got %+v", usageMatches)
	}
	renameMatches := ui.MatchCommandCompletions("/ren", nil)
	if len(renameMatches) == 0 || renameMatches[0].Label != "/rename" || renameMatches[0].Replacement != "/rename " {
		t.Fatalf("expected /ren to match /rename with trailing space, got %+v", renameMatches)
	}

	ws := t.TempDir()
	home := t.TempDir()

	// Create workspace file, workspace skill, disabled plugin skill, and internal built-in skill.
	if err := os.MkdirAll(filepath.Join(ws, "internal", "acp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "internal", "acp", "client.go"), []byte("package acp\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wsSkillDir := filepath.Join(ws, ".agents", "skills", "ship-it")
	if err := os.MkdirAll(wsSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsSkillDir, "SKILL.md"), []byte("---\nname: ship-it\ndescription: >\n  Automated release verification\n  and deployment checklist.\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	disabledPluginDir := filepath.Join(home, ".gemini", "config", "plugins", "off-plug", "skills", "hidden-skill")
	if err := os.MkdirAll(disabledPluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gemini", "config", "plugins", "off-plug", "plugin.json"), []byte(`{"enabled":false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disabledPluginDir, "SKILL.md"), []byte("---\nname: hidden-skill\ndescription: Should not load\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	internalBuiltinDir := filepath.Join(home, ".gemini", "antigravity", "builtin", "skills", "swarm_monitor")
	if err := os.MkdirAll(internalBuiltinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(internalBuiltinDir, "SKILL.md"), []byte("---\nname: swarm_monitor\ndescription: ONLY for the native-swarm monitor worker.\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	skills := ui.DiscoverLocalSkills(ws, home)
	var skillNames []string
	for _, sk := range skills {
		skillNames = append(skillNames, sk.Name)
	}
	if !slices.Contains(skillNames, "ship-it") {
		t.Fatalf("expected workspace skill ship-it in %v", skillNames)
	}
	if slices.Contains(skillNames, "hidden-skill") || slices.Contains(skillNames, "swarm_monitor") {
		t.Fatalf("disabled/internal skills must be excluded, got %v", skillNames)
	}

	var wf ui.WorkspaceFiles
	ready := make(chan struct{}, 1)
	_ = wf.Match(ws, "@client", func() { ready <- struct{}{} })
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out scanning workspace files")
	}
	files := wf.Match(ws, "@client", nil)
	if len(files) != 1 || files[0].Label != "internal/acp/client.go" {
		t.Fatalf("unexpected file completions: %+v", files)
	}

	// Verify anchored autocomplete overlay in App without stealing composer focus.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			return nil, context.Canceled
		},
	})
	defer app.Shutdown()

	for _, ch := range "/sh" {
		if err := app.HandleKey(tern.Key{Name: string(ch), Text: string(ch)}); err != nil {
			t.Fatal(err)
		}
	}
	if gotFocus := app.FocusSyncForTest(); gotFocus != "dock.wrap.composer.body.input" {
		t.Fatalf("autocomplete popup must not steal editor focus, got %q", gotFocus)
	}
	wv := inspectView(t, app.SnapshotView())
	ov := findWireNodeByID(wv.Layer, "layer.complete")
	if ov == nil || ov.K != tern.KindOverlay {
		t.Fatalf("expected layer.complete overlay in Layer, got %+v", wv.Layer)
	}
	anchor, _ := ov.P["anchor"].(map[string]any)
	if anchor["node"] != "dock.wrap.composer" || anchor["side"] != "above" {
		t.Fatalf("expected overlay anchored above dock.wrap.composer, got %+v", anchor)
	}

	// Tab accepts `/ship-it ` into composer and closes overlay without submitting.
	if err := app.HandleKey(tern.Key{Name: "tab"}); err != nil {
		t.Fatal(err)
	}
	wvAfter := inspectView(t, app.SnapshotView())
	if findWireNodeByID(wvAfter.Layer, "layer.complete") != nil {
		t.Fatal("expected completion overlay to close after Tab")
	}
	ed := findWireNodeByID(wvAfter.Dock, "dock.wrap.composer.body.input")
	if ed == nil || ed.P["text"] != "/ship-it " {
		t.Fatalf("expected composer text '/ship-it ', got %+v", ed)
	}
}

// TestRunTSPImmediateWarmupZeroStylesheetAndLivePreferenceSync verifies:
//  1. RunTSP emits ZERO `sf.Stylesheet` (`VerbSheet`) messages (CSS lives purely in `styles.css`).
//  2. `agy acp` warms up immediately on startup (`Initialize` + `NewSession`) asynchronously
//     while the main composer editor is already focused and editable.
//  3. Live `SessionState` (`Models.AvailableModels`, `Modes.AvailableModes`, `ConfigOptions`)
//     drives dynamic per-model `thought_level` derivation and clamping (`xhigh` -> `high` on
//     3-tier models, hidden on non-thinking models) with lossless `settings.json` persistence
//     and zero `catalog.json` disk bloat.
func TestRunTSPImmediateWarmupZeroStylesheetAndLivePreferenceSync(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()
	settingsFile, err := acp.SettingsPath(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(settingsFile), 0o755); err != nil {
		t.Fatal(err)
	}
	initialSettings := `{
  "model": "Claude Opus 4.6 (Thinking)",
  "agentMode": "plan",
  "customTheme": "nebula",
  "mcpServers": {
    "local": {"command": "node"}
  }
}`
	if err := os.WriteFile(settingsFile, []byte(initialSettings), 0o644); err != nil {
		t.Fatal(err)
	}

	initCalled := make(chan struct{}, 1)
	newSessionEntered := make(chan struct{}, 1)
	releaseNewSession := make(chan struct{})

	var rpcMu sync.Mutex
	var setCalls []string
	curModel := "gemini-3.1-pro"
	curThought := "xhigh"
	curMode := "auto"

	availableModels := []map[string]any{
		{"modelId": "gemini-3.1-pro-low", "name": "Gemini 3.1 Pro (Low)"},
		{"modelId": "gemini-3.1-pro-medium", "name": "Gemini 3.1 Pro (Medium)"},
		{"modelId": "gemini-3.1-pro-high", "name": "Gemini 3.1 Pro (High)"},
		{"modelId": "gemini-3.1-pro-xhigh", "name": "Gemini 3.1 Pro (Extra)"},
		{"modelId": "claude-opus-4-6-low", "name": "Claude Opus 4.6 (Low)"},
		{"modelId": "claude-opus-4-6-medium", "name": "Claude Opus 4.6 (Medium)"},
		{"modelId": "claude-opus-4-6-high", "name": "Claude Opus 4.6 (High)"},
		{"modelId": "agy-orchestrator", "name": "Orchestrator"},
	}
	availableModes := []map[string]any{
		{"id": "auto", "name": "Auto"},
		{"id": "accept-edits", "name": "Accept edits"},
		{"id": "plan", "name": "Plan"},
		{"id": "default", "name": "Default"},
	}

	buildConfigOptions := func(modelID, thought, modeID string) []map[string]any {
		opts := []map[string]any{
			{
				"id":           "model",
				"name":         "Model",
				"category":     "model",
				"type":         "select",
				"currentValue": modelID,
				"options": []map[string]any{
					{"value": "gemini-3.1-pro", "name": "Gemini 3.1 Pro"},
					{"value": "claude-opus-4-6", "name": "Claude Opus 4.6"},
					{"value": "agy-orchestrator", "name": "Orchestrator"},
				},
			},
		}
		switch modelID {
		case "gemini-3.1-pro":
			opts = append(opts, map[string]any{
				"id":           "thought_level",
				"name":         "Thinking Level",
				"category":     "thought_level",
				"type":         "select",
				"currentValue": thought,
				"options": []map[string]any{
					{"value": "low", "name": "Low"},
					{"value": "medium", "name": "Medium"},
					{"value": "high", "name": "High"},
					{"value": "xhigh", "name": "Extra"},
				},
			})
		case "claude-opus-4-6":
			if thought == "xhigh" || thought == "" {
				thought = "high"
			}
			opts = append(opts, map[string]any{
				"id":           "thought_level",
				"name":         "Thinking Level",
				"category":     "thought_level",
				"type":         "select",
				"currentValue": thought,
				"options": []map[string]any{
					{"value": "low", "name": "Low"},
					{"value": "medium", "name": "Medium"},
					{"value": "high", "name": "High"},
				},
			})
		}
		opts = append(opts, map[string]any{
			"id":           "mode",
			"name":         "Mode",
			"category":     "mode",
			"type":         "select",
			"currentValue": modeID,
			"options": []map[string]any{
				{"value": "auto", "name": "Auto"},
				{"value": "accept-edits", "name": "Accept edits"},
				{"value": "plan", "name": "Plan"},
				{"value": "default", "name": "Default"},
			},
		})
		return opts
	}

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			clientInR, serverOutW := io.Pipe()
			serverInR, clientOutW := io.Pipe()

			go func() {
				defer serverOutW.Close()
				rd := bufio.NewReader(serverInR)
				send := func(v any) {
					b, _ := json.Marshal(v)
					_, _ = serverOutW.Write(append(b, '\n'))
				}
				for {
					line, err := rd.ReadBytes('\n')
					if err != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(line, &msg) != nil {
						continue
					}
					method, _ := msg["method"].(string)
					id := msg["id"]
					params, _ := msg["params"].(map[string]any)

					switch method {
					case "initialize":
						select {
						case initCalled <- struct{}{}:
						default:
						}
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]any{
								"protocolVersion":   1,
								"agentInfo":         map[string]any{"name": "Antigravity", "version": "2.1.0"},
								"agentCapabilities": map[string]any{"loadSession": true},
							},
						})

					case "session/new":
						select {
						case newSessionEntered <- struct{}{}:
						default:
						}
						<-releaseNewSession
						rpcMu.Lock()
						opts := buildConfigOptions(curModel, curThought, curMode)
						rpcMu.Unlock()
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]any{
								"sessionId":     "warm-sess-1",
								"models":        map[string]any{"currentModelId": curModel, "availableModels": availableModels},
								"modes":         map[string]any{"currentModeId": curMode, "availableModes": availableModes},
								"configOptions": opts,
							},
						})

					case "session/set_config_option":
						cid, _ := params["configId"].(string)
						val, _ := params["value"].(string)
						rpcMu.Lock()
						setCalls = append(setCalls, cid+"="+val)
						switch cid {
						case "model":
							curModel = val
							if curModel == "claude-opus-4-6" && curThought == "xhigh" {
								curThought = "high"
							}
						case "thought_level":
							curThought = val
						case "mode":
							curMode = val
						}
						opts := buildConfigOptions(curModel, curThought, curMode)
						rpcMu.Unlock()
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"configOptions": opts},
						})
					}
				}
			}()
			return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
		},
	})

	harness := newTSPHarness(t, ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- app.RunTSP(harness.session, nil)
	}()

	// 1. Background warmup starts immediately without waiting for user input!
	select {
	case <-initCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected RunTSP to call Initialize immediately on startup")
	}
	select {
	case <-newSessionEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("expected RunTSP to call NewSession immediately on startup")
	}

	// 2. While `session/new` is still warming up in the background, the initial
	// frame is already rendered, composer editor has focus, and native typing works!
	waitUntil(t, 2*time.Second, "initial composer focus during warmup", func() bool {
		return harness.focusCountSince(0, "dock.wrap.composer.body.input") > 0
	})
	harness.sendEvent(map[string]any{
		"ev":     "edit",
		"id":     "dock.wrap.composer.body.input",
		"from":   0,
		"to":     0,
		"text":   "draft while warming",
		"cursor": 19,
		"len":    0,
	})
	waitUntil(t, 2*time.Second, "composer text update while session warms up", func() bool {
		wv := inspectView(t, app.SnapshotView())
		ed := findWireNodeByID(wv.Dock, "dock.wrap.composer.body.input")
		return ed != nil && ed.P["text"] == "draft while warming"
	})

	// Verify 1:1 omp ground-truth node kinds:
	// - `omp.composer.send` MUST be `kbd` (never `button`, which caused overlapping circle + keycap pill!)
	// - `omp.welcome` MUST include `omp.welcome.mark` and never use transient 9s fade-out `omp.welcome.tip`!
	wvInitial := inspectView(t, app.SnapshotView())
	sendNode := findWireNodeByID(wvInitial.Dock, "dock.wrap.composer.bar.send")
	if sendNode == nil || sendNode.K != tern.KindKbd || sendNode.P["role"] != "omp.composer.send" {
		t.Fatalf("omp.composer.send must be KindKbd (matching real omp), got %+v", sendNode)
	}
	if markNode := findWireNodeByID(wvInitial.Main, "main.welcome.lockup.mark"); markNode == nil || markNode.P["role"] != "omp.welcome.mark" {
		t.Fatalf("expected main.welcome.lockup.mark with role omp.welcome.mark, got %+v", markNode)
	}
	if findWireNodeByID(wvInitial.Main, "main.welcome.tip") != nil {
		t.Fatal("welcome card must not use omp.welcome.tip (fades to opacity:0 after 9s)")
	}

	// Release `session/new` and verify preferences from `settings.json` synced to ACP.
	close(releaseNewSession)
	waitUntil(t, 2*time.Second, "warm-sess-1 ready", func() bool {
		return app.SessionID() == "warm-sess-1"
	})

	// Zero embedded stylesheets may ever be sent over TSP!
	if gotSheets := harness.sheetCount(); gotSheets != 0 {
		t.Fatalf("expected 0 sf.Stylesheet messages, got %d", gotSheets)
	}

	rpcMu.Lock()
	gotInitialSets := slices.Clone(setCalls)
	rpcMu.Unlock()
	if !slices.Contains(gotInitialSets, "model=claude-opus-4-6") || !slices.Contains(gotInitialSets, "mode=plan") {
		t.Fatalf("expected startup warmup to sync model & mode from settings.json, got %v", gotInitialSets)
	}

	// 3. Switch to Gemini 3.1 Pro with Extra (`xhigh`), then back to Claude Opus 4.6
	// (3-tier) and verify automatic clamping to `high`, then to `Orchestrator` (no effort).
	app.SetOptionByUser("model", "gemini-3.1-pro")
	app.SetOptionByUser("thought_level", "xhigh")
	waitUntil(t, 2*time.Second, "xhigh effort applied", func() bool {
		wv := inspectView(t, app.SnapshotView())
		eff := findWireNodeByID(wv.Dock, "dock.wrap.composer.bar.model.effort")
		return eff != nil && eff.P["level"] == "xhigh"
	})

	app.SetOptionByUser("model", "claude-opus-4-6")
	waitUntil(t, 2*time.Second, "clamped high effort on 3-tier model", func() bool {
		wv := inspectView(t, app.SnapshotView())
		eff := findWireNodeByID(wv.Dock, "dock.wrap.composer.bar.model.effort")
		plain := tern.Plain(app.SnapshotView(), 120)
		return strings.Contains(plain, "Opus 4.6") && eff != nil && eff.P["level"] == "high"
	})

	app.SetOptionByUser("model", "Orchestrator")
	waitUntil(t, 2*time.Second, "effort chip hidden on non-thinking Orchestrator model", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return findWireNodeByID(wv.Dock, "dock.wrap.composer.bar.model.effort") == nil
	})

	// Shift+Tab cycles real available modes ("plan" -> "default") and losslessly updates settings.json.
	app.CycleMode()
	waitUntil(t, 2*time.Second, "mode cycled to Default and persisted", func() bool {
		prefs, err := acp.LoadUserPreferences(home)
		return err == nil && prefs.Mode == "default" && prefs.BaseModel == "Orchestrator" && prefs.Effort == ""
	})

	// Verify unknown fields in settings.json were preserved untouched and no catalog.json exists.
	rawSaved, err := os.ReadFile(settingsFile)
	if err != nil {
		t.Fatal(err)
	}
	var savedMap map[string]any
	if err := json.Unmarshal(rawSaved, &savedMap); err != nil {
		t.Fatal(err)
	}
	if savedMap["customTheme"] != "nebula" || savedMap["mcpServers"] == nil {
		t.Fatalf("expected lossless settings.json write preserving customTheme & mcpServers, got %s", string(rawSaved))
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini", "antigravity-cli", "catalog.json")); !os.IsNotExist(err) {
		t.Fatal("private catalog.json must never be written")
	}

	app.SubmitPrompt("/exit")
	select {
	case runErr := <-runDone:
		if runErr != nil {
			t.Fatalf("RunTSP returned unexpected error: %v", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunTSP to exit on /exit")
	}
}

// TestStrictEightLocalCommandsAndFullACPPassthrough ensures non-local slash
// commands (`/plan`, `/compact`, `/swarm`, `/teamwork`, `/grill-me`, `/boost`,
// `/goal`, `/usage`, `/context`, `/config`, `/skills`, `/agents`, `/artifact`, etc.)
// pass 100% straight through to `agy acp` as prompts, while `?` toggles a concise
// non-modal hint card without stealing composer focus.
func TestStrictEightLocalCommandsAndFullACPPassthrough(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()

	var mu sync.Mutex
	var receivedPrompts []string
	var newSessionCount int

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			clientInR, serverOutW := io.Pipe()
			serverInR, clientOutW := io.Pipe()

			go func() {
				defer serverOutW.Close()
				rd := bufio.NewReader(serverInR)
				send := func(v any) {
					b, _ := json.Marshal(v)
					_, _ = serverOutW.Write(append(b, '\n'))
				}
				for {
					line, err := rd.ReadBytes('\n')
					if err != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(line, &msg) != nil {
						continue
					}
					method, _ := msg["method"].(string)
					id := msg["id"]
					params, _ := msg["params"].(map[string]any)
					switch method {
					case "initialize":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "Antigravity", "version": "2.1.0"}},
						})
					case "session/new":
						mu.Lock()
						newSessionCount++
						sid := "sess-" + string(rune('0'+newSessionCount))
						mu.Unlock()
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": sid},
						})
					case "session/prompt":
						blocks, _ := params["prompt"].([]any)
						last, _ := blocks[len(blocks)-1].(map[string]any)
						txt, _ := last["text"].(string)
						mu.Lock()
						receivedPrompts = append(receivedPrompts, txt)
						mu.Unlock()
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": params["sessionId"],
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "ack:" + txt},
								},
							},
						})
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					}
				}
			}()
			return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
		},
	})
	defer app.Shutdown()

	passthroughCommands := []string{
		"/plan refactor ui",
		"/compact",
		"/swarm fix tests",
		"/teamwork build v2",
		"/grill-me api design",
		"/boost optimize",
		"/goal zero warnings",
		"/learn keep styles clean",
		"/browser check release notes",
		"/schedule 10m check build",
		"/config",
		"/artifact",
	}

	for i, cmd := range passthroughCommands {
		app.SubmitPrompt(cmd)
		wantLen := i + 1
		waitUntil(t, 2*time.Second, "passthrough of "+cmd, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(receivedPrompts) == wantLen && receivedPrompts[wantLen-1] == cmd
		})
	}

	// Verify `?` when composer is empty shows non-modal shortcuts hint in Dock without stealing focus.
	if err := app.HandleKey(tern.Key{Name: "?", Text: "?"}); err != nil {
		t.Fatal(err)
	}
	if app.FocusSyncForTest() != "dock.wrap.composer.body.input" {
		t.Fatalf("`?` shortcuts hint must not steal composer focus, got %q", app.FocusSyncForTest())
	}
	wv := inspectView(t, app.SnapshotView())
	if findWireNodeByID(wv.Dock, "dock.wrap.shortcuts_hint") == nil {
		t.Fatal("expected dock.wrap.shortcuts_hint card when `?` pressed on empty composer")
	}
	// Typing dismisses shortcuts hint and inserts directly into composer.
	if err := app.HandleKey(tern.Key{Name: "h", Text: "h"}); err != nil {
		t.Fatal(err)
	}
	wvTyped := inspectView(t, app.SnapshotView())
	if findWireNodeByID(wvTyped.Dock, "dock.wrap.shortcuts_hint") != nil {
		t.Fatal("expected shortcuts hint to auto-dismiss when user starts typing")
	}

	// `/clear` is intercepted locally (never sent as a prompt) and resets transcript cleanly.
	app.SubmitPrompt("/clear")
	waitUntil(t, 2*time.Second, "transcript cleared on /clear", func() bool {
		wvClear := inspectView(t, app.SnapshotView())
		return findWireNodeByID(wvClear.Main, "main.welcome") != nil
	})
	mu.Lock()
	if slices.Contains(receivedPrompts, "/clear") {
		t.Fatal("/clear must be handled locally, not sent to session/prompt")
	}
	mu.Unlock()
}

// TestLayerRootPickerAndStrictFocusReturn verifies that `/model`, `/effort`,
// `/mode`, and `/resume` mount native `ui.Picker` directly at the `Layer` root
// (never wrapped in `ui.Overlay`), filter items cleanly, and immediately emit
// `sf.Focus("dock.wrap.composer.body.input")` when closed or confirmed.
func TestLayerRootPickerAndStrictFocusReturn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()
	loadedSessionCh := make(chan string, 2)

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			clientInR, serverOutW := io.Pipe()
			serverInR, clientOutW := io.Pipe()

			go func() {
				defer serverOutW.Close()
				rd := bufio.NewReader(serverInR)
				send := func(v any) {
					b, _ := json.Marshal(v)
					_, _ = serverOutW.Write(append(b, '\n'))
				}
				for {
					line, err := rd.ReadBytes('\n')
					if err != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(line, &msg) != nil {
						continue
					}
					method, _ := msg["method"].(string)
					id := msg["id"]
					params, _ := msg["params"].(map[string]any)
					switch method {
					case "initialize":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]any{
								"protocolVersion":   1,
								"agentInfo":         map[string]any{"name": "Antigravity", "version": "2.1.0"},
								"agentCapabilities": map[string]any{"loadSession": true},
							},
						})
					case "session/new", "session/load":
						sid := "sess-init"
						if method == "session/load" {
							sid, _ = params["sessionId"].(string)
							loadedSessionCh <- sid
						}
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]any{
								"sessionId": sid,
								"configOptions": []map[string]any{
									{
										"id":           "model",
										"name":         "Model",
										"category":     "model",
										"type":         "select",
										"currentValue": "gemini-3.1-pro",
										"options": []map[string]any{
											{"value": "gemini-3.1-pro", "name": "Gemini 3.1 Pro"},
											{"value": "claude-sonnet-4-6", "name": "Claude Sonnet 4.6"},
										},
									},
									{
										"id":           "thought_level",
										"name":         "Thinking Level",
										"category":     "thought_level",
										"type":         "select",
										"currentValue": "high",
										"options": []map[string]any{
											{"value": "low", "name": "Low"},
											{"value": "high", "name": "High"},
										},
									},
									{
										"id":           "mode",
										"name":         "Mode",
										"category":     "mode",
										"type":         "select",
										"currentValue": "auto",
										"options": []map[string]any{
											{"value": "auto", "name": "Auto"},
											{"value": "plan", "name": "Plan"},
										},
									},
								},
							},
						})
					case "session/list":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]any{
								"sessions": []map[string]any{
									{"sessionId": "saved-alpha", "title": "Alpha Refactor", "cwd": ws, "updatedAt": "2026-12-07T08:00:00Z"},
									{"sessionId": "saved-beta", "title": "Beta Bugfix", "cwd": ws, "updatedAt": "2026-12-06T08:00:00Z"},
								},
							},
						})
					case "session/set_config_option":
						val, _ := params["value"].(string)
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]any{
								"configOptions": []map[string]any{
									{
										"id":           "model",
										"name":         "Model",
										"category":     "model",
										"type":         "select",
										"currentValue": val,
										"options": []map[string]any{
											{"value": "gemini-3.1-pro", "name": "Gemini 3.1 Pro"},
											{"value": "claude-sonnet-4-6", "name": "Claude Sonnet 4.6"},
										},
									},
								},
							},
						})
					}
				}
			}()
			return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
		},
	})

	harness := newTSPHarness(t, ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- app.RunTSP(harness.session, nil)
	}()
	defer func() {
		app.SubmitPrompt("/exit")
		<-runDone
	}()

	waitUntil(t, 2*time.Second, "initial session warmup", func() bool {
		return app.SessionID() == "sess-init"
	})

	// 1. Open `/model` picker and verify it is mounted directly at Layer root (NOT wrapped in ui.Overlay).
	app.SubmitPrompt("/model")
	waitUntil(t, 2*time.Second, "layer.picker open for /model", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return len(wv.Layer) > 0 && wv.Layer[0].ID == "layer.picker" && wv.Layer[0].K == tern.KindPicker
	})
	wvModel := inspectView(t, app.SnapshotView())
	if len(findWireNodesByKind(wvModel.Layer, tern.KindOverlay)) != 0 {
		t.Fatalf("ui.Picker must never be wrapped inside ui.Overlay, got Layer: %+v", wvModel.Layer)
	}
	if app.FocusSyncForTest() != "layer.picker" {
		t.Fatalf("expected focus on layer.picker, got %q", app.FocusSyncForTest())
	}

	// Type filter query "sonnet" via keys: must filter Picker and never leak into composer.
	for _, r := range "sonnet" {
		if err := app.HandleKey(tern.Key{Name: string(r), Text: string(r)}); err != nil {
			t.Fatal(err)
		}
	}
	wvFiltered := inspectView(t, app.SnapshotView())
	ed := findWireNodeByID(wvFiltered.Dock, "dock.wrap.composer.body.input")
	if ed == nil || (ed.P["text"] != nil && ed.P["text"] != "") {
		t.Fatalf("picker typing leaked into composer editor: %+v", ed)
	}

	// Confirm with Enter -> Picker closes and TSP focus immediately returns to composer editor!
	focusIdxBeforeClose := len(harness.focusHistory())
	if err := app.HandleKey(tern.Key{Name: "enter"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "focus returned to composer after /model pick", func() bool {
		return app.FocusSyncForTest() == "dock.wrap.composer.body.input" &&
			harness.focusCountSince(focusIdxBeforeClose, "dock.wrap.composer.body.input") > 0
	})

	// 2. Open `/resume` picker, then test native `activate` event to load "saved-beta" and return focus.
	app.SubmitPrompt("/resume")
	waitUntil(t, 2*time.Second, "resume picker populated and rendered", func() bool {
		wv := inspectView(t, app.SnapshotView())
		pk := findWireNodeByID(wv.Layer, "layer.picker")
		if pk == nil || !harness.hasRenderedNode("layer.picker") {
			return false
		}
		items, _ := pk.P["items"].([]any)
		return len(items) == 2
	})
	focusIdxBeforeResume := len(harness.focusHistory())
	harness.sendEvent(map[string]any{
		"ev":   "activate",
		"id":   "layer.picker",
		"item": "saved-beta",
	})
	select {
	case loaded := <-loadedSessionCh:
		if loaded != "saved-beta" {
			t.Fatalf("loaded session = %q, want saved-beta", loaded)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session/load saved-beta")
	}
	waitUntil(t, 2*time.Second, "focus returned to composer after /resume activate", func() bool {
		return app.FocusSyncForTest() == "dock.wrap.composer.body.input" &&
			harness.focusCountSince(focusIdxBeforeResume, "dock.wrap.composer.body.input") > 0
	})
}

// TestNativeTranscriptStreamComponentsAndInPlaceToolAsk verifies native stream
// components (`ui.Trace`, `ui.Tool` + `ui.Diff`, `ui.Agent`, `ui.Checklist`) and
// in-place `ToolAsk` permission handling (`Status: "ask"`, zero duplicate Dock
// permission bar, card `action` + keyboard `y`/`a`/`n`, and immediate focus return).
func TestNativeTranscriptStreamComponentsAndInPlaceToolAsk(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()
	targetFile := filepath.Join(ws, "hello.go")
	if err := os.WriteFile(targetFile, []byte("package main\n\nfunc main() {\n\tprintln(\"old\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	permOutcomeCh := make(chan map[string]any, 2)
	releaseTurn := make(chan struct{})

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			clientInR, serverOutW := io.Pipe()
			serverInR, clientOutW := io.Pipe()

			go func() {
				defer serverOutW.Close()
				rd := bufio.NewReader(serverInR)
				send := func(v any) {
					b, _ := json.Marshal(v)
					_, _ = serverOutW.Write(append(b, '\n'))
				}
				for {
					line, err := rd.ReadBytes('\n')
					if err != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(line, &msg) != nil {
						continue
					}
					method, _ := msg["method"].(string)
					id := msg["id"]
					if method == "" && id != nil {
						res, _ := msg["result"].(map[string]any)
						permOutcomeCh <- res
						continue
					}
					switch method {
					case "initialize":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "Antigravity", "version": "2.1.0"}},
						})
					case "session/new":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": "stream-sess"},
						})
					case "session/prompt":
						go func(reqID any) {
							emitUpdate := func(upd map[string]any) {
								send(map[string]any{
									"jsonrpc": "2.0",
									"method":  "session/update",
									"params": map[string]any{
										"sessionId": "stream-sess",
										"update":    upd,
									},
								})
							}

							// 1. Live plan update -> native `ui.Checklist`.
							emitUpdate(map[string]any{
								"sessionUpdate": "plan",
								"entries": []map[string]any{
									{"content": "Inspect workspace", "status": "completed"},
									{"content": "Patch hello.go", "status": "in_progress"},
								},
							})

							// 2. Consecutive thought + read-only tool -> grouped `ui.Trace` (`TraceSummary`).
							emitUpdate(map[string]any{
								"sessionUpdate": "agent_thought_chunk",
								"content":       map[string]any{"type": "text", "text": "Checking hello.go before patching."},
							})
							emitUpdate(map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "tc_read",
								"name":          "read_file",
								"kind":          "read",
								"status":        "completed",
								"rawInput":      map[string]any{"Path": targetFile},
							})

							// 3. Subagent call (`swarm` add) -> native `ui.Agent`.
							emitUpdate(map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "tc_swarm",
								"name":          "swarm",
								"status":        "completed",
								"rawInput": map[string]any{
									"action":    "add",
									"name":      "verifier",
									"model":     "Claude Sonnet 4.6",
									"workspace": "inherit",
									"brief":     "Verify clean native UI build",
								},
							})

							// 4. Edit tool with unified/structured diff -> native `ui.Tool` + `ui.Diff`.
							emitUpdate(map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "tc_edit",
								"name":          "edit_file",
								"kind":          "edit",
								"status":        "completed",
								"locations":     []map[string]any{{"path": targetFile, "line": 4}},
								"content": []map[string]any{
									{
										"type":    "diff",
										"path":    targetFile,
										"oldText": "\tprintln(\"old\")",
										"newText": "\tprintln(\"new\")",
									},
								},
							})

							// 5. Permission request #1 -> in-place `ToolAsk` approved via native `"always"` action.
							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      "perm-1",
								"method":  "session/request_permission",
								"params": map[string]any{
									"sessionId": "stream-sess",
									"toolCall": map[string]any{
										"sessionUpdate": "tool_call",
										"toolCallId":    "tc_cmd_1",
										"name":          "run_command",
										"kind":          "execute",
										"status":        "pending",
										"title":         "go test ./...",
										"rawInput":      map[string]any{"CommandLine": "go test ./..."},
									},
									"options": []map[string]any{
										{"optionId": "opt_once", "name": "Allow", "kind": "allow_once"},
										{"optionId": "opt_always", "name": "Always Allow", "kind": "allow_always"},
										{"optionId": "opt_deny", "name": "Deny", "kind": "reject_once"},
									},
								},
							})
							<-permOutcomeCh
							emitUpdate(map[string]any{
								"sessionUpdate": "tool_call_update",
								"toolCallId":    "tc_cmd_1",
								"status":        "completed",
								"rawOutput":     "PASS\n",
							})

							// 6. Permission request #2 -> approved via keyboard `'y'`.
							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      "perm-2",
								"method":  "session/request_permission",
								"params": map[string]any{
									"sessionId": "stream-sess",
									"toolCall": map[string]any{
										"sessionUpdate": "tool_call",
										"toolCallId":    "tc_cmd_2",
										"name":          "run_command",
										"kind":          "execute",
										"status":        "pending",
										"title":         "go vet ./...",
										"rawInput":      map[string]any{"CommandLine": "go vet ./..."},
									},
									"options": []map[string]any{
										{"optionId": "opt_once", "name": "Allow", "kind": "allow_once"},
										{"optionId": "opt_deny", "name": "Deny", "kind": "reject_once"},
									},
								},
							})
							<-permOutcomeCh
							emitUpdate(map[string]any{
								"sessionUpdate": "tool_call_update",
								"toolCallId":    "tc_cmd_2",
								"status":        "completed",
							})

							// Pause while all tools are settled so inline post-tool Thinking… indicator renders.
							<-releaseTurn

							emitUpdate(map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "All checks green."},
							})
							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      reqID,
								"result": map[string]any{
									"stopReason": "end_turn",
									"usage":      map[string]any{"inputTokens": 1200, "outputTokens": 300, "totalTokens": 1500},
								},
							})
						}(id)
					}
				}
			}()
			return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
		},
	})

	harness := newTSPHarness(t, ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- app.RunTSP(harness.session, nil)
	}()
	defer func() {
		app.SubmitPrompt("/exit")
		<-runDone
	}()

	waitUntil(t, 2*time.Second, "session ready", func() bool {
		return app.SessionID() == "stream-sess"
	})

	app.SubmitPrompt("run verification pipeline")

	// Wait for permission #1 (`tc_cmd_1`) to enter `status: "ask"` on the transcript `ui.Tool`.
	var askToolID string
	waitUntil(t, 2*time.Second, "in-place ToolAsk on tc_cmd_1 rendered", func() bool {
		wv := inspectView(t, app.SnapshotView())
		for _, tl := range findWireNodesByKind(wv.Main, tern.KindTool) {
			if tl.P["status"] == "ask" && tl.P["ask"] != nil && harness.hasRenderedNode(tl.ID) {
				askToolID = tl.ID
				return true
			}
		}
		return false
	})

	wvPerm := inspectView(t, app.SnapshotView())
	// Verify native stream components in Main & Dock:
	if len(findWireNodesByKind(wvPerm.Main, tern.KindTrace)) == 0 {
		t.Fatal("expected native ui.Trace for thought + exploration steps")
	}
	if len(findWireNodesByKind(wvPerm.Main, tern.KindAgent)) == 0 {
		t.Fatal("expected native ui.Agent for swarm/subagent tool call")
	}
	if len(findWireNodesByKind(wvPerm.Main, tern.KindDiff)) == 0 {
		t.Fatal("expected native ui.Diff inside edit_file ui.Tool")
	}
	if len(findWireNodesByKind(wvPerm.Dock, tern.KindChecklist)) == 0 {
		t.Fatal("expected native ui.Checklist in Dock for live UpdatePlan")
	}
	// Verify NO duplicate permission card/bar exists anywhere in Dock or Layer!
	if wvPerm.Layer != nil {
		t.Fatalf("expected nil Layer during in-place ToolAsk, got %+v", wvPerm.Layer)
	}
	for _, child := range wvPerm.Dock[0].C {
		tail := wireKeyOrTail(child)
		if tail != "activity" && tail != "plan_row" && tail != "composer" {
			t.Fatalf("unexpected duplicate Dock node during ToolAsk: id=%s kind=%s", child.ID, child.K)
		}
	}
	// Verify running composer stop control is KindText (`omp.composer.stop`), matching real `omp`!
	stopNode := findWireNodeByID(wvPerm.Dock, "dock.wrap.composer.bar.stop")
	if stopNode == nil || stopNode.K != tern.KindText || stopNode.P["role"] != "omp.composer.stop" || stopNode.P["tone"] != "error" {
		t.Fatalf("omp.composer.stop must be KindText with tone=error (matching real omp), got %+v", stopNode)
	}

	// Approve permission #1 via native `ToolAsk` `"always"` action event and verify focus return.
	focusIdx1 := len(harness.focusHistory())
	harness.sendEvent(map[string]any{
		"ev":  "action",
		"id":  askToolID,
		"act": "always",
	})
	waitUntil(t, 2*time.Second, "focus returned after ToolAsk action", func() bool {
		return harness.focusCountSince(focusIdx1, "dock.wrap.composer.body.input") > 0
	})

	// Wait for permission #2 (`tc_cmd_2`) and approve via keyboard `'y'`.
	waitUntil(t, 2*time.Second, "in-place ToolAsk on tc_cmd_2", func() bool {
		wv := inspectView(t, app.SnapshotView())
		for _, tl := range findWireNodesByKind(wv.Main, tern.KindTool) {
			if strings.HasSuffix(tl.ID, "tc_tc_cmd_2") && tl.P["status"] == "ask" {
				return true
			}
		}
		return false
	})
	focusIdx2 := len(harness.focusHistory())
	if err := app.HandleKey(tern.Key{Name: "y", Text: "y"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "focus returned after keyboard 'y' approval", func() bool {
		return harness.focusCountSince(focusIdx2, "dock.wrap.composer.body.input") > 0
	})

	// While waiting for the post-tool assistant reply, verify inline followup working row appears,
	// and verify `Ctrl+O` toggles trace expansion cleanly.
	waitUntil(t, 2*time.Second, "post-tool inline working indicator", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return len(wv.Main) > 0 && findWireNodeByID(wv.Main, wv.Main[len(wv.Main)-1].ID+".inline_working") != nil
	})
	if err := app.HandleKey(tern.Key{Name: "o", Ctrl: true}); err != nil {
		t.Fatal(err)
	}
	wvExpanded := inspectView(t, app.SnapshotView())
	traces := findWireNodesByKind(wvExpanded.Main, tern.KindTrace)
	if len(traces) == 0 || traces[0].P["open"] != true {
		t.Fatalf("expected Ctrl+O to expand ui.Trace, got %+v", traces)
	}

	close(releaseTurn)
	waitUntil(t, 2*time.Second, "final assistant message", func() bool {
		return strings.Contains(tern.Plain(app.SnapshotView(), 100), "All checks green.")
	})
}

// wireKeyOrTail extracts the trailing segment after the last '.' of a WireNode ID.
func wireKeyOrTail(w tern.WireNode) string {
	if idx := strings.LastIndexByte(w.ID, '.'); idx >= 0 {
		return w.ID[idx+1:]
	}
	return w.ID
}

// TestUnwrappedDockQuestionsElicitationAndFocusReturn verifies that structured
// interviews (`elicitation/create` / `ask_question`) mount native `ui.Questions`
// directly in `Dock` (`dock.wrap.questions`, NOT wrapped in `ui.Card`), support
// `<id>.other` custom inputs, split long headlines cleanly, record Q&A summary pairs,
// handle plain-text elicitations (`dock.wrap.elic_prompt.ans`), and immediately
// restore focus to `dock.wrap.composer.body.input` on finish or cancel.
func TestUnwrappedDockQuestionsElicitationAndFocusReturn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()

	elicReplyCh := make(chan map[string]any, 2)
	elic1Ack := make(chan struct{})
	elic2Ack := make(chan struct{})

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			clientInR, serverOutW := io.Pipe()
			serverInR, clientOutW := io.Pipe()

			go func() {
				defer serverOutW.Close()
				rd := bufio.NewReader(serverInR)
				send := func(v any) {
					b, _ := json.Marshal(v)
					_, _ = serverOutW.Write(append(b, '\n'))
				}
				for {
					line, err := rd.ReadBytes('\n')
					if err != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(line, &msg) != nil {
						continue
					}
					method, _ := msg["method"].(string)
					id := msg["id"]
					if method == "" && id != nil {
						res, _ := msg["result"].(map[string]any)
						elicReplyCh <- res
						continue
					}
					switch method {
					case "initialize":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "Antigravity", "version": "2.1.0"}},
						})
					case "session/new":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": "elic-sess"},
						})
					case "session/prompt":
						go func(reqID any) {
							// Emit `ask_question` tool call followed by 2-step `elicitation/create`.
							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": "elic-sess",
									"update": map[string]any{
										"sessionUpdate": "tool_call",
										"toolCallId":    "tc_ask_1",
										"name":          "ask_question",
										"status":        "in_progress",
										"rawInput": map[string]any{
											"questions": []map[string]any{
												{"question": "Which architecture?"},
												{"question": "Any custom constraint?"},
											},
										},
									},
								},
							})
							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      "elic-1",
								"method":  "elicitation/create",
								"params": map[string]any{
									"sessionId":  "elic-sess",
									"toolCallId": "tc_ask_1",
									"mode":       "form",
									"message":    "Align on design choices",
									"requestedSchema": map[string]any{
										"type":     "object",
										"required": []string{"q0"},
										"properties": map[string]any{
											"q0": map[string]any{
												"type":  "string",
												"title": "Which architecture?",
												"oneOf": []map[string]any{
													{"const": "native", "title": "(Recommended) Native Tern SDK: Zero modal bloat and full omp harmony"},
													{"const": "legacy", "title": "Legacy Custom Cards: Keep duplicated state"},
												},
											},
											"q1": map[string]any{
												"type":  "string",
												"title": "Any custom constraint?",
												"anyOf": []map[string]any{
													{"const": "strict-race", "title": "Pass -race"},
													{"type": "string"},
												},
											},
										},
									},
								},
							})
							<-elic1Ack
							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": "elic-sess",
									"update": map[string]any{
										"sessionUpdate": "tool_call_update",
										"toolCallId":    "tc_ask_1",
										"status":        "completed",
									},
								},
							})

							// Second elicitation: non-choice plain text prompt row -> cancel with Esc.
							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      "elic-2",
								"method":  "elicitation/create",
								"params": map[string]any{
									"sessionId": "elic-sess",
									"mode":      "form",
									"message":   "Enter optional API endpoint",
									"requestedSchema": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"endpoint": map[string]any{"type": "string", "title": "Endpoint"},
										},
									},
								},
							})
							<-elic2Ack

							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      reqID,
								"result":  map[string]any{"stopReason": "end_turn"},
							})
						}(id)
					}
				}
			}()
			return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
		},
	})

	harness := newTSPHarness(t, ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- app.RunTSP(harness.session, nil)
	}()
	defer func() {
		app.SubmitPrompt("/exit")
		<-runDone
	}()

	waitUntil(t, 2*time.Second, "elic-sess ready", func() bool {
		return app.SessionID() == "elic-sess"
	})

	app.SubmitPrompt("/grill-me architecture")

	// 1. Verify native `ui.Questions` is mounted directly under `dock.wrap` (`dock.wrap.questions`)
	// above `dock.wrap.composer` WITHOUT being wrapped in any `ui.Card`!
	waitUntil(t, 2*time.Second, "unwrapped dock.wrap.questions mounted and rendered", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return findWireNodeByID(wv.Dock, "dock.wrap.questions") != nil &&
			harness.hasRenderedNode("dock.wrap.questions") &&
			harness.hasRenderedNode("dock.wrap.questions.q1.other")
	})
	wvQ := inspectView(t, app.SnapshotView())
	wrap := wvQ.Dock[0]
	qNode := findWireNodeByID(wrap.C, "dock.wrap.questions")
	if qNode == nil || qNode.K != tern.KindQuestions || qNode.P["variant"] != "steps" {
		t.Fatalf("expected unwrapped KindQuestions (steps) at dock.wrap.questions, got %+v", qNode)
	}
	// Verify direct parent is `dock.wrap` (zero `ui.Card` wrapper around `ui.Questions`).
	foundDirectUnderWrap := false
	for _, child := range wrap.C {
		if child.ID == "dock.wrap.questions" {
			foundDirectUnderWrap = true
		}
	}
	if !foundDirectUnderWrap {
		t.Fatalf("ui.Questions must be a direct child of dock.wrap without Card chrome, got wrap children: %+v", wrap.C)
	}

	// Verify long `(Recommended) Headline: Detail` was split cleanly without truncation.
	itemsProp, _ := qNode.P["items"].([]any)
	q0Map, _ := itemsProp[0].(map[string]any)
	q0Choices, _ := q0Map["choices"].([]any)
	c0Map, _ := q0Choices[0].(map[string]any)
	if c0Map["label"] != "Native Tern SDK" || !strings.Contains(c0Map["detail"].(string), "Zero modal bloat and full omp harmony") {
		t.Fatalf("expected clean headline/detail split, got label=%v detail=%v", c0Map["label"], c0Map["detail"])
	}

	// Verify `<id>.other` child `ui.Input` exists (`dock.wrap.questions.q1.other`).
	if otherIn := findWireNodeByID(qNode.C, "dock.wrap.questions.q1.other"); otherIn == nil || otherIn.K != tern.KindInput {
		t.Fatalf("expected dock.wrap.questions.q1.other Input child, got %+v", qNode.C)
	}

	// Advance step 0 (which pre-selected Recommended "native") via native `"next"` action,
	// type a custom write-in answer into `dock.wrap.questions.q1.other`, and submit!
	harness.sendEvent(map[string]any{
		"ev":  "action",
		"id":  "dock.wrap.questions",
		"act": "next",
	})
	waitUntil(t, 2*time.Second, "step 1 active", func() bool {
		wv := inspectView(t, app.SnapshotView())
		qn := findWireNodeByID(wv.Dock, "dock.wrap.questions")
		return qn != nil && qn.P["step"] == float64(1)
	})

	harness.sendEvent(map[string]any{
		"ev":     "edit",
		"id":     "dock.wrap.questions.q1.other",
		"from":   0,
		"to":     0,
		"text":   "zero !important hacks",
		"cursor": 21,
		"len":    0,
	})
	waitUntil(t, 2*time.Second, "q1.other focus target", func() bool {
		return app.FocusSyncForTest() == "dock.wrap.questions.q1.other"
	})

	focusBeforeSubmit := len(harness.focusHistory())
	harness.sendEvent(map[string]any{
		"ev":  "action",
		"id":  "dock.wrap.questions",
		"act": "submit",
	})

	var firstReply map[string]any
	select {
	case firstReply = <-elicReplyCh:
		close(elic1Ack)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for elicitation #1 accept payload")
	}
	if firstReply["action"] != "accept" {
		t.Fatalf("expected action=accept, got %+v", firstReply)
	}
	contentMap, _ := firstReply["content"].(map[string]any)
	if contentMap["q0"] != "native" || contentMap["q1"] != "zero !important hacks" {
		t.Fatalf("unexpected elicitation answers: %+v", contentMap)
	}

	// Wait for elicitation #2 (non-choice plain text prompt row `dock.wrap.elic_prompt.ans`),
	// then press `Escape` to decline and verify immediate focus return to main composer editor!
	waitUntil(t, 2*time.Second, "plain text elicitation prompt focused", func() bool {
		return app.FocusSyncForTest() == "dock.wrap.elic_prompt.ans"
	})
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatal(err)
	}
	select {
	case secondReply := <-elicReplyCh:
		close(elic2Ack)
		if secondReply["action"] != "decline" {
			t.Fatalf("expected action=decline on Escape, got %+v", secondReply)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for elicitation #2 decline")
	}

	waitUntil(t, 2*time.Second, "strict focus return to composer editor after elicitation", func() bool {
		return app.FocusSyncForTest() == "dock.wrap.composer.body.input" &&
			harness.focusCountSince(focusBeforeSubmit, "dock.wrap.composer.body.input") > 0
	})

	// Transcript `ask_question` summary should display both answered questions cleanly.
	plainTranscript := tern.Plain(app.SnapshotView(), 120)
	if !strings.Contains(plainTranscript, "Native Tern SDK") || !strings.Contains(plainTranscript, "zero !important hacks") {
		t.Fatalf("expected transcript Q&A summary to include answers, got:\n%s", plainTranscript)
	}
}

// TestClipboardPasteImageThumbnailsAnnotateAndBangShell verifies:
//  1. `Ctrl+V` pasting plain text, workspace `@file` paths, and PNG screenshots.
//  2. Composer 68x68 thumbnail (`Session.Blob` upload), `annotate` in-place update,
//     `Backspace` removal when composer is empty, and ACP `image` prompt blocks.
//  3. Local `!<cmd>` workspace shell execution with `ui.Tool` output card, cancellation,
//     and queued prompt continuation.
func TestClipboardPasteImageThumbnailsAnnotateAndBangShell(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()
	docPath := filepath.Join(ws, "notes.txt")
	if err := os.WriteFile(docPath, []byte("hello workspace"), 0o644); err != nil {
		t.Fatal(err)
	}

	redPNG := samplePNGBytes(t, 24, 18, color.RGBA{R: 220, G: 50, B: 50, A: 255})
	bluePNG := samplePNGBytes(t, 32, 24, color.RGBA{R: 40, G: 110, B: 240, A: 255})

	var clipMu sync.Mutex
	currentClip := ui.ClipboardPayload{Text: "Explain"}

	promptBlocksCh := make(chan []any, 4)

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		ReadClipboard: func(context.Context, bool) (ui.ClipboardPayload, error) {
			clipMu.Lock()
			defer clipMu.Unlock()
			return currentClip, nil
		},
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			clientInR, serverOutW := io.Pipe()
			serverInR, clientOutW := io.Pipe()

			go func() {
				defer serverOutW.Close()
				rd := bufio.NewReader(serverInR)
				send := func(v any) {
					b, _ := json.Marshal(v)
					_, _ = serverOutW.Write(append(b, '\n'))
				}
				for {
					line, err := rd.ReadBytes('\n')
					if err != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(line, &msg) != nil {
						continue
					}
					method, _ := msg["method"].(string)
					id := msg["id"]
					params, _ := msg["params"].(map[string]any)
					switch method {
					case "initialize":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "Antigravity", "version": "2.1.0"}},
						})
					case "session/new":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": "clip-sess"},
						})
					case "session/prompt":
						blocks, _ := params["prompt"].([]any)
						promptBlocksCh <- blocks
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					}
				}
			}()
			return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
		},
	})

	harness := newTSPHarness(t, ctx, tern.TermFeatureAnnotate)
	runDone := make(chan error, 1)
	go func() {
		runDone <- app.RunTSP(harness.session, nil)
	}()
	defer func() {
		app.SubmitPrompt("/exit")
		<-runDone
	}()

	waitUntil(t, 2*time.Second, "clip-sess ready", func() bool {
		return app.SessionID() == "clip-sess"
	})

	// 1. Paste two screenshots into empty composer, then verify Backspace removes the second one.
	clipMu.Lock()
	currentClip = ui.ClipboardPayload{ImagePNG: redPNG}
	clipMu.Unlock()
	app.HandleClipboardPaste(false)
	app.HandleClipboardPaste(false)

	waitUntil(t, 2*time.Second, "2 image thumbnails attached with Session.Blob upload", func() bool {
		wv := inspectView(t, app.SnapshotView())
		chips := findWireNodeByID(wv.Dock, "dock.wrap.composer.attachments")
		return chips != nil && len(chips.C) == 2 && chips.C[0].P["blob"] != nil && chips.C[0].P["blob"] != "" &&
			harness.hasRenderedNode(chips.C[0].ID)
	})
	if err := app.HandleKey(tern.Key{Name: "backspace"}); err != nil {
		t.Fatal(err)
	}
	wvOne := inspectView(t, app.SnapshotView())
	chipsOne := findWireNodeByID(wvOne.Dock, "dock.wrap.composer.attachments")
	if chipsOne == nil || len(chipsOne.C) != 1 {
		t.Fatalf("expected Backspace on empty composer to remove last attached image, got %+v", chipsOne)
	}
	thumbID := chipsOne.C[0].ID

	// 2. Annotate the remaining thumbnail via Tern's native `change` event -> replaces blob with bluePNG!
	blueBlobWant := tern.BlobID(bluePNG)
	harness.sendEvent(map[string]any{
		"ev": "change",
		"id": thumbID,
		"value": map[string]any{
			"mime": "image/png",
			"data": base64.StdEncoding.EncodeToString(bluePNG),
		},
	})
	waitUntil(t, 2*time.Second, "annotated image blob uploaded", func() bool {
		return slices.Contains(harness.blobIDs(), blueBlobWant)
	})

	// 3. Paste plain text + copied workspace file (`@notes.txt`) via Ctrl+V and submit!
	clipMu.Lock()
	currentClip = ui.ClipboardPayload{Text: "Check"}
	clipMu.Unlock()
	app.HandleClipboardPaste(false)

	clipMu.Lock()
	currentClip = ui.ClipboardPayload{Files: []string{docPath}}
	clipMu.Unlock()
	app.HandleClipboardPaste(false)

	wvReady := inspectView(t, app.SnapshotView())
	ed := findWireNodeByID(wvReady.Dock, "dock.wrap.composer.body.input")
	if ed == nil || !strings.Contains(ed.P["text"].(string), "Check @notes.txt") {
		t.Fatalf("expected pasted text + @notes.txt in composer, got %+v", ed)
	}

	if err := app.HandleKey(tern.Key{Name: "enter"}); err != nil {
		t.Fatal(err)
	}
	var sentBlocks []any
	select {
	case sentBlocks = <-promptBlocksCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for multimodal session/prompt")
	}
	var blockTypes []string
	for _, b := range sentBlocks {
		bm, _ := b.(map[string]any)
		tStr, _ := bm["type"].(string)
		blockTypes = append(blockTypes, tStr)
	}
	if !slices.Contains(blockTypes, "image") || !slices.Contains(blockTypes, "resource") || !slices.Contains(blockTypes, "text") {
		t.Fatalf("expected [image, resource, text] prompt blocks, got %v", blockTypes)
	}

	// 4. Local `!<cmd>` shell execution renders a `ui.Tool` card without an ACP turn,
	// and cancelling a long `!<cmd>` via `Esc` aborts it cleanly.
	app.SubmitPrompt("!echo bang-ok")
	waitUntil(t, 4*time.Second, "!echo bang-ok output rendered", func() bool {
		return strings.Contains(tern.Plain(app.SnapshotView(), 100), "bang-ok")
	})

	sleepCmd := "!sleep 5"
	if runtime.GOOS == "windows" {
		sleepCmd = "!Start-Sleep -Seconds 5"
	}
	app.SubmitPrompt(sleepCmd)
	waitUntil(t, 2*time.Second, "long !<cmd> running", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return findWireNodeByID(wv.Dock, "dock.wrap.composer.bar.stop") != nil
	})
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 4*time.Second, "long !<cmd> cancelled via Escape", func() bool {
		plain := tern.Plain(app.SnapshotView(), 100)
		return strings.Contains(plain, "Interrupted")
	})
}

// TestUsageJSONParsingAndQuotaResetEdgeCases verifies parsing real `agy usage --json`
// payloads, explicit meter tones (remaining fraction: high=success, low=warning,
// critical=error), and suppression of Unix-epoch `1970-01-01T00:00:00Z` timestamps
// on unused 5-hour quota buckets.
func TestUsageJSONParsingAndQuotaResetEdgeCases(t *testing.T) {
	const realAgyUsageJSON = `{
  "conversation_id": "",
  "status": "SUCCESS",
  "response": "Gemini Models\tWeekly Limit Remaining\t74%\t2026-12-12T21:58:05Z",
  "command": {
    "name": "usage",
    "data": {
      "description": "Within each group, models share a weekly limit and a 5-hour limit.",
      "groups": [
        {
          "name": "Gemini Models",
          "description": "Models within this group: Gemini 3.1 Pro, Gemini 3 Flash",
          "buckets": [
            {
              "id": "gemini-weekly",
              "name": "Weekly Limit Remaining",
              "description": "Refreshes weekly.",
              "window": "weekly",
              "remaining_fraction": 0.736,
              "reset_time": "2026-12-12T21:58:05Z"
            },
            {
              "id": "gemini-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 0.18,
              "reset_time": "2026-12-07T11:28:05Z"
            }
          ]
        },
        {
          "name": "Claude and GPT models",
          "description": "Models within this group: Claude Opus 4.6, Claude Sonnet 4.6",
          "buckets": [
            {
              "id": "3p-weekly",
              "name": "Weekly Limit Remaining",
              "window": "weekly",
              "remaining_fraction": 0.05,
              "reset_time": "2026-12-10T09:00:00Z"
            },
            {
              "id": "3p-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 1,
              "reset_time": "1970-01-01T00:00:00Z"
            }
          ]
        }
      ]
    }
  }
}`

	report, err := ui.ParseUsageJSON([]byte(realAgyUsageJSON))
	if err != nil {
		t.Fatalf("ParseUsageJSON failed: %v", err)
	}
	if len(report.Groups) != 2 || len(report.Groups[0].Buckets) != 2 || len(report.Groups[1].Buckets) != 2 {
		t.Fatalf("unexpected parsed groups: %+v", report.Groups)
	}

	now := time.Date(2026, 12, 7, 9, 28, 5, 0, time.UTC)
	unusedShort, _ := ui.FormatQuotaResetWindow("5h", "1970-01-01T00:00:00Z", now)
	if unusedShort != "5h · unused" || strings.Contains(unusedShort, "1970") {
		t.Fatalf("FormatQuotaResetWindow for epoch 0 = %q, want '5h · unused'", unusedShort)
	}
	weeklyShort, _ := ui.FormatQuotaResetWindow("weekly", "2026-12-12T21:58:05Z", now)
	if weeklyShort != "resets in 5d 12h" {
		t.Fatalf("FormatQuotaResetWindow weekly = %q, want 'resets in 5d 12h'", weeklyShort)
	}

	card := ui.BuildUsageCard("u_card", report, "Google AI Ultra", now, nil)
	nodes := elementToWireChildren(t, "main", tern.Nodes{card})
	if len(nodes) != 1 || nodes[0].K != tern.KindCard {
		t.Fatalf("expected root KindCard, got %+v", nodes)
	}
	meters := findWireNodesByKind(nodes, tern.KindMeter)
	if len(meters) != 4 {
		t.Fatalf("expected 4 quota meters, got %d", len(meters))
	}
	// Verify explicit remaining-quota tones: 74% -> success, 18% -> warning, 5% -> error, 100% -> success.
	wantTones := []string{"success", "warning", "error", "success"}
	for i, want := range wantTones {
		if got, _ := meters[i].P["tone"].(string); got != want {
			t.Fatalf("meter[%d] tone = %q, want %q (props=%+v)", i, got, want, meters[i].P)
		}
		if meters[i].P["thresholds"] != nil {
			t.Fatalf("quota meter[%d] must not use inverted higher-is-worse Thresholds", i)
		}
	}

	plain := tern.Plain(tern.View{Main: tern.Nodes{card}}, 120)
	if strings.Contains(plain, "1970") {
		t.Fatalf("rendered usage card must never display 1970 epoch timestamp:\n%s", plain)
	}
	for _, wantSub := range []string{"Account Quota Usage", "Gemini Models", "74% left", "5h · unused"} {
		if !strings.Contains(plain, wantSub) {
			t.Fatalf("rendered usage card missing %q:\n%s", wantSub, plain)
		}
	}
}

// TestRestoredNativeClientCommandsInlineCardsAndPickers verifies end-to-end execution
// of restored native `agy` client commands (`/usage`, `/context`, `/plugin`, `/mcp`,
// `/agents`, `/fork`, `/rename`, `/add-dir`, `/skills`) with zero modal overlays and
// strict focus restoration.
func TestRestoredNativeClientCommandsInlineCardsAndPickers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()
	extraDir := filepath.Join(ws, "shared-lib")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(ws, ".agents", "skills", "audit-perf")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: audit-perf\ndescription: Profile hot paths\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var cliMu sync.Mutex
	var cliCalls []string
	var promptCalls []string

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		RunAgyCLI: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			joined := strings.Join(args, " ")
			cliMu.Lock()
			cliCalls = append(cliCalls, joined)
			cliMu.Unlock()

			switch joined {
			case "usage --json":
				return []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gw","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.82,"reset_time":"2026-12-12T00:00:00Z"}]}]}}}`), nil
			case "plugin list --json":
				return []byte(`[{"name":"gdrive","enabled":true,"version":"0.0.11","source":"official","skills":["gdrive"]}]`), nil
			case "mcp list":
				return []byte("NAME  STATUS  COMMAND\ncontext7  connected  npx -y @upstash/context7-mcp\n"), nil
			case "agents":
				return []byte(""), nil
			default:
				return []byte("ok"), nil
			}
		},
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			clientInR, serverOutW := io.Pipe()
			serverInR, clientOutW := io.Pipe()

			go func() {
				defer serverOutW.Close()
				rd := bufio.NewReader(serverInR)
				send := func(v any) {
					b, _ := json.Marshal(v)
					_, _ = serverOutW.Write(append(b, '\n'))
				}
				for {
					line, err := rd.ReadBytes('\n')
					if err != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(line, &msg) != nil {
						continue
					}
					method, _ := msg["method"].(string)
					id := msg["id"]
					params, _ := msg["params"].(map[string]any)
					switch method {
					case "initialize":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "Antigravity", "version": "1.5.25"}},
						})
					case "session/new":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]any{
								"sessionId": "orig-sess-1",
								"_meta":     map[string]any{"antigravity": map[string]any{"tier": map[string]any{"name": "Google AI Pro"}}},
							},
						})
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": "orig-sess-1",
								"update": map[string]any{
									"sessionUpdate": "usage_update",
									"used":          125000,
									"size":          1048576,
								},
							},
						})
					case "session/fork":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": "forked-sess-2"},
						})
					case "session/prompt":
						blocks, _ := params["prompt"].([]any)
						last, _ := blocks[len(blocks)-1].(map[string]any)
						txt, _ := last["text"].(string)
						cliMu.Lock()
						promptCalls = append(promptCalls, txt)
						cliMu.Unlock()
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					}
				}
			}()
			return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
		},
	})

	harness := newTSPHarness(t, ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- app.RunTSP(harness.session, nil)
	}()
	defer func() {
		app.SubmitPrompt("/exit")
		<-runDone
	}()

	waitUntil(t, 2*time.Second, "orig-sess-1 ready", func() bool {
		return app.SessionID() == "orig-sess-1"
	})

	// 1. `/usage` renders inline `Account Quota Usage` meter card in Main with zero Layer modal!
	app.SubmitPrompt("/usage")
	waitUntil(t, 2*time.Second, "inline /usage card rendered", func() bool {
		plain := tern.Plain(app.SnapshotView(), 120)
		return strings.Contains(plain, "Account Quota Usage") && strings.Contains(plain, "82% left")
	})
	wvUsage := inspectView(t, app.SnapshotView())
	if len(findWireNodesByKind(wvUsage.Main, tern.KindMeter)) == 0 {
		t.Fatal("expected native ui.Meter in Main transcript for /usage")
	}
	if len(findWireNodesByKind(wvUsage.Layer, tern.KindOverlay)) != 0 {
		t.Fatalf("/usage must never render a modal overlay, got Layer: %+v", wvUsage.Layer)
	}

	// 2. `/rename`, `/add-dir`, `/fork`, and `/context` (inline card, zero modal!).
	app.SubmitPrompt("/rename Quota & Context Audit")
	app.SubmitPrompt("/add-dir shared-lib")
	app.SubmitPrompt("/fork")
	waitUntil(t, 2*time.Second, "session forked to forked-sess-2", func() bool {
		return app.SessionID() == "forked-sess-2"
	})

	app.SubmitPrompt("/context")
	waitUntil(t, 2*time.Second, "inline /context card rendered", func() bool {
		plain := tern.Plain(app.SnapshotView(), 120)
		return strings.Contains(plain, "Session Context") &&
			strings.Contains(plain, "Quota & Context Audit") &&
			strings.Contains(plain, "forked-sess-2") &&
			strings.Contains(plain, "shared-lib") &&
			strings.Contains(plain, "125,000")
	})
	wvCtx := inspectView(t, app.SnapshotView())
	if len(findWireNodesByKind(wvCtx.Layer, tern.KindOverlay)) != 0 {
		t.Fatalf("/context must be an inline transcript card, never a modal overlay: %+v", wvCtx.Layer)
	}

	// 3. `/plugin`, `/mcp`, `/agents` render inline native tables/cards.
	app.SubmitPrompt("/plugin")
	app.SubmitPrompt("/mcp")
	app.SubmitPrompt("/agents")
	waitUntil(t, 2*time.Second, "inline /plugin, /mcp, /agents cards rendered", func() bool {
		plain := tern.Plain(app.SnapshotView(), 120)
		return strings.Contains(plain, "Installed Plugins") &&
			strings.Contains(plain, "gdrive") &&
			strings.Contains(plain, "MCP Servers") &&
			strings.Contains(plain, "context7") &&
			strings.Contains(plain, "Available Agents")
	})

	// 4. `/diff` renders inline `Workspace Changes` with native `ui.Diff` when git repo has edits.
	if _, gitErr := os.Stat(ws); gitErr == nil {
		gitInit := func(args ...string) error {
			ctxGit, cancelGit := context.WithTimeout(ctx, 3*time.Second)
			defer cancelGit()
			fullArgs := append([]string{
				"--no-optional-locks",
				"-C", ws,
				"-c", "commit.gpgsign=false",
				"-c", "tag.gpgsign=false",
				"-c", "core.fsmonitor=false",
			}, args...)
			_, err := pathutil.RunHiddenCombinedOutput(ctxGit, "", "git", fullArgs...)
			return err
		}
		if gitInit("init") == nil {
			_ = gitInit("config", "user.email", "test@example.com")
			_ = gitInit("config", "user.name", "Test")
			trackedFile := filepath.Join(ws, "tracked.txt")
			if err := os.WriteFile(trackedFile, []byte("before\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := gitInit("add", "tracked.txt"); err != nil {
				t.Fatalf("git add failed: %v", err)
			}
			if err := gitInit("commit", "--no-gpg-sign", "-m", "init"); err != nil {
				t.Fatalf("git commit --no-gpg-sign failed: %v", err)
			}
			if err := os.WriteFile(trackedFile, []byte("after\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			app.SubmitPrompt("/diff")
			waitUntil(t, 3*time.Second, "inline /diff card rendered", func() bool {
				wv := inspectView(t, app.SnapshotView())
				return strings.Contains(tern.Plain(app.SnapshotView(), 120), "Workspace Changes") &&
					len(findWireNodesByKind(wv.Main, tern.KindDiff)) > 0
			})
		}
	}

	// 5. `/skills` opens root Layer `ui.Picker`, inserts `/audit-perf ` on Enter, and returns focus!
	app.SubmitPrompt("/skills")
	waitUntil(t, 2*time.Second, "root Layer /skills picker open", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return len(wv.Layer) > 0 && wv.Layer[0].ID == "layer.picker" && wv.Layer[0].K == tern.KindPicker
	})
	focusBeforePick := len(harness.focusHistory())
	if err := app.HandleKey(tern.Key{Name: "enter"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "/audit-perf inserted and composer refocused", func() bool {
		wv := inspectView(t, app.SnapshotView())
		ed := findWireNodeByID(wv.Dock, "dock.wrap.composer.body.input")
		return ed != nil && ed.P["text"] == "/audit-perf " &&
			harness.focusCountSince(focusBeforePick, "dock.wrap.composer.body.input") > 0
	})

	// Confirm zero local client commands leaked to `session/prompt`.
	cliMu.Lock()
	gotPrompts := slices.Clone(promptCalls)
	cliMu.Unlock()
	if len(gotPrompts) != 0 {
		t.Fatalf("client commands must not leak to session/prompt, got %v", gotPrompts)
	}
}

// TestImmediateZeroMsLoadingCardAndInPlaceUsageRefresh verifies that `/usage`
// (and async CLI cards) mount an inline loading `ui.Card` synchronously in 0ms
// while `RunAgyCLI` is still in-flight over the network, replace the exact same
// notice node ID on completion, and set `Busy: true` + `Disabled: true` on
// `Refresh` while preventing duplicate concurrent subprocesses.
func TestImmediateZeroMsLoadingCardAndInPlaceUsageRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()

	cliEntered := make(chan int, 4)
	releaseCLI := make(chan string, 4)
	var callCount int
	var countMu sync.Mutex

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		RunAgyCLI: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if strings.Join(args, " ") != "usage --json" {
				return []byte("ok"), nil
			}
			countMu.Lock()
			callCount++
			n := callCount
			countMu.Unlock()
			cliEntered <- n
			payload := <-releaseCLI
			return []byte(payload), nil
		},
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			return nil, context.Canceled
		},
	})

	harness := newTSPHarness(t, ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- app.RunTSP(harness.session, nil)
	}()
	defer func() {
		close(releaseCLI)
		app.SubmitPrompt("/exit")
		<-runDone
	}()

	// 1. Submit `/usage`: BEFORE `RunAgyCLI` returns, the loading card MUST already exist in Main!
	app.SubmitPrompt("/usage")
	select {
	case n := <-cliEntered:
		if n != 1 {
			t.Fatalf("cli call index = %d, want 1", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunAgyCLI to start")
	}

	wvLoading := inspectView(t, app.SnapshotView())
	var loadingCardID string
	for _, card := range findWireNodesByKind(wvLoading.Main, tern.KindCard) {
		if card.P["role"] == "tagy.notice.usage" {
			loadingCardID = card.ID
			break
		}
	}
	if loadingCardID == "" {
		t.Fatalf("expected immediate 0ms loading card in Main while RunAgyCLI is in-flight, got Main: %+v", wvLoading.Main)
	}
	if len(findWireNodesByKind(wvLoading.Main, tern.KindSpinner)) == 0 ||
		!strings.Contains(tern.Plain(app.SnapshotView(), 120), "Fetching account quota") {
		t.Fatalf("expected Spinner + Shimmer loading state in card %s, got:\n%s", loadingCardID, tern.Plain(app.SnapshotView(), 120))
	}

	// 2. Release CLI #1 -> must replace the EXACT same `loadingCardID` in place with quota meters!
	refreshBtnID := loadingCardID + ".end"
	releaseCLI <- `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gw","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.74,"reset_time":"2026-12-12T00:00:00Z"}]}]}}}`
	waitUntil(t, 2*time.Second, "quota card replaced in place", func() bool {
		wv := inspectView(t, app.SnapshotView())
		card := findWireNodeByID(wv.Main, loadingCardID)
		return card != nil &&
			len(findWireNodesByKind([]tern.WireNode{*card}, tern.KindMeter)) == 1 &&
			strings.Contains(tern.Plain(app.SnapshotView(), 120), "74% left") &&
			harness.hasRenderedNode(refreshBtnID)
	})

	// Verify only 1 usage card exists in Main (replaced in place, not duplicated).
	wvDone1 := inspectView(t, app.SnapshotView())
	usageCards := 0
	for _, card := range findWireNodesByKind(wvDone1.Main, tern.KindCard) {
		if card.P["role"] == "tagy.notice.usage" {
			usageCards++
		}
	}
	if usageCards != 1 {
		t.Fatalf("expected 1 in-place usage card, got %d", usageCards)
	}

	// 3. Click `Refresh` on the rendered card -> button immediately becomes `busy: true` / `disabled: true`,
	// keeps existing quota meter visible while refreshing, and ignores duplicate refresh clicks!
	harness.sendEvent(map[string]any{
		"ev":  "action",
		"id":  refreshBtnID,
		"act": "click",
	})
	select {
	case n := <-cliEntered:
		if n != 2 {
			t.Fatalf("refresh cli call index = %d, want 2", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Refresh RunAgyCLI to start")
	}

	waitUntil(t, 2*time.Second, "Refresh button busy & disabled while in-flight", func() bool {
		wv := inspectView(t, app.SnapshotView())
		btn := findWireNodeByID(wv.Main, refreshBtnID)
		return btn != nil && btn.P["busy"] == true && btn.P["disabled"] == true
	})

	// Triggering `ShowAccountUsage(noticeID)` again while in-flight must NOT spawn a 3rd CLI call!
	noticeKey := loadingCardID[strings.LastIndexByte(loadingCardID, '.')+1:]
	app.ShowAccountUsage(noticeKey)
	countMu.Lock()
	gotCount := callCount
	countMu.Unlock()
	if gotCount != 2 {
		t.Fatalf("expected duplicate in-flight refresh to be suppressed, callCount = %d, want 2", gotCount)
	}

	// Release CLI #2 with updated 61% quota -> replaces same `loadingCardID` and clears `busy`.
	releaseCLI <- `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gw","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.61,"reset_time":"2026-12-12T00:00:00Z"}]}]}}}`
	waitUntil(t, 2*time.Second, "refreshed 61% quota rendered on same card", func() bool {
		wv := inspectView(t, app.SnapshotView())
		btn := findWireNodeByID(wv.Main, refreshBtnID)
		return btn != nil && btn.P["busy"] == nil &&
			strings.Contains(tern.Plain(app.SnapshotView(), 120), "61% left")
	})
}

// TestClarifyingQuestionLongCJKVerticalQALayoutNeverUsesKV reproduces the user's
// long multi-sentence CJK question + long CJK answer scenario (`#27`), asserting
// that the settled transcript `Clarifying Question` summary NEVER uses `KindKV`
// (`"kv"` side-by-side columns that crushed answers to 1-char-wide vertical strips)
// and instead stacks each Q&A vertically (`ui.Col` -> `ui.Text` with full-width wrap).
func TestClarifyingQuestionLongCJKVerticalQALayoutNeverUsesKV(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()

	const longCJKPrompt = "【第 3/3 步：边界与排版测试】当问题标题本身也比较长、跨越两行以上时，观察标题区与下方长短不一的选项列表之间的间距、折行与对齐表现如何？"
	const longCJKAnswer = "测试完毕，准备查看汇总结果（也可点击下方自动生成的自定义输入项测试手输文本）"

	elicAnswered := make(chan struct{}, 1)

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			clientInR, serverOutW := io.Pipe()
			serverInR, clientOutW := io.Pipe()

			go func() {
				defer serverOutW.Close()
				rd := bufio.NewReader(serverInR)
				send := func(v any) {
					b, _ := json.Marshal(v)
					_, _ = serverOutW.Write(append(b, '\n'))
				}
				for {
					line, err := rd.ReadBytes('\n')
					if err != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(line, &msg) != nil {
						continue
					}
					method, _ := msg["method"].(string)
					id := msg["id"]
					if method == "" && id != nil {
						select {
						case elicAnswered <- struct{}{}:
						default:
						}
						continue
					}
					switch method {
					case "initialize":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "Antigravity", "version": "1.5.25"}},
						})
					case "session/new":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": "qa-cjk-sess"},
						})
					case "session/prompt":
						go func(reqID any) {
							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": "qa-cjk-sess",
									"update": map[string]any{
										"sessionUpdate": "tool_call",
										"toolCallId":    "tc_ask_cjk",
										"name":          "ask_question",
										"status":        "in_progress",
										"rawInput": map[string]any{
											"questions": []map[string]any{
												{"question": longCJKPrompt, "options": []string{longCJKAnswer}},
											},
										},
									},
								},
							})
							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      "elic-cjk-1",
								"method":  "elicitation/create",
								"params": map[string]any{
									"sessionId":  "qa-cjk-sess",
									"toolCallId": "tc_ask_cjk",
									"mode":       "form",
									"requestedSchema": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"q0": map[string]any{
												"type":  "string",
												"title": longCJKPrompt,
												"oneOf": []map[string]any{
													{"const": "done", "title": "(Recommended) " + longCJKAnswer},
												},
											},
										},
									},
								},
							})
							<-elicAnswered
							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": "qa-cjk-sess",
									"update": map[string]any{
										"sessionUpdate": "tool_call_update",
										"toolCallId":    "tc_ask_cjk",
										"status":        "completed",
									},
								},
							})
							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      reqID,
								"result":  map[string]any{"stopReason": "end_turn"},
							})
						}(id)
					}
				}
			}()
			return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
		},
	})

	harness := newTSPHarness(t, ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- app.RunTSP(harness.session, nil)
	}()
	defer func() {
		app.SubmitPrompt("/exit")
		<-runDone
	}()

	waitUntil(t, 2*time.Second, "qa-cjk-sess ready", func() bool {
		return app.SessionID() == "qa-cjk-sess"
	})

	app.SubmitPrompt("start interview")
	waitUntil(t, 2*time.Second, "Dock Questions visible", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return len(findWireNodesByKind(wv.Dock, tern.KindQuestions)) == 1
	})

	// Confirm the recommended long CJK answer with Enter.
	if err := app.HandleKey(tern.Key{Name: "enter"}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 2*time.Second, "completed Clarifying Question tool rendered in Main", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return len(findWireNodesByKind(wv.Main, tern.KindTool)) == 1 &&
			strings.Contains(tern.Plain(app.SnapshotView(), 120), "测试完毕，准备查看汇总结果")
	})

	wv := inspectView(t, app.SnapshotView())
	tools := findWireNodesByKind(wv.Main, tern.KindTool)
	if len(tools) != 1 {
		t.Fatalf("expected 1 Clarifying Question tool card, got %d", len(tools))
	}
	// CRITICAL: zero KindKV nodes allowed inside Clarifying Question summary!
	if kvs := findWireNodesByKind(tools, tern.KindKV); len(kvs) != 0 {
		t.Fatalf("Clarifying Question summary MUST NOT use KindKV (causes 1-char vertical column crush), found %+v", kvs)
	}

	qaList := findWireNodeByID(tools, tools[0].ID+".qa_list")
	if qaList == nil || qaList.K != tern.KindCol || qaList.P["role"] != "tagy.qa.list" {
		t.Fatalf("expected vertical ui.Col qa_list, got %+v", qaList)
	}
	qaItem := findWireNodeByID(tools, tools[0].ID+".qa_list.qa_0")
	if qaItem == nil || qaItem.K != tern.KindCol || qaItem.P["role"] != "tagy.qa.item" || len(qaItem.C) != 2 {
		t.Fatalf("expected vertical ui.Col qa_0 with 2 stacked text children, got %+v", qaItem)
	}
	if qaItem.C[0].K != tern.KindText || qaItem.C[1].K != tern.KindText {
		t.Fatalf("expected stacked KindText prompt and answer nodes, got %s and %s", qaItem.C[0].K, qaItem.C[1].K)
	}

	// Verify in 120-column rendering that the answer flows horizontally on a line, never 1-char-per-line!
	plain := tern.Plain(app.SnapshotView(), 120)
	if !strings.Contains(plain, "→ 测试完毕，准备查看汇总结果") {
		t.Fatalf("expected horizontal full-width answer text, got:\n%s", plain)
	}
}
