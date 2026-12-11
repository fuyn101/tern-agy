package ui_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/XYZ1024-alt/tern-agy/internal/ui"
	"github.com/stencil-hq/tern-sdk/go/tern"
)

func seedDiskSwarmFixture(t *testing.T, brainRoot, sessionID string) (workerShotPath string) {
	t.Helper()

	swarmDir := filepath.Join(brainRoot, sessionID, ".system_generated", "swarm")
	if err := os.MkdirAll(swarmDir, 0o755); err != nil {
		t.Fatal(err)
	}

	workerConvID := "worker-backend-conv-001"
	workerDir := filepath.Join(brainRoot, workerConvID)
	workerLogsDir := filepath.Join(workerDir, ".system_generated", "logs")
	if err := os.MkdirAll(workerLogsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create a valid tiny PNG screenshot inside the worker's own brain directory.
	workerShotPath = filepath.Join(workerDir, "step_after.png")
	tinyPNG := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
		0x89, 0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE,
		0x42, 0x60, 0x82,
	}
	if err := os.WriteFile(workerShotPath, tinyPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	// Create an outside PNG to verify path confinement ignores screenshots outside brain dir.
	outsidePNG := filepath.Join(t.TempDir(), "escape.png")
	if err := os.WriteFile(outsidePNG, tinyPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	writeFile := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(swarmDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("swarm.json", `{"version":1,"backend":"local","swarm_id":"`+sessionID+`","created_at":"2026-12-07T10:00:00Z"}`)
	writeFile("plan.json", `{
		"goal": {
			"title": "Deliver Agy-grade Swarm Workspace",
			"line": "Ship Overview, Board stream, and live worker inspector."
		},
		"tasks": {
			"be-worker": "Implement disk sync and worker transcript tailer",
			"fe-verifier": "Audit Overview, Board, and keyboard shortcuts"
		},
		"threads": [
			{
				"id": "t-core",
				"title": "Swarm Core & Verification",
				"goal": "Zero-jank state sync with verified UI interactions.",
				"tasks": ["be-worker", "fe-verifier"]
			}
		]
	}`)
	writeFile("members.json", `{
		"title": "Swarm Workspace Upgrade",
		"members": {
			"coordinator": {
				"conversation_id": "`+sessionID+`",
				"role": "coordinator",
				"phase": "RUNNING",
				"wake_mode": "mentions",
				"workspace_mode": "inherit",
				"model": "gemini-4-neon-xhigh",
				"last_read_seq": 3,
				"killed": false
			},
			"be-worker": {
				"conversation_id": "`+workerConvID+`",
				"role": "worker",
				"phase": "RUNNING",
				"wake_mode": "working",
				"workspace_mode": "share",
				"workspace": "/C:/worktrees/swarm-be-worker",
				"model": "gemini-4-neon-xhigh",
				"last_read_seq": 2,
				"killed": false
			},
			"fe-verifier": {
				"conversation_id": "worker-fe-conv-002",
				"role": "worker",
				"phase": "RUNNING",
				"wake_mode": "mentions",
				"workspace_mode": "inherit",
				"model": "gemini-4-carbon-high",
				"last_read_seq": 3,
				"killed": false
			},
			"old-profiler": {
				"conversation_id": "worker-old-conv-003",
				"role": "worker",
				"phase": "KILLED",
				"wake_mode": "working",
				"workspace_mode": "inherit",
				"model": "gemini-4-carbon-high",
				"killed": true
			}
		}
	}`)

	boardLines := []map[string]any{
		{
			"seq":   1,
			"agent": "coordinator",
			"kind":  "brief",
			"text":  "@be-worker @fe-verifier Implement the new Swarm Workspace.\nLine 2\nLine 3\nLine 4\nLine 5\nLine 6\nLine 7\nLine 8",
			"time":  "2026-12-07 19:01:00",
		},
		{
			"seq":   2,
			"agent": "be-worker",
			"kind":  "",
			"text":  "@fe-verifier [done] Disk sync and transcript tailer implemented.\nScreenshot: " + workerShotPath + " | New Overview hero and workstreams\nScreenshot: " + outsidePNG + " | Should be ignored",
			"time":  "2026-12-07 19:05:12",
		},
		{
			"seq":   3,
			"agent": "fe-verifier",
			"kind":  "",
			"text":  "@be-worker [bug] Please confirm Alt+S restores focus cleanly after Esc.",
			"time":  "2026-12-07 19:07:30",
		},
	}
	var sb strings.Builder
	for _, item := range boardLines {
		b, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(b)
		sb.WriteByte('\n')
	}
	writeFile("board.jsonl", sb.String())

	// Seed worker live transcript tail.
	transcript := strings.Join([]string{
		`{"step_index":41,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-07T11:04:00Z","model":"gemini-4-neon-xhigh","input_tokens":4200,"cache_read_tokens":81000,"output_tokens":120,"tool_calls":[{"name":"edit_file","args":{"Path":"D:/projects/tern-agy/internal/ui/swarm_store.go"}}]}`,
		`{"step_index":42,"source":"MODEL","type":"PLANNER_RESPONSE","status":"RUNNING","created_at":"2026-12-07T11:06:15Z","model":"gemini-4-neon-xhigh","input_tokens":4500,"cache_read_tokens":84000,"output_tokens":60,"tool_calls":[{"name":"run_command","args":{"CommandLine":"go test -race ./internal/ui","toolSummary":"Run Swarm UI tests"}}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(workerLogsDir, "transcript.jsonl"), []byte(transcript), 0o644); err != nil {
		t.Fatal(err)
	}
	return workerShotPath
}

func startMockSwarmApp(t *testing.T, sessionID, brainRoot string) (*ui.App, *sync.Mutex, *[]string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	ws := t.TempDir()
	home := t.TempDir()
	var mu sync.Mutex
	var prompts []string

	app := ui.NewApp(ctx, ui.Options{
		Cwd:        ws,
		HomeDir:    home,
		BrainRoots: []string{brainRoot},
		ResumeID:   sessionID,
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
					case "session/new", "session/load", "session/resume":
						sid := sessionID
						if pSid, _ := params["sessionId"].(string); pSid != "" {
							sid = pSid
						}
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
						prompts = append(prompts, txt)
						mu.Unlock()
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
	t.Cleanup(app.Shutdown)
	return app, &mu, &prompts
}

func TestSwarmWorkspaceCommandsShortcutsAndViews(t *testing.T) {
	brainRoot := t.TempDir()
	const sid = "swarm-sess-100"
	shotPath := seedDiskSwarmFixture(t, brainRoot, sid)

	app, mu, prompts := startMockSwarmApp(t, sid, brainRoot)

	// Kick session creation / load so SessionID matches our seeded swarm directory.
	app.SubmitPrompt("ping")
	waitUntil(t, 2*time.Second, "session connected", func() bool {
		return app.SessionID() == sid
	})

	// 1. `/swarm board` is intercepted locally and opens the Board tab (never sent to ACP).
	app.SubmitPrompt("/swarm board")
	view := app.SnapshotView()
	if findNode(view.Layer, func(n tern.Node) bool { return n.Kind == tern.KindOverlay && n.Props["role"] == "tagy.swarm.workspace" }) == nil {
		t.Fatal("expected `/swarm board` to open Swarm Workspace overlay")
	}
	// Verify the rich Board message stream renders `ui.Message` cards and toolbar.
	if findNode(view.Layer, func(n tern.Node) bool { return n.Kind == tern.KindMessage && n.Props["role"] == "tagy.swarm.msg" }) == nil {
		t.Fatal("expected Board tab to render native ui.Message posts")
	}
	mu.Lock()
	gotPrompts := append([]string(nil), (*prompts)...)
	mu.Unlock()
	for _, p := range gotPrompts {
		if strings.Contains(p, "/swarm board") {
			t.Fatalf("expected `/swarm board` to stay local, but it was sent to ACP: %v", gotPrompts)
		}
	}

	// 2. Switch to Overview via `1`: verify Goal Hero, Workstream thread card, Needs Attention, and Screenshot Timeline.
	if err := app.HandleKey(tern.Key{Name: "1", Text: "1"}); err != nil {
		t.Fatal(err)
	}
	view = app.SnapshotView()
	if findNode(view.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.hero" }) == nil {
		t.Fatal("expected Overview Goal Hero card")
	}
	if findNode(view.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.attention" }) == nil {
		t.Fatal("expected Overview Needs Attention card for [bug] post")
	}
	if findNode(view.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.shots" }) == nil {
		t.Fatal("expected Overview Screenshot Timeline section")
	}
	// Verify only the valid screenshot inside the worker brain dir is rendered (outside path rejected).
	shotCards := 0
	walkNodes(view.Layer, func(n tern.Node) {
		if n.Props["role"] == "tagy.swarm.shot.card" {
			shotCards++
		}
	})
	if shotCards != 1 {
		t.Fatalf("expected exactly 1 safe screenshot card (got %d) for %s", shotCards, shotPath)
	}

	// 3. Switch to Agents tab via `3`: verify Live Worker Inspector & transcript.jsonl trace rail.
	if err := app.HandleKey(tern.Key{Name: "3", Text: "3"}); err != nil {
		t.Fatal(err)
	}
	view = app.SnapshotView()
	if findNode(view.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.inspector" }) == nil {
		t.Fatal("expected Agents Live Inspector panel")
	}
	traceNode := findNode(view.Layer, func(n tern.Node) bool { return n.Kind == tern.KindTrace })
	if traceNode == nil {
		t.Fatal("expected live ui.Trace rail parsed from worker transcript.jsonl")
	}

	// 4. Switch to Board via `2`, test inline `/` search input isolation (typing `q` must not close overlay!).
	if err := app.HandleKey(tern.Key{Name: "2", Text: "2"}); err != nil {
		t.Fatal(err)
	}
	if err := app.HandleKey(tern.Key{Name: "/", Text: "/"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(app.FocusSyncForTest(), ".search") {
		t.Fatalf("expected focus on board search input, got %q", app.FocusSyncForTest())
	}
	if err := app.HandleKey(tern.Key{Name: "q", Text: "q"}); err != nil {
		t.Fatal(err)
	}
	view = app.SnapshotView()
	if findNode(view.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.workspace" }) == nil {
		t.Fatal("typing 'q' inside Search must not close Swarm Workspace")
	}
	// Escape exits Search mode cleanly without closing Workspace.
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatal(err)
	}

	// 5. Test inline Quick Reply (`r` -> type -> `Enter`) sends message directly to ACP.
	if err := app.HandleKey(tern.Key{Name: "r", Text: "r"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(app.FocusSyncForTest(), ".reply") {
		t.Fatalf("expected focus on board quick reply input, got %q", app.FocusSyncForTest())
	}
	for _, ch := range "@be-worker status?" {
		if err := app.HandleKey(tern.Key{Name: string(ch), Text: string(ch)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.HandleKey(tern.Key{Name: "enter"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "quick reply sent to ACP", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(*prompts) >= 2 && (*prompts)[len(*prompts)-1] == "@be-worker status?"
	})

	// 6. Alt+S closes Workspace and restores Composer focus.
	if err := app.HandleKey(tern.Key{Name: "s", Alt: true}); err != nil {
		t.Fatal(err)
	}
	view = app.SnapshotView()
	if findNode(view.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.workspace" }) != nil {
		t.Fatal("expected Alt+S to close Swarm Workspace")
	}
	if app.FocusSyncForTest() != "dock.composer.body.input" {
		t.Fatalf("expected composer focus restored after closing Swarm Workspace, got %q", app.FocusSyncForTest())
	}

	// 7. Swarm Dock bar should be visible, and Alt+X should hide then restore it.
	if findNode(view.Dock, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.dock" }) == nil {
		t.Fatal("expected Swarm Dock status bar above composer")
	}
	if err := app.HandleKey(tern.Key{Name: "x", Alt: true}); err != nil {
		t.Fatal(err)
	}
	view = app.SnapshotView()
	if findNode(view.Dock, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.dock" }) != nil {
		t.Fatal("expected Alt+X to hide Swarm Dock status bar")
	}
	if err := app.HandleKey(tern.Key{Name: "x", Alt: true}); err != nil {
		t.Fatal(err)
	}
	view = app.SnapshotView()
	if findNode(view.Dock, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.dock" }) == nil {
		t.Fatal("expected second Alt+X to restore Swarm Dock status bar")
	}
}

func TestSwarmCompletionsAndEmptyStateDiscovery(t *testing.T) {
	brainRoot := t.TempDir()
	seedDiskSwarmFixture(t, brainRoot, "historical-swarm-99")

	// Start in a fresh conversation that has NO swarm of its own.
	app, _, _ := startMockSwarmApp(t, "fresh-sess-01", brainRoot)

	// 1. Pressing Alt+S on an empty conversation still opens the Swarm Workspace
	// and lists recent local swarms for instant inspection!
	if err := app.HandleKey(tern.Key{Name: "s", Alt: true}); err != nil {
		t.Fatal(err)
	}
	view := app.SnapshotView()
	if findNode(view.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.workspace" }) == nil {
		t.Fatal("expected Alt+S to open Swarm Workspace even when no swarm is active")
	}
	if findNode(view.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.recent.card" }) == nil {
		t.Fatal("expected Recent Local Swarms discovery card in empty state")
	}
	// Esc closes empty workspace cleanly.
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatal(err)
	}

	// 2. Typing `/swarm ` offers `/swarm board`, `/swarm overview`, `/swarm agents` completions.
	for _, ch := range "/swarm " {
		if err := app.HandleKey(tern.Key{Name: string(ch), Text: string(ch)}); err != nil {
			t.Fatal(err)
		}
	}
	view = app.SnapshotView()
	if findNode(view.Layer, func(n tern.Node) bool { return n.Props["role"] == "omp.autocomplete" }) == nil {
		t.Fatal("expected `/swarm ` to open subcommand autocomplete popup")
	}
	// Pressing Enter accepts `/swarm board` and immediately opens Swarm Workspace.
	if err := app.HandleKey(tern.Key{Name: "enter"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "autocomplete `/swarm board` opens Swarm Workspace", func() bool {
		v := app.SnapshotView()
		return findNode(v.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.workspace" }) != nil
	})
}

func TestSwarmWorkspaceTSPWiredEndToEndAndLightbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	brainRoot := t.TempDir()
	const sid = "swarm-wire-sess-01"
	seedDiskSwarmFixture(t, brainRoot, sid)

	h := newTSPHarness(t, ctx)
	app, _, _ := startMockSwarmApp(t, sid, brainRoot)

	runDone := make(chan error, 1)
	go func() {
		runDone <- app.RunTSP(h.session, nil)
	}()
	defer func() {
		app.Shutdown()
		<-runDone
	}()

	// Wait for initial session load and swarm dock rendering over TSP wire.
	waitUntil(t, 4*time.Second, "session connected & swarm dock rendered", func() bool {
		return app.SessionID() == sid && h.hasRenderedNode("dock.swarm_dock")
	})

	// Open Swarm Workspace via Alt+S -> Overview renders hero, threads & screenshot timeline.
	if err := app.HandleKey(tern.Key{Name: "s", Alt: true}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "swarm workspace rendered on TSP wire", func() bool {
		return h.hasRenderedNode("layer.swarm_board") && h.hasRenderedNode("layer.swarm_board.ov_scroll.ov_body.hero")
	})

	// Click screenshot card -> opens Lightbox with native ui.Media.
	v := app.SnapshotView()
	shotCard := findNode(v.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.shot.card" })
	if shotCard == nil || shotCard.Handlers.OnClick == nil {
		t.Fatal("expected clickable screenshot card in Overview")
	}
	shotCard.Handlers.OnClick(&tern.Action{Act: "click"})
	waitUntil(t, 3*time.Second, "screenshot lightbox rendered", func() bool {
		return h.hasRenderedNode("layer.swarm_board.lightbox")
	})

	// Escape exits Lightbox back to Overview, then `2` enters Board, `3` enters Agents, `q` closes back to composer.
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "lightbox dismissed", func() bool {
		return !h.hasRenderedNode("layer.swarm_board.lightbox") && h.hasRenderedNode("layer.swarm_board")
	})

	if err := app.HandleKey(tern.Key{Name: "2", Text: "2"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "board stream rendered", func() bool {
		return h.hasRenderedNode("layer.swarm_board.board_root.toolbar.search") &&
			h.hasRenderedNode("layer.swarm_board.board_root.reply_bar.reply")
	})

	if err := app.HandleKey(tern.Key{Name: "3", Text: "3"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "agents live inspector rendered", func() bool {
		return h.hasRenderedNode("layer.swarm_board.agents_split.inspector_scroll")
	})

	focusBeforeClose := len(h.focusHistory())
	if err := app.HandleKey(tern.Key{Name: "q", Text: "q"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "workspace closed cleanly and focus returned over TSP wire", func() bool {
		v := app.SnapshotView()
		return findNode(v.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.workspace" }) == nil &&
			h.focusCountSince(focusBeforeClose, "dock.composer.body.input") > 0
	})
}

func TestSwarmSearchAndReplyComposerEditingAndNativeUTF16Sync(t *testing.T) {
	brainRoot := t.TempDir()
	const sid = "swarm-edit-sess-01"
	seedDiskSwarmFixture(t, brainRoot, sid)

	app, mu, prompts := startMockSwarmApp(t, sid, brainRoot)
	app.SubmitPrompt("init")
	waitUntil(t, 2*time.Second, "session connected", func() bool {
		return app.SessionID() == sid
	})

	// Open Board tab directly.
	app.SubmitPrompt("/swarm board")
	if err := app.HandleKey(tern.Key{Name: "/", Text: "/"}); err != nil {
		t.Fatal(err)
	}

	// 1. Search buffer supports left/right cursor edits, Ctrl+W word delete, Undo/Redo, and native UTF-16 OnEdit/OnUndo.
	for _, ch := range "hello world" {
		if err := app.HandleKey(tern.Key{Name: string(ch), Text: string(ch)}); err != nil {
			t.Fatal(err)
		}
	}
	// Move left 5 ("hello |world") and insert "swarm ".
	for range 5 {
		if err := app.HandleKey(tern.Key{Name: "left"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, ch := range "swarm " {
		if err := app.HandleKey(tern.Key{Name: string(ch), Text: string(ch)}); err != nil {
			t.Fatal(err)
		}
	}
	getSearchInput := func() *tern.Node {
		v := app.SnapshotView()
		return findNode(v.Layer, func(n tern.Node) bool { return n.Kind == tern.KindInput && n.Props["role"] == "tagy.swarm.search" })
	}
	node := getSearchInput()
	if node == nil || node.Props["text"] != "hello swarm world" {
		t.Fatalf("expected search text 'hello swarm world', got node=%+v", node)
	}

	// Ctrl+W deletes previous word ("swarm "), then Ctrl+Z undoes, Ctrl+Y redoes.
	if err := app.HandleKey(tern.Key{Name: "w", Ctrl: true}); err != nil {
		t.Fatal(err)
	}
	if got := getSearchInput().Props["text"]; got != "hello world" {
		t.Fatalf("after Ctrl+W expected 'hello world', got %q", got)
	}
	if err := app.HandleKey(tern.Key{Name: "z", Ctrl: true}); err != nil {
		t.Fatal(err)
	}
	if got := getSearchInput().Props["text"]; got != "hello swarm world" {
		t.Fatalf("after Ctrl+Z expected 'hello swarm world', got %q", got)
	}
	if err := app.HandleKey(tern.Key{Name: "y", Ctrl: true}); err != nil {
		t.Fatal(err)
	}
	if got := getSearchInput().Props["text"]; got != "hello world" {
		t.Fatalf("after Ctrl+Y expected 'hello world', got %q", got)
	}

	// Native UTF-16 OnEdit with astral emoji (2 UTF-16 units) and OnUndo.
	node = getSearchInput()
	if node.Handlers.OnEdit == nil || node.Handlers.OnUndo == nil {
		t.Fatal("expected search input to wire native OnEdit and OnUndo")
	}
	// Replace "hello world" (UTF-16 len 11) with "🚀ok" (UTF-16 len 4) with cursor after emoji (UTF-16 offset 2).
	node.Handlers.OnEdit(&tern.Edit{From: 0, To: 11, Text: "🚀ok", Cursor: 2, Len: 11})
	node = getSearchInput()
	if node.Props["text"] != "🚀ok" {
		t.Fatalf("expected UTF-16 native edit text '🚀ok', got %q", node.Props["text"])
	}
	if cur, ok := propInt(node.Props["cursor"]); !ok || cur != 2 {
		t.Fatalf("expected UTF-16 cursor 2 after astral emoji, got %T(%#v)", node.Props["cursor"], node.Props["cursor"])
	}
	node.Handlers.OnUndo(&tern.Undo{})
	if got := getSearchInput().Props["text"]; got != "hello world" {
		t.Fatalf("expected search OnUndo to restore 'hello world', got %q", got)
	}
	// Escape exits Search mode and clears query.
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatal(err)
	}

	// 2. Quick Reply buffer supports mid-line cursor movement, Alt+Backspace word delete, Undo/Redo, and native OnEdit/OnUndo.
	if err := app.HandleKey(tern.Key{Name: "r", Text: "r"}); err != nil {
		t.Fatal(err)
	}
	getReplyInput := func() *tern.Node {
		v := app.SnapshotView()
		return findNode(v.Layer, func(n tern.Node) bool { return n.Kind == tern.KindInput && nodeKey(n) == "reply" })
	}
	for _, ch := range "ship fix now" {
		if err := app.HandleKey(tern.Key{Name: string(ch), Text: string(ch)}); err != nil {
			t.Fatal(err)
		}
	}
	// Move left one word (before "now") and delete "fix " with Alt+Backspace.
	if err := app.HandleKey(tern.Key{Name: "left", Alt: true}); err != nil {
		t.Fatal(err)
	}
	if err := app.HandleKey(tern.Key{Name: "backspace", Alt: true}); err != nil {
		t.Fatal(err)
	}
	if got := getReplyInput().Props["text"]; got != "ship now" {
		t.Fatalf("after Alt+Left + Alt+Backspace expected 'ship now', got %q", got)
	}
	// Undo brings "fix " back.
	if err := app.HandleKey(tern.Key{Name: "z", Ctrl: true}); err != nil {
		t.Fatal(err)
	}
	if got := getReplyInput().Props["text"]; got != "ship fix now" {
		t.Fatalf("after reply Ctrl+Z expected 'ship fix now', got %q", got)
	}

	// Native OnEdit flattens multi-line paste to a single line and supports OnUndo.
	replyNode := getReplyInput()
	if replyNode.Handlers.OnEdit == nil || replyNode.Handlers.OnUndo == nil {
		t.Fatal("expected quick reply input to wire native OnEdit and OnUndo")
	}
	replyNode.Handlers.OnEdit(&tern.Edit{From: 0, To: 12, Text: "line1\nline2", Cursor: 11, Len: 12})
	if got := getReplyInput().Props["text"]; got != "line1 line2" {
		t.Fatalf("expected single-line sanitized native edit 'line1 line2', got %q", got)
	}
	getReplyInput().Handlers.OnUndo(&tern.Undo{})
	if got := getReplyInput().Props["text"]; got != "ship fix now" {
		t.Fatalf("expected reply OnUndo to restore 'ship fix now', got %q", got)
	}

	// Submit final reply draft.
	if err := app.HandleKey(tern.Key{Name: "enter"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "edited quick reply sent", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(*prompts) >= 2 && (*prompts)[len(*prompts)-1] == "ship fix now"
	})
}

func TestSwarmQuickReplyAtWorkerAutocomplete(t *testing.T) {
	brainRoot := t.TempDir()
	const sid = "swarm-mention-sess-01"
	seedDiskSwarmFixture(t, brainRoot, sid)

	app, mu, prompts := startMockSwarmApp(t, sid, brainRoot)
	app.SubmitPrompt("init")
	waitUntil(t, 2*time.Second, "session connected", func() bool {
		return app.SessionID() == sid
	})

	app.SubmitPrompt("/swarm board")
	if err := app.HandleKey(tern.Key{Name: "r", Text: "r"}); err != nil {
		t.Fatal(err)
	}

	findMentions := func() *tern.Node {
		v := app.SnapshotView()
		return findNode(v.Layer, func(n tern.Node) bool { return n.Props["role"] == "tagy.swarm.mentions" })
	}
	getReplyText := func() string {
		v := app.SnapshotView()
		n := findNode(v.Layer, func(n tern.Node) bool { return n.Kind == tern.KindInput && nodeKey(n) == "reply" })
		if n == nil {
			return ""
		}
		s, _ := n.Props["text"].(string)
		return s
	}

	// 1. Typing `@` opens active-member completion and excludes retired/killed `old-profiler`.
	if err := app.HandleKey(tern.Key{Name: "@", Text: "@"}); err != nil {
		t.Fatal(err)
	}
	mNode := findMentions()
	if mNode == nil {
		t.Fatal("expected @ in Quick Reply to show active member completions")
	}
	var candidateKeys []string
	walkNodes(mNode, func(n tern.Node) {
		if k := nodeKey(n); strings.HasPrefix(k, "rm_") {
			candidateKeys = append(candidateKeys, k)
		}
	})
	if len(candidateKeys) != 3 {
		t.Fatalf("expected 3 active members (coordinator, be-worker, fe-verifier), got %v", candidateKeys)
	}
	for _, k := range candidateKeys {
		if strings.Contains(k, "old-profiler") {
			t.Fatalf("retired worker old-profiler must not appear in @ completion: %v", candidateKeys)
		}
	}

	// 2. Esc dismisses completion WITHOUT leaving Quick Reply bar!
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatal(err)
	}
	if findMentions() != nil {
		t.Fatal("expected Esc to dismiss @worker completion")
	}
	if !strings.HasSuffix(app.FocusSyncForTest(), ".reply") {
		t.Fatalf("expected Esc to keep focus inside Quick Reply bar, got %q", app.FocusSyncForTest())
	}

	// 3. Pressing Tab re-opens completion; Down then Up cycles selection cleanly; Down + Tab inserts `@be-worker `.
	if err := app.HandleKey(tern.Key{Name: "tab"}); err != nil {
		t.Fatal(err)
	}
	if findMentions() == nil {
		t.Fatal("expected Tab to re-open @worker completion")
	}
	// Active order from sortMembers: coordinator (0), be-worker (1), fe-verifier (2).
	// Up from 0 wraps to 2 (fe-verifier), Down wraps back to 0, Down moves to 1 (be-worker).
	if err := app.HandleKey(tern.Key{Name: "up"}); err != nil {
		t.Fatal(err)
	}
	if err := app.HandleKey(tern.Key{Name: "down"}); err != nil {
		t.Fatal(err)
	}
	if err := app.HandleKey(tern.Key{Name: "down"}); err != nil {
		t.Fatal(err)
	}
	if err := app.HandleKey(tern.Key{Name: "tab"}); err != nil {
		t.Fatal(err)
	}
	if got := getReplyText(); got != "@be-worker " {
		t.Fatalf("expected Tab completion to insert '@be-worker ', got %q", got)
	}
	if findMentions() != nil {
		t.Fatal("expected completion strip to close after accepting")
	}
	if !strings.HasSuffix(app.FocusSyncForTest(), ".reply") {
		t.Fatalf("expected focus to remain on Quick Reply after Tab insert, got %q", app.FocusSyncForTest())
	}
	// Ctrl+Z undoes completion insertion, Ctrl+Y redoes it cleanly.
	if err := app.HandleKey(tern.Key{Name: "z", Ctrl: true}); err != nil {
		t.Fatal(err)
	}
	if got := getReplyText(); got != "@" {
		t.Fatalf("expected Ctrl+Z after completion to restore '@', got %q", got)
	}
	if err := app.HandleKey(tern.Key{Name: "y", Ctrl: true}); err != nil {
		t.Fatal(err)
	}
	if got := getReplyText(); got != "@be-worker " {
		t.Fatalf("expected Ctrl+Y to restore '@be-worker ', got %q", got)
	}

	// 4. Typing `and @fe` filters to `fe-verifier`; Enter accepts completion WITHOUT submitting prompt!
	for _, ch := range "and @fe" {
		if err := app.HandleKey(tern.Key{Name: string(ch), Text: string(ch)}); err != nil {
			t.Fatal(err)
		}
	}
	if findMentions() == nil {
		t.Fatal("expected @fe to open filtered @worker completion")
	}
	if err := app.HandleKey(tern.Key{Name: "enter"}); err != nil {
		t.Fatal(err)
	}
	if got := getReplyText(); got != "@be-worker and @fe-verifier " {
		t.Fatalf("expected Enter completion to insert '@fe-verifier ', got %q", got)
	}
	mu.Lock()
	promptCount := len(*prompts)
	mu.Unlock()
	if promptCount != 1 {
		t.Fatalf("Enter during @worker completion must not submit prompt yet (got %d prompts)", promptCount)
	}

	// 5. Append message text and press Enter to actually send to ACP.
	for _, ch := range "sync up" {
		if err := app.HandleKey(tern.Key{Name: string(ch), Text: string(ch)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.HandleKey(tern.Key{Name: "enter"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "completed reply submitted to ACP", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(*prompts) >= 2 && (*prompts)[len(*prompts)-1] == "@be-worker and @fe-verifier sync up"
	})
}

func TestSwarmScreenshotWorkspaceWhitelistAndTraversalGuard(t *testing.T) {
	brainRoot := t.TempDir()
	wsDir := t.TempDir()
	outsideDir := t.TempDir()
	const sid = "swarm-shot-ws-01"

	tinyPNG := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
		0x89, 0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE,
		0x42, 0x60, 0x82,
	}

	swarmDir := filepath.Join(brainRoot, sid, ".system_generated", "swarm")
	if err := os.MkdirAll(swarmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	brainShot := filepath.Join(brainRoot, "worker-1", "brain_shot.png")
	if err := os.MkdirAll(filepath.Dir(brainShot), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brainShot, tinyPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	wsShot := filepath.Join(wsDir, "docs", "ws_shot.png")
	if err := os.MkdirAll(filepath.Dir(wsShot), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wsShot, tinyPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	outsideShot := filepath.Join(outsideDir, "secret.png")
	if err := os.WriteFile(outsideShot, tinyPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a relative traversal path that attempts to climb out of wsDir into outsideDir.
	relEscape, err := filepath.Rel(wsDir, outsideShot)
	if err != nil {
		t.Fatal(err)
	}
	traversalPath := filepath.Join(wsDir, relEscape)

	lines := []string{
		"Screenshot: " + brainShot + " | Brain capture",
		"Screenshot: " + wsShot + " | Workspace absolute capture",
		"Screenshot: docs/ws_shot.png | Workspace relative capture",
		"Screenshot: " + outsideShot + " | Outside rejected",
		"Screenshot: " + traversalPath + " | Traversal rejected",
	}

	// If symlink creation is permitted in this environment, verify both:
	// 1. symlinks pointing outside the workspace are rejected via EvalSymlinks;
	// 2. symlinks inside the workspace pointing to non-image files (e.g. fake.png -> .env) are rejected!
	symlinkShot := filepath.Join(wsDir, "docs", "escape_link.png")
	if os.Symlink(outsideShot, symlinkShot) == nil {
		lines = append(lines, "Screenshot: "+symlinkShot+" | Symlink escape rejected")
	}
	envFile := filepath.Join(wsDir, ".env")
	if err := os.WriteFile(envFile, []byte("API_SECRET=top-secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeImgLink := filepath.Join(wsDir, "docs", "fake.png")
	if os.Symlink(envFile, fakeImgLink) == nil {
		lines = append(lines, "Screenshot: "+fakeImgLink+" | Symlink to non-image rejected")
	}

	if err := os.WriteFile(filepath.Join(swarmDir, "members.json"), []byte(`{
		"title": "Screenshot Whitelist Test",
		"members": {
			"worker-1": {"conversation_id":"worker-1","role":"worker","phase":"RUNNING","wake_mode":"working","killed":false}
		}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	postLine, err := json.Marshal(map[string]any{
		"seq":   1,
		"agent": "worker-1",
		"kind":  "",
		"text":  strings.Join(lines, "\n"),
		"time":  "2026-12-07 20:00:00",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(swarmDir, "board.jsonl"), append(postLine, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Without WorkspaceDir, backward-compatible SyncFromDisk allows ONLY brainRoots.
	var state ui.SwarmState
	if !state.SyncFromDisk(sid, t.TempDir(), []string{brainRoot}) {
		t.Fatal("expected initial SyncFromDisk to report changes")
	}
	if len(state.Screenshots) != 1 || state.Screenshots[0].Caption != "Brain capture" {
		t.Fatalf("expected only brainRoot screenshot without WorkspaceDir, got %+v", state.Screenshots)
	}

	// 2. With WorkspaceDir configured, SyncFromDiskWithWorkspace allows both brainRoots AND workspaceDir,
	// while still rejecting outside paths, `..` traversal, and escaping symlinks.
	if !state.SyncFromDiskWithWorkspace(sid, t.TempDir(), []string{brainRoot}, wsDir) {
		t.Fatal("expected SyncFromDiskWithWorkspace to rescan board when WorkspaceDir changes")
	}
	if len(state.Screenshots) != 3 {
		t.Fatalf("expected 3 safe screenshots (brain + workspace abs + workspace rel), got %d: %+v", len(state.Screenshots), state.Screenshots)
	}
	wantCaptions := map[string]bool{
		"Brain capture":              true,
		"Workspace absolute capture": true,
		"Workspace relative capture": true,
	}
	for _, sh := range state.Screenshots {
		if !wantCaptions[sh.Caption] {
			t.Fatalf("unexpected screenshot admitted: %+v", sh)
		}
	}
}

func propInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	default:
		return 0, false
	}
}

func nodeKey(n tern.Node) string {
	k, _ := n.Props["key"].(string)
	return k
}

func findNode(el tern.Element, pred func(tern.Node) bool) *tern.Node {
	var found *tern.Node
	walkNodes(el, func(n tern.Node) {
		if found == nil && pred(n) {
			cp := n
			found = &cp
		}
	})
	return found
}

func walkNodes(el tern.Element, fn func(tern.Node)) {
	if el == nil {
		return
	}
	n := el.Node()
	fn(n)
	for _, slot := range n.Slots {
		walkNodes(slot, fn)
	}
	for _, child := range n.Children {
		walkNodes(child, fn)
	}
}
