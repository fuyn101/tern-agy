package ui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

type recordedPromptReq struct {
	ID   any
	Text string
}

type controlledACPServer struct {
	mu       sync.Mutex
	send     func(any)
	prompts  []recordedPromptReq
	cancels  int
	promptCh chan recordedPromptReq
}

func newControlledACPApp(t *testing.T, home string) (*App, *controlledACPServer) {
	t.Helper()
	srv := &controlledACPServer{
		promptCh: make(chan recordedPromptReq, 16),
	}
	app := NewApp(context.Background(), Options{
		Cwd:     t.TempDir(),
		HomeDir: home,
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			clientInR, serverOutW := io.Pipe()
			serverInR, clientOutW := io.Pipe()
			var writeMu sync.Mutex
			send := func(v any) {
				b, _ := json.Marshal(v)
				writeMu.Lock()
				_, _ = serverOutW.Write(append(b, '\n'))
				writeMu.Unlock()
			}
			srv.mu.Lock()
			srv.send = send
			srv.mu.Unlock()

			go func() {
				defer serverOutW.Close()
				rd := bufio.NewReader(serverInR)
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
								"protocolVersion": 1,
								"agentInfo":       map[string]any{"name": "Antigravity", "version": "1.5.27"},
							},
						})
					case "session/new":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": "sess-steer-1"},
						})
					case "session/cancel":
						srv.mu.Lock()
						srv.cancels++
						srv.mu.Unlock()
					case "session/prompt":
						blocks, _ := params["prompt"].([]any)
						var txt string
						if len(blocks) > 0 {
							if last, ok := blocks[len(blocks)-1].(map[string]any); ok {
								txt, _ = last["text"].(string)
							}
						}
						req := recordedPromptReq{ID: id, Text: txt}
						srv.mu.Lock()
						srv.prompts = append(srv.prompts, req)
						srv.mu.Unlock()
						srv.promptCh <- req
					}
				}
			}()
			return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
		},
	})
	t.Cleanup(func() { app.Shutdown() })
	return app, srv
}

func (s *controlledACPServer) waitPrompt(t *testing.T, label string) recordedPromptReq {
	t.Helper()
	select {
	case req := <-s.promptCh:
		return req
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for session/prompt (%s)", label)
		return recordedPromptReq{}
	}
}

func (s *controlledACPServer) finishPrompt(id any, stopReason string) {
	s.mu.Lock()
	send := s.send
	s.mu.Unlock()
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  map[string]any{"stopReason": stopReason},
	})
}

func (s *controlledACPServer) failPrompt(id any, code int, message string) {
	s.mu.Lock()
	send := s.send
	s.mu.Unlock()
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
}

func (s *controlledACPServer) promptCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.prompts)
}

func (s *controlledACPServer) cancelCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancels
}

func nodeContainsText(n tern.Node, needle string) bool {
	for _, k := range []string{"text", "label", "value", "title"} {
		if s, ok := n.Props[k].(string); ok && strings.Contains(s, needle) {
			return true
		}
	}
	if spans, ok := n.Props["spans"].([]ui.Span); ok {
		for _, sp := range spans {
			if strings.Contains(sp.T, needle) {
				return true
			}
		}
	}
	for _, ch := range n.Children {
		if ch != nil && nodeContainsText(ch.Node(), needle) {
			return true
		}
	}
	return false
}

func TestSubagentSettledNotRegressedByStaleManageList(t *testing.T) {
	brainRoot := t.TempDir()
	parentID := "parent-settle-1"
	doneChildID := "child-settle-done"

	doneChildPath := writeTranscriptLines(t, brainRoot, doneChildID, []string{
		mustJSONLine(t, map[string]any{
			"step_index": 0,
			"source":     "SYSTEM",
			"type":       "SYSTEM_MESSAGE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:09:00Z",
			"content":    "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-11T05:09:00Z sender=" + parentID + " content=Inspect repo\n</SYSTEM_MESSAGE>",
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 1,
			"source":     "MODEL",
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:09:12Z",
			"model":      "gemini-4-neon",
			"content":    "Reported findings to the parent agent.",
		}),
	})

	writeTranscriptLines(t, brainRoot, parentID, []string{
		mustJSONLine(t, map[string]any{
			"step_index": 1,
			"source":     "MODEL",
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:59Z",
			"tool_calls": []map[string]any{
				{"name": "invoke_subagent", "args": map[string]any{"Role": `"Reviewer"`, "TypeName": `"research"`, "Prompt": `"Inspect repo"`}},
			},
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 2,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:09:00Z",
			"content":    fmt.Sprintf("Created the following subagent:\n{\"conversationId\":%q,\"logAbsoluteUri\":%q}", doneChildID, fileURI(doneChildPath)),
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 3,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:09:15Z",
			"content":    fmt.Sprintf("You have 1 active subagent(s):\n[{\"role\":\"Reviewer\",\"type\":\"research\",\"conversationId\":%q,\"transcript\":%q,\"state\":\"running\",\"stateDetail\":\"send_message: Messaged Parent Agent\",\"lastStepTime\":\"2026-12-11T05:09:12Z\"}]", doneChildID, fileURI(doneChildPath)),
		}),
	})

	app := NewApp(context.Background(), Options{Cwd: t.TempDir(), HomeDir: t.TempDir(), BrainRoots: []string{brainRoot}})
	defer app.Shutdown()

	app.mu.Lock()
	app.sessionID = parentID
	app.subagents.SyncFromDisk(parentID, "", []string{brainRoot}, nil, false)
	if len(app.subagents.Records) != 1 || app.subagents.Records[0].Status != "done" {
		t.Fatalf("expected settled child to stay done despite later manage_subagents wrapper timestamp, got %+v", app.subagents.Records)
	}
	view := app.BuildViewLocked()
	app.mu.Unlock()

	tray, ok := findElementByRole(regionElements(view.Dock), "omp.tray")
	if !ok {
		t.Fatal("expected omp.tray in dock")
	}
	if quiet, _ := tray.Props["quiet"].(bool); !quiet {
		t.Fatalf("expected quiet=true when all subagents are settled, got %#v", tray.Props["quiet"])
	}
	cards := findAllElementsByRole(regionElements(view.Dock), "omp.tray.card")
	if len(cards) != 1 {
		t.Fatalf("expected 1 tray card, got %d", len(cards))
	}
	if look, _ := cards[0].Props["look"].(bool); look {
		t.Fatalf("expected look=false on settled tray card, got %#v", cards[0].Props["look"])
	}
	if _, hasActions := cards[0].Props["actions"]; hasActions || len(cards[0].OnMenu) > 0 {
		t.Fatalf("expected no custom actions.menu on omp.tray.card, got props=%#v onMenu=%#v", cards[0].Props["actions"], cards[0].OnMenu)
	}

	// Active child with tool/message events should unquiet tray and enable look preview.
	app.mu.Lock()
	app.subagents.Records = append(app.subagents.Records, &SubagentRecord{
		ID:          "active-1",
		Ref:         "Active",
		DisplayName: "Active",
		Status:      "running",
		Task:        "Inspect README.md",
		Messages:    []SubagentMessage{{Kind: SubagentMsgTool, ToolName: "read_file"}},
	})
	activeView := app.BuildViewLocked()
	app.mu.Unlock()

	activeTray, ok := findElementByRole(regionElements(activeView.Dock), "omp.tray")
	if !ok {
		t.Fatal("expected omp.tray with active subagent")
	}
	if quiet, _ := activeTray.Props["quiet"].(bool); quiet {
		t.Fatalf("expected quiet=false when an active subagent exists")
	}
	for _, card := range findAllElementsByRole(regionElements(activeView.Dock), "omp.tray.card") {
		if ref, _ := card.Props["ref"].(string); ref == "Active" {
			if look, _ := card.Props["look"].(bool); !look {
				t.Fatalf("expected look=true for active tray card with events")
			}
		}
	}
}

func TestUpdateStepsPopulatesTodoHUDAndHidesRawToolRow(t *testing.T) {
	app := NewApp(context.Background(), Options{Cwd: t.TempDir(), HomeDir: t.TempDir()})
	defer app.Shutdown()

	now := time.Now()
	quotedSteps, err := json.Marshal([]map[string]any{
		{"title": "Check manifest", "status": "done"},
		{"title": "Verify HUD states", "status": "in_progress"},
		{"title": "Review pending row", "status": "pending"},
		{"title": "Skip optional step", "status": "skipped"},
		{"title": "Simulate failure", "status": "failed"},
	})
	if err != nil {
		t.Fatal(err)
	}

	app.mu.Lock()
	app.turns = []*ConversationTurn{{ID: "t1", User: &TurnItem{ID: "t1_u", Kind: ItemUser, Text: "show todos"}}}
	app.upsertToolCallLocked(acp.ToolCallPayload{
		ToolCallID: "tc_steps_1",
		Title:      "Run update_steps",
		Args:       map[string]any{"steps": string(quotedSteps)},
	}, now)
	hud, full := app.buildPlanNodesLocked()
	view := app.BuildViewLocked()
	app.mu.Unlock()

	if full != nil {
		t.Fatalf("expected ChecklistHUD popover mode instead of expanded plan_row, got %#v", full)
	}
	ck, ok := hud.(ui.Checklist)
	if !ok {
		t.Fatalf("expected ui.Checklist for omp.hud.todo, got %T", hud)
	}
	if ck.Mode != ui.ChecklistHUD {
		t.Fatalf("expected ChecklistHUD mode, got %v", ck.Mode)
	}
	if ck.OnActivate != nil {
		t.Fatal("expected nil OnActivate so Tern opens native .sf-ck-pop popover")
	}
	wantStatuses := []ui.TodoState{ui.TodoDone, ui.TodoActive, ui.TodoPending, ui.TodoDropped, ui.TodoBlocked}
	gotItems := ck.Phases[0].Items
	if len(gotItems) != len(wantStatuses) {
		t.Fatalf("expected %d todo items, got %d", len(wantStatuses), len(gotItems))
	}
	for i, want := range wantStatuses {
		if gotItems[i].Status != want {
			t.Fatalf("todo[%d] (%q) status = %v, want %v", i, gotItems[i].Text, gotItems[i].Status, want)
		}
	}

	activity, ok := findElementByRole(regionElements(view.Dock), "omp.hud.activity")
	if !ok {
		t.Fatal("expected omp.hud.activity row")
	}
	if gap, _ := activity.Props["gap"].(ui.Gap); gap != ui.GapSM {
		if gapStr := fmt.Sprint(activity.Props["gap"]); gapStr != string(ui.GapSM) {
			t.Fatalf("expected omp.hud.activity gap=%q, got %#v", ui.GapSM, activity.Props["gap"])
		}
	}
	for _, el := range regionElements(view.Main) {
		if nodeContainsText(el.Node(), "Run update_steps") {
			t.Fatal("expected raw update_steps tool row to be hidden from transcript Main")
		}
	}
}

func TestContextMeterSubagentOverrideSeedAndDipGuard(t *testing.T) {
	brainRoot := t.TempDir()
	parentID := "parent-ctx-1"
	writeTranscriptLines(t, brainRoot, parentID, []string{
		mustJSONLine(t, map[string]any{
			"step_index":        1,
			"source":            "MODEL",
			"type":              "PLANNER_RESPONSE",
			"status":            "DONE",
			"created_at":        "2026-12-11T05:10:00Z",
			"input_tokens":      120000,
			"cache_read_tokens": 80000,
		}),
	})

	app := NewApp(context.Background(), Options{Cwd: t.TempDir(), HomeDir: t.TempDir(), BrainRoots: []string{brainRoot}})
	defer app.Shutdown()

	app.mu.Lock()
	app.sessionID = parentID
	app.modelValue = "gemini-4-neon"
	app.subagents.SyncFromDisk(parentID, "", []string{brainRoot}, nil, false)
	app.applyParentTranscriptTelemetryLocked()
	used, win, subName := app.effectiveContextUsageLocked()
	if used != 200000 || win != 1_048_576 || subName != "" {
		app.mu.Unlock()
		t.Fatalf("expected seeded usage 200000 / 1048576 / '', got %d / %d / %q", used, win, subName)
	}

	// Mark a subagent active and simulate a leaked low usage_update frame.
	app.subagents.Records = []*SubagentRecord{{
		ID:            "sub-1",
		Ref:           "Reviewer",
		DisplayName:   "Reviewer",
		Status:        "running",
		ContextTokens: 42000,
	}}
	app.mu.Unlock()

	app.onSessionUpdate(acp.SessionUpdate{
		SessionID:   parentID,
		Kind:        acp.UpdateUsage,
		UsedTokens:  35000,
		ContextSize: 1_048_576,
	})

	app.mu.Lock()
	if app.usedTokens != 200000 {
		t.Fatalf("expected >50%% downward dip during active subagent to be ignored, got %d", app.usedTokens)
	}
	app.subagents.ViewingRef = "Reviewer"
	subUsed, subWin, viewedName := app.effectiveContextUsageLocked()
	if subUsed != 42000 || subWin != 1_048_576 || viewedName != "Reviewer" {
		t.Fatalf("expected viewed subagent context 42000 / 1048576 / Reviewer, got %d / %d / %q", subUsed, subWin, viewedName)
	}
	view := app.BuildViewLocked()
	app.mu.Unlock()

	ctxNode, ok := findElementByRole(regionElements(view.Dock), "omp.composer.context")
	if !ok {
		t.Fatal("expected omp.composer.context in dock")
	}
	if ctxNode.OnClick == nil {
		t.Fatal("expected omp.composer.context to expose click handler for context card")
	}
}

func TestQueuedMessagesPreferencesRoundTripAndPendingError(t *testing.T) {
	home := t.TempDir()
	settingsPath, err := acp.SettingsPath(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	seed := "{\n  \"unrelatedKey\": {\"keep\": true},\n  \"model\": \"gemini-4-neon\"\n}\n"
	if err := os.WriteFile(settingsPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := acp.SaveUserPreferences(home, acp.UserPreferences{QueuedMessages: "send-immediately"}); err != nil {
		t.Fatalf("save prefs: %v", err)
	}
	loaded, err := acp.LoadUserPreferences(home)
	if err != nil {
		t.Fatalf("load prefs: %v", err)
	}
	if !loaded.HasQueuedMessages || loaded.QueuedMessages != "send-immediately" {
		t.Fatalf("unexpected queuedMessages round-trip: %+v", loaded)
	}
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"unrelatedKey"`) || !strings.Contains(string(raw), `"keep": true`) {
		t.Fatalf("expected unrelated settings keys to be preserved, got:\n%s", string(raw))
	}

	if !acp.IsPromptBlockedByPendingRequestError(&acp.RPCError{Code: -32603, Message: "Session is waiting for a permission approval"}) {
		t.Fatal("expected RPC -32603 permission error to match")
	}
	if !acp.IsPromptBlockedByPendingRequestError(&acp.RPCError{Code: -32603, Message: "Can't add this prompt to session right now"}) {
		t.Fatal("expected RPC -32603 rejection message to match")
	}
	if acp.IsPromptBlockedByPendingRequestError(&acp.RPCError{Code: -32600, Message: "waiting for a permission"}) {
		t.Fatal("must ignore non--32603 error codes")
	}
	if acp.IsPromptBlockedByPendingRequestError(errors.New("network reset")) {
		t.Fatal("must ignore unrelated error")
	}
}

func TestMidTurnSteerHotHandoffAndQueueDeferral(t *testing.T) {
	app, srv := newControlledACPApp(t, t.TempDir())

	app.SubmitPrompt("turn one")
	req1 := srv.waitPrompt(t, "turn one")

	app.mu.Lock()
	activeTool := &ToolEntry{ID: "tool_1", Name: "run_command", Status: "in_progress", StartedAt: time.Now()}
	app.turns[0].Items = append(app.turns[0].Items, &TurnItem{ID: "it_tool_1", Kind: ItemTool, Tool: activeTool})
	app.mu.Unlock()

	// Alt+M in default queue mode sends Turn 2 immediately without cancelling Turn 1.
	app.SubmitPromptAlternate("steer two")
	req2 := srv.waitPrompt(t, "steer two")
	if req2.Text != "steer two" {
		t.Fatalf("expected steer two prompt, got %q", req2.Text)
	}
	if srv.cancelCount() != 0 {
		t.Fatalf("mid-turn steer must not call session/cancel, got %d", srv.cancelCount())
	}

	// Regular Enter buffers Turn 3 in the local queue.
	app.SubmitPrompt("queued three")

	// Returning end_turn for the superseded Turn 1 must keep the session running and Turn 1's tool open.
	srv.finishPrompt(req1.ID, "end_turn")
	waitForCondition(t, 2*time.Second, "turn 1 removed from inFlightPrompts", func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		return len(app.inFlightPrompts) == 1
	})

	app.mu.Lock()
	if !app.running {
		t.Fatal("expected app.running to stay true while steered Turn 2 is still in flight")
	}
	if activeTool.Status != "in_progress" {
		t.Fatalf("expected active tool to stay in_progress across RPC hot-handoff, got %q", activeTool.Status)
	}
	if len(app.queue) != 1 || app.queue[0].Text != "queued three" {
		t.Fatalf("expected queued three to stay queued until Turn 2 ends, got %+v", app.queue)
	}
	if len(app.turns) < 2 || app.turns[1].User == nil || !app.turns[1].User.Steered {
		t.Fatalf("expected Turn 2 user bubble tagged Steered=true, got %+v", app.turns)
	}
	view := app.BuildViewLocked()
	app.mu.Unlock()

	foundSteeredBadge := false
	for _, el := range regionElements(view.Main) {
		if nodeContainsText(el.Node(), "steered") {
			foundSteeredBadge = true
			break
		}
	}
	if !foundSteeredBadge {
		t.Fatal("expected steered badge in transcript view for steered Turn 2")
	}

	// Finishing Turn 2 finally dispatches queued Turn 3.
	srv.finishPrompt(req2.ID, "end_turn")
	req3 := srv.waitPrompt(t, "queued three")
	if req3.Text != "queued three" {
		t.Fatalf("expected queued three next, got %q", req3.Text)
	}
	srv.finishPrompt(req3.ID, "end_turn")
	waitForCondition(t, 2*time.Second, "all prompts finished", func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		return !app.running && len(app.inFlightPrompts) == 0
	})
}

func TestMidTurnSteerBufferedDuringPendingApprovalAndFlushedOrCleared(t *testing.T) {
	app, srv := newControlledACPApp(t, t.TempDir())

	app.SubmitPrompt("turn one")
	req1 := srv.waitPrompt(t, "turn one")

	replyCh := make(chan acp.PermissionOutcome, 1)
	app.mu.Lock()
	app.permQueue = append(app.permQueue, &pendingPermission{
		Req: acp.PermissionRequest{
			RequestID: "req_1",
			ToolCall:  acp.ToolCallPayload{ToolCallID: "perm_1", Title: "Allow tool"},
			Options:   []acp.PermissionOption{{OptionID: "allow", Kind: "allow_once", Name: "Allow"}},
		},
		ReplyCh: replyCh,
	})
	app.mu.Unlock()

	app.SubmitPromptAlternate("after perm steer")

	app.mu.Lock()
	if srv.promptCount() != 1 {
		t.Fatalf("must not fire concurrent session/prompt while approval is pending, got %d", srv.promptCount())
	}
	if len(app.queue) != 1 || app.queue[0].Text != "after perm steer" || !app.queue[0].SendWhenUnblocked {
		t.Fatalf("expected steer buffered at queue head with SendWhenUnblocked=true, got %+v", app.queue)
	}
	dockView := app.BuildViewLocked()
	app.mu.Unlock()

	foundBadge := false
	for _, el := range regionElements(dockView.Dock) {
		if nodeContainsText(el.Node(), "after approval") {
			foundBadge = true
			break
		}
	}
	if !foundBadge {
		t.Fatal("expected 'after approval' badge on queued pending steer")
	}

	// Resolving permission with approval flushes the buffered steer immediately.
	app.mu.Lock()
	app.resolvePermissionLocked(true, false, false)
	launches := app.dispatchPendingSteersLocked()
	app.mu.Unlock()
	app.launchPrompts(launches)

	req2 := srv.waitPrompt(t, "flushed steer")
	if req2.Text != "after perm steer" {
		t.Fatalf("expected flushed steer text, got %q", req2.Text)
	}

	// Cancelling a pending approval clears SendWhenUnblocked so nothing fires silently.
	replyCh2 := make(chan acp.PermissionOutcome, 1)
	app.mu.Lock()
	app.permQueue = append(app.permQueue, &pendingPermission{
		Req: acp.PermissionRequest{
			RequestID: "req_2",
			ToolCall:  acp.ToolCallPayload{ToolCallID: "perm_2", Title: "Allow second"},
			Options:   []acp.PermissionOption{{OptionID: "allow", Kind: "allow_once", Name: "Allow"}},
		},
		ReplyCh: replyCh2,
	})
	app.mu.Unlock()

	app.SubmitPromptAlternate("do not auto send after cancel")
	app.mu.Lock()
	app.resolvePermissionLocked(false, false, true)
	if len(app.queue) != 1 || app.queue[0].SendWhenUnblocked {
		t.Fatalf("expected SendWhenUnblocked cleared after cancel, got %+v", app.queue)
	}
	if launches := app.dispatchPendingSteersLocked(); len(launches) != 0 {
		t.Fatalf("expected zero auto-launched steers after cancel, got %d", len(launches))
	}
	app.mu.Unlock()

	srv.finishPrompt(req1.ID, "end_turn")
	srv.finishPrompt(req2.ID, "cancelled")
}

func TestMidTurnSteerRecoversFromRPC32603(t *testing.T) {
	app, srv := newControlledACPApp(t, t.TempDir())

	app.SubmitPrompt("turn one")
	req1 := srv.waitPrompt(t, "turn one")

	app.mu.Lock()
	app.pendingImages = []ImageAttachment{{ID: "img1", Name: "shot.png", Path: "shot.png"}}
	app.mu.Unlock()

	app.SubmitPromptAlternate("racy steer")
	req2 := srv.waitPrompt(t, "racy steer")
	srv.failPrompt(req2.ID, -32603, "Session is waiting for a permission answer")

	waitForCondition(t, 2*time.Second, "racy steer recovered to queue", func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		return len(app.queue) == 1 && app.queue[0].Text == "racy steer"
	})

	app.mu.Lock()
	if len(app.turns) != 1 {
		t.Fatalf("expected empty speculative steered turn to be removed, got %d turns", len(app.turns))
	}
	if len(app.queue[0].Images) != 1 || app.queue[0].Images[0].Name != "shot.png" {
		t.Fatalf("expected attached image preserved on -32603 rollback, got %+v", app.queue[0].Images)
	}
	if !app.running {
		t.Fatal("expected app.running to remain true while Turn 1 is still active")
	}
	app.queue = nil
	app.mu.Unlock()

	srv.finishPrompt(req1.ID, "end_turn")
}

func TestQueueHelpersSteerNowEmptyAltMUpRecallAndSlashCommand(t *testing.T) {
	home := t.TempDir()
	app, srv := newControlledACPApp(t, home)

	app.SubmitPrompt("turn one")
	req1 := srv.waitPrompt(t, "turn one")

	app.SubmitPrompt("first queued")
	app.SubmitPrompt("second queued")
	app.SubmitPrompt("third queued")

	// Empty composer + Up recalls the latest queued prompt into composer.
	if err := app.HandleKey(tern.Key{Name: "up"}); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	recalled := app.composer.String()
	qLen := len(app.queue)
	secondID := app.queue[1].ID
	app.composer.Reset()
	app.mu.Unlock()
	if recalled != "third queued" || qLen != 2 {
		t.Fatalf("expected Up to recall 'third queued' leaving 2 queued, got text=%q len=%d", recalled, qLen)
	}

	// Send now steers the targeted queued entry by ID.
	if !app.SteerQueuedByID(secondID) {
		t.Fatal("expected SteerQueuedByID to succeed")
	}
	req2 := srv.waitPrompt(t, "second queued")
	if req2.Text != "second queued" {
		t.Fatalf("expected 'second queued', got %q", req2.Text)
	}

	// Alt+M with empty composer steers the earliest remaining queued entry.
	if err := app.HandleKey(tern.Key{Name: "m", Alt: true}); err != nil {
		t.Fatal(err)
	}
	req3 := srv.waitPrompt(t, "first queued")
	if req3.Text != "first queued" {
		t.Fatalf("expected 'first queued', got %q", req3.Text)
	}

	// /queue switches mode in memory and persists it to settings.json.
	app.SubmitPrompt("/queue send-immediately")
	waitForCondition(t, 2*time.Second, "/queue persisted", func() bool {
		prefs, err := acp.LoadUserPreferences(home)
		return err == nil && prefs.HasQueuedMessages && prefs.QueuedMessages == "send-immediately"
	})
	app.mu.Lock()
	mode := app.queuedMessagesMode
	app.mu.Unlock()
	if mode != "send-immediately" {
		t.Fatalf("expected queuedMessagesMode=send-immediately, got %q", mode)
	}

	srv.finishPrompt(req1.ID, "end_turn")
	srv.finishPrompt(req2.ID, "end_turn")
	srv.finishPrompt(req3.ID, "end_turn")
}

func TestPlanPhasesGroupingExplicitPrefixAndFlat(t *testing.T) {
	// 1. Structured Roman-numeral prefixes auto-group into collapsible titled phases.
	phases, hasOpen := buildPlanPhases([]acp.PlanEntry{
		{Title: "I. Prepare Review Packet: Freeze inputs", Status: "done"},
		{Title: "I. Prepare Review Packet: Verify tables", Status: "done"},
		{Title: "II. Blind Reviews: Collect reports", Status: "done"},
		{Title: "III. Audit and Synthesis: Run forensic check", Status: "in_progress"},
		{Title: "III. Audit and Synthesis: Deliver summary", Status: "pending", Note: "after audit"},
	})
	if !hasOpen {
		t.Fatal("expected hasOpen=true")
	}
	if len(phases) != 3 {
		t.Fatalf("expected 3 inferred phases, got %d: %+v", len(phases), phases)
	}
	if !reflect.DeepEqual(phases[0].Title, ui.T("I. Prepare Review Packet")) || len(phases[0].Items) != 2 {
		t.Fatalf("unexpected phase 0: %+v", phases[0])
	}
	if !reflect.DeepEqual(phases[2].Items[0].Text, ui.T("Run forensic check")) || phases[2].Items[0].Status != ui.TodoActive {
		t.Fatalf("unexpected active phase item: %+v", phases[2].Items[0])
	}
	if !reflect.DeepEqual(phases[2].Items[1].Note, ui.T("after audit")) {
		t.Fatalf("expected item note preserved, got %+v", phases[2].Items[1].Note)
	}

	// 2. Truly flat steps collapse to one untitled phase so Tern drops the redundant header row.
	flat, flatOpen := buildPlanPhases([]acp.PlanEntry{
		{Title: "Inspect manifest", Status: "done"},
		{Title: "Run unit tests", Status: "in_progress"},
	})
	if !flatOpen || len(flat) != 1 || !reflect.DeepEqual(flat[0].Title, ui.Rich{}) || len(flat[0].Items) != 2 {
		t.Fatalf("unexpected flat phases: open=%v phases=%+v", flatOpen, flat)
	}
}

func TestOmpModelPickerGroupingOrchestratorLevelAndFuzzySearch(t *testing.T) {
	app := NewApp(context.Background(), Options{Cwd: t.TempDir(), HomeDir: t.TempDir()})
	defer app.Shutdown()

	app.mu.Lock()
	app.modelValue = "gemini-4-neon"
	app.modelLabel = "Gemini 4 Neon"
	app.effortValue = "medium"
	app.effortLabel = "Medium"
	app.configOpts = []acp.ConfigOption{
		{
			ID:           "model",
			CurrentValue: "gemini-4-neon",
			Options: []acp.ConfigChoice{
				{Value: "gemini-4-neon", Name: "Gemini 4 Neon"},
				{Value: "claude-opus-5-5", Name: "Claude Opus 5.5"},
				{Value: "gemini-pro-orchestrator-neon", Name: "Orchestrator (Neon)"},
				{Value: "gemini-pro-orchestrator", Name: "Orchestrator (Carbon)"},
			},
		},
		{
			ID:           "thought_level",
			CurrentValue: "medium",
			Options: []acp.ConfigChoice{
				{Value: "low", Name: "Low"},
				{Value: "medium", Name: "Medium"},
				{Value: "high", Name: "High"},
			},
		},
	}
	app.mu.Unlock()

	app.OpenConfigPicker("model", "Select Model", ui.IconCpu, "Search models…")

	app.mu.Lock()
	defer app.mu.Unlock()
	if app.picker == nil {
		t.Fatal("expected model picker to open")
	}
	node := app.buildPickerNodeLocked(app.picker).Node()
	if node.Props["anchor"] != "composer" || node.Props["density"] != "snug" || node.Props["search"] != "list" {
		t.Fatalf("expected omp composer drop-up props, got anchor=%v density=%v search=%v", node.Props["anchor"], node.Props["density"], node.Props["search"])
	}
	lvl, ok := node.Props["level"].(map[string]any)
	if !ok || lvl["value"] != "medium" || lvl["disabled"] != nil {
		t.Fatalf("expected enabled thinking level slider at medium, got %#v", node.Props["level"])
	}

	var pickedLevel string
	app.picker.OnLevel = func(v string) { pickedLevel = v }
	closeMenu, cb := app.picker.HandleKey(tern.Key{Name: "right"})
	if closeMenu || cb == nil {
		t.Fatalf("expected right arrow to step thinking level without closing picker")
	}
	cb()
	if pickedLevel != "high" {
		t.Fatalf("expected thinking level stepped to high, got %q", pickedLevel)
	}

	// Highlighting Orchestrator (index 1 after sorting Gemini -> Orchestrator -> Claude) disables the slider cleanly.
	if app.picker.Items[1].Group != "orchestrator" || app.picker.Items[1].Label != "Orchestrator · Neon" {
		t.Fatalf("expected grouped Orchestrator · Neon second, got %+v", app.picker.Items[1])
	}
	if len(app.picker.Items[1].BadgeChips) == 0 || app.picker.Items[1].BadgeChips[0].Text != "multi-agent" {
		t.Fatalf("expected multi-agent badge chip on Orchestrator row, got %+v", app.picker.Items[1].BadgeChips)
	}
	if app.picker.Items[1].Facts["ctx"] != int64(1_048_576) {
		t.Fatalf("expected 1M context fact on Orchestrator row, got %#v", app.picker.Items[1].Facts)
	}
	app.picker.Sel = 1
	orchNode := app.buildPickerNodeLocked(app.picker).Node()
	orchLvl, ok := orchNode.Props["level"].(map[string]any)
	if !ok || orchLvl["disabled"] == nil || orchLvl["value"] != "auto" {
		t.Fatalf("expected auto/disabled thinking bar while hovering Orchestrator, got %#v", orchNode.Props["level"])
	}

	// Subsequence fuzzy search matches abbreviated model inputs.
	app.picker.FilterBuf.Set("g4n")
	vis := app.picker.VisibleIndices()
	if len(vis) != 1 || app.picker.Items[vis[0]].ID != "gemini-4-neon" {
		t.Fatalf("expected fuzzy query 'g4n' to match gemini-4-neon, got %v", vis)
	}
	app.picker.FilterBuf.Set("orchc")
	vis = app.picker.VisibleIndices()
	if len(vis) == 0 || app.picker.Items[vis[0]].ID != "gemini-pro-orchestrator" {
		t.Fatalf("expected fuzzy query 'orchc' to rank Orchestrator (Carbon) first, got %v", vis)
	}
}

func TestPickerTabsCycleOnTabKey(t *testing.T) {
	fCnt, aCnt := 1, 2
	m := &PickerMenu{
		Tabs: []ui.Tab{
			{ID: "folder", Label: ui.T("Current folder"), Count: &fCnt},
			{ID: "all", Label: ui.T("All projects"), Count: &aCnt},
		},
		ActiveTab: "folder",
		Items: []PickerChoice{
			{ID: "s1", Tab: "folder", Label: "Local"},
			{ID: "s2", Tab: "other", Label: "Other"},
		},
	}
	if vis := m.VisibleIndices(); len(vis) != 1 || vis[0] != 0 {
		t.Fatalf("expected only folder item initially, got %v", vis)
	}
	m.HandleKey(tern.Key{Name: "tab"})
	if m.ActiveTab != "all" || len(m.VisibleIndices()) != 2 {
		t.Fatalf("expected Tab to switch to all projects showing 2 items, got tab=%q vis=%v", m.ActiveTab, m.VisibleIndices())
	}
}

func TestQuotaCacheComposerSegAndModelPickerColumns(t *testing.T) {
	payload := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[` +
		`{"name":"Gemini Models","description":"Models within this group: Gemini 4 Neon, Orchestrator (Neon)","buckets":[` +
		`{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.58,"reset_time":"2026-12-17T05:36:11Z"},` +
		`{"id":"gemini-5h","window":"5h","remaining_fraction":0.97,"reset_time":"2026-12-11T07:21:06Z"}]},` +
		`{"name":"Claude and GPT models","description":"Models within this group: Claude Opus 5.5","buckets":[` +
		`{"id":"3p-weekly","window":"weekly","remaining_fraction":1.0},` +
		`{"id":"3p-5h","window":"5h","remaining_fraction":0.18}]}` +
		`]}}}`

	var calls int
	var callMu sync.Mutex
	app := NewApp(context.Background(), Options{
		Cwd:     t.TempDir(),
		HomeDir: t.TempDir(),
		RunAgyCLI: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if strings.Join(args, " ") == "usage --json" {
				callMu.Lock()
				calls++
				callMu.Unlock()
				return []byte(payload), nil
			}
			return nil, errors.New("unexpected cli command")
		},
	})
	defer app.Shutdown()

	app.mu.Lock()
	app.sessionID = "sess-quota-1"
	app.modelValue = "gemini-pro-orchestrator-neon"
	app.modelLabel = "Orchestrator (Neon)"
	app.configOpts = []acp.ConfigOption{{
		ID:           "model",
		CurrentValue: "gemini-pro-orchestrator-neon",
		Options: []acp.ConfigChoice{
			{Value: "gemini-4-neon", Name: "Gemini 4 Neon"},
			{Value: "gemini-pro-orchestrator-neon", Name: "Orchestrator (Neon)"},
			{Value: "claude-opus-5-5", Name: "Claude Opus 5.5"},
		},
	}}
	app.mu.Unlock()

	// Opening the model picker triggers async refresh and updates open picker columns in place.
	app.OpenConfigPicker("model", "Select Model", ui.IconCpu, "Search models…")
	waitForCondition(t, 2*time.Second, "quota cache populated and picker columns refreshed", func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		return app.latestUsage != nil && app.picker != nil && len(app.picker.Columns) == 3
	})

	// Cooldown skips an immediate second automatic refresh.
	app.RefreshQuotaCacheAsync(false)
	callMu.Lock()
	gotCalls := calls
	callMu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("expected quotaCacheTTL to coalesce repeat refresh to 1 call, got %d", gotCalls)
	}

	app.mu.Lock()
	// Selected model (Orchestrator · Neon) stays preserved across live item rebuild.
	if sel := app.picker.selectedIDLocked(app.picker.VisibleIndices()); sel != "gemini-pro-orchestrator-neon" {
		t.Fatalf("expected selection preserved on Orchestrator after quota update, got %q", sel)
	}
	factsByID := make(map[string]map[string]any, len(app.picker.Items))
	for _, it := range app.picker.Items {
		factsByID[it.ID] = it.Facts
	}
	if !reflect.DeepEqual(factsByID["gemini-pro-orchestrator-neon"]["q5h"], ui.Spans(ui.Span{T: "97%", S: "muted"})) ||
		!reflect.DeepEqual(factsByID["gemini-pro-orchestrator-neon"]["qwk"], ui.Spans(ui.Span{T: "58%", S: "muted"})) {
		t.Fatalf("unexpected Orchestrator quota facts: %#v", factsByID["gemini-pro-orchestrator-neon"])
	}
	if !reflect.DeepEqual(factsByID["claude-opus-5-5"]["q5h"], ui.Spans(ui.Span{T: "18%", S: "warning"})) ||
		!reflect.DeepEqual(factsByID["claude-opus-5-5"]["qwk"], ui.Spans(ui.Span{T: "100%", S: "muted"})) {
		t.Fatalf("unexpected Claude quota facts: %#v", factsByID["claude-opus-5-5"])
	}

	// Composer footer right-side segment reflects active model's pool and warning/error tones.
	orchSeg, ok := app.buildComposerQuotaSegLocked().(ui.Seg)
	if !ok || orchSeg.Side != "right" || orchSeg.Text != "5h 97% · wk 58%" || orchSeg.Tone != "" {
		t.Fatalf("unexpected Orchestrator composer quota seg: %#v", orchSeg)
	}
	if !strings.Contains(orchSeg.Title, "Gemini Models") || !strings.Contains(orchSeg.Title, "Claude and GPT models") {
		t.Fatalf("expected both quota groups in tooltip, got %q", orchSeg.Title)
	}
	app.modelValue = "claude-opus-5-5"
	app.modelLabel = "Claude Opus 5.5"
	claudeSeg, ok := app.buildComposerQuotaSegLocked().(ui.Seg)
	if !ok || claudeSeg.Text != "5h 18% · wk 100%" || claudeSeg.Tone != ui.ToneWarning {
		t.Fatalf("unexpected Claude composer quota seg: %#v", claudeSeg)
	}
	app.latestUsage.Groups[1].Buckets[1].RemainingFraction = 0.05
	lowSeg := app.buildComposerQuotaSegLocked().(ui.Seg)
	if lowSeg.Tone != ui.ToneError {
		t.Fatalf("expected error tone below 10%%, got %q", lowSeg.Tone)
	}
	app.mu.Unlock()
}

func TestOrchestrationToolsManageSubagentsSendMessageAndDefine(t *testing.T) {
	brainRoot := t.TempDir()
	parentID := "parent-orch-1"
	cid1 := "068967b1-b667-4ae4-aa7c-e7a4678ad352"

	childPath := writeTranscriptLines(t, brainRoot, cid1, []string{
		mustJSONLine(t, map[string]any{
			"step_index": 0,
			"source":     "SYSTEM",
			"type":       "SYSTEM_MESSAGE",
			"status":     "DONE",
			"created_at": "2026-12-11T06:00:00Z",
			"content":    "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-11T06:00:00Z sender=" + parentID + " content=Inspect go.mod\n</SYSTEM_MESSAGE>",
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 1,
			"source":     "MODEL",
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": "2026-12-11T06:00:08Z",
			"content":    "Checked go.mod",
		}),
	})
	writeTranscriptLines(t, brainRoot, parentID, []string{
		mustJSONLine(t, map[string]any{
			"step_index": 1,
			"source":     "MODEL",
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:59:59Z",
			"tool_calls": []map[string]any{
				{"name": "invoke_subagent", "args": map[string]any{"Role": `"Project Config Analyst"`, "TypeName": `"research"`, "Prompt": `"Inspect go.mod"`}},
			},
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 2,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T06:00:00Z",
			"content":    fmt.Sprintf("Created the following subagent:\n{\"conversationId\":%q,\"logAbsoluteUri\":%q}", cid1, fileURI(childPath)),
		}),
	})

	app := NewApp(context.Background(), Options{Cwd: t.TempDir(), HomeDir: t.TempDir(), BrainRoots: []string{brainRoot}})
	defer app.Shutdown()

	now := time.Now()
	app.mu.Lock()
	app.sessionID = parentID
	app.turns = []*ConversationTurn{{ID: "t1", User: &TurnItem{ID: "t1_u", Kind: ItemUser, Text: "steer"}}}

	// 1. Thought -> silent manage_subagents(list) -> Thought must stay clean (hiding Run manage_subagents)
	// and coalesce surrounding thoughts cleanly while collapsed.
	app.turns[0].Items = append(app.turns[0].Items, &TurnItem{ID: "th1", Kind: ItemThought, Text: "Checking worker status."})
	listOut := fmt.Sprintf("You have 1 active subagent(s):\n[{\"role\":\"Project Config Analyst\",\"type\":\"research\",\"conversationId\":%q,\"state\":\"running\",\"stateDetail\":\"send_message: Messaged Parent Agent\"}]", cid1)
	app.upsertToolCallLocked(acp.ToolCallPayload{
		ToolCallID: "tc_manage_list",
		Title:      "Run manage_subagents",
		Status:     "in_progress",
	}, now)
	app.upsertToolCallLocked(acp.ToolCallPayload{
		ToolCallID: "tc_manage_list",
		Status:     "completed",
		Content:    []acp.ToolContent{{Type: "content", Content: &acp.TextPayload{Type: "text", Text: listOut}}},
	}, now.Add(time.Second))
	app.turns[0].Items = append(app.turns[0].Items, &TurnItem{ID: "th2", Kind: ItemThought, Text: "All workers done."})

	// 2. manage_subagents(kill) keeps kind/targets across argless completion update and resolves UUID -> role name.
	app.upsertToolCallLocked(acp.ToolCallPayload{
		ToolCallID: "tc_manage_kill",
		Name:       "manage_subagents",
		Status:     "in_progress",
		Args:       map[string]any{"Action": `"kill"`, "ConversationIds": []any{cid1}},
	}, now)
	app.upsertToolCallLocked(acp.ToolCallPayload{
		ToolCallID: "tc_manage_kill",
		Status:     "completed",
	}, now.Add(time.Second))

	// 3. send_message resolves recipient conversation ID -> display name and summarizes message.
	app.upsertToolCallLocked(acp.ToolCallPayload{
		ToolCallID: "tc_send_msg",
		Name:       "send_message",
		Status:     "completed",
		Args:       map[string]any{"Recipient": `"` + cid1 + `"`, "Message": `"Please double-check go.mod"`},
	}, now)

	// 4. define_subagent renders concise agent definition row.
	app.upsertToolCallLocked(acp.ToolCallPayload{
		ToolCallID: "tc_def_sub",
		Name:       "define_subagent",
		Status:     "completed",
		Args:       map[string]any{"Name": `"schema-auditor"`, "Description": `"Audits ACP schemas"`},
	}, now)

	collapsedView := app.BuildViewLocked()
	app.mu.Unlock()

	for _, el := range regionElements(collapsedView.Main) {
		n := el.Node()
		if nodeContainsText(n, "Run manage_subagents") {
			t.Fatal("must never fall back to raw 'Run manage_subagents'")
		}
		if nodeContainsText(n, "Subagents") {
			t.Fatal("silent manage_subagents(list) should be hidden when not expanded")
		}
	}
	mainText := strings.Builder{}
	for _, el := range regionElements(collapsedView.Main) {
		collectPlainText(&mainText, el.Node())
	}
	joined := mainText.String()
	for _, want := range []string{"Stop subagent", "Project Config Analyst", "Message", "Define agent", "schema-auditor"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in main view, got: %s", want, joined)
		}
	}

	// Expanding with Ctrl+O reveals structured Subagents status table instead of raw JSON.
	app.mu.Lock()
	app.expandAll = true
	app.bumpViewCacheLocked()
	expandedView := app.BuildViewLocked()
	app.mu.Unlock()

	expandedPlain := tern.Plain(expandedView, 120)
	if !strings.Contains(expandedPlain, "Subagents") || !strings.Contains(expandedPlain, "reported to parent") {
		t.Fatalf("expected expanded manage_subagents(list) to render Subagents table with resolved 'reported to parent', got:\n%s", expandedPlain)
	}
}

func TestShowContextCardDeduplicatesConsecutiveAndUsesEffectiveUsage(t *testing.T) {
	app := NewApp(context.Background(), Options{Cwd: t.TempDir(), HomeDir: t.TempDir()})
	defer app.Shutdown()

	app.mu.Lock()
	app.modelValue = "gemini-4-neon"
	app.modelLabel = "Gemini 4 Neon"
	app.subagents.ParentContextTokens = 236533
	app.mu.Unlock()

	app.ShowContextCard()
	app.ShowContextCard()

	app.mu.Lock()
	view := app.BuildViewLocked()
	noticeCount := 0
	for _, turn := range app.turns {
		for _, it := range turn.Items {
			if it.Kind == ItemNotice {
				noticeCount++
			}
		}
	}
	app.mu.Unlock()

	if noticeCount != 1 {
		t.Fatalf("expected consecutive ShowContextCard calls to update single notice card in place, got %d", noticeCount)
	}
	foundEffective := false
	for _, el := range regionElements(view.Main) {
		if nodeContainsText(el.Node(), "236,533 / 1,048,576 tokens") {
			foundEffective = true
			break
		}
	}
	if !foundEffective {
		t.Fatal("expected ShowContextCard to display effective seeded context 236,533 / 1,048,576 tokens")
	}
}

func collectPlainText(b *strings.Builder, n tern.Node) {
	for _, k := range []string{"text", "label", "value", "title", "target", "meta"} {
		switch v := n.Props[k].(type) {
		case string:
			b.WriteString(v)
			b.WriteByte(' ')
		case ui.Rich:
			b.WriteString(v.String())
			b.WriteByte(' ')
		case []ui.Rich:
			for _, r := range v {
				b.WriteString(r.String())
				b.WriteByte(' ')
			}
		case []ui.Span:
			for _, sp := range v {
				b.WriteString(sp.T)
			}
			b.WriteByte(' ')
		}
	}
	if tblRows, ok := n.Props["rows"].([]ui.TableRow); ok {
		for _, r := range tblRows {
			for _, c := range r.Cells {
				switch cv := c.(type) {
				case ui.Rich:
					b.WriteString(cv.String())
				case ui.BadgeCell:
					b.WriteString(cv.Text)
				}
				b.WriteByte(' ')
			}
		}
	}
	for _, slot := range n.Slots {
		if slot != nil {
			collectPlainText(b, slot.Node())
		}
	}
	for _, ch := range n.Children {
		if ch != nil {
			collectPlainText(b, ch.Node())
		}
	}
}

func TestDockRegionMountsActivityTrayAndComposerDirectly(t *testing.T) {
	app := NewApp(context.Background(), Options{Cwd: t.TempDir(), HomeDir: t.TempDir()})
	defer app.Shutdown()

	app.mu.Lock()
	app.subagents.Records = []*SubagentRecord{{
		ID:          "sub-direct-1",
		Ref:         "Reviewer",
		DisplayName: "Reviewer",
		Status:      "done",
	}}
	view := app.BuildViewLocked()
	app.mu.Unlock()

	roots := regionElements(view.Dock)
	var roles []string
	for _, el := range roots {
		if r, _ := el.Node().Props["role"].(string); r != "" {
			roles = append(roles, r)
		}
	}
	want := []string{"omp.hud.activity", "omp.tray", "omp.editor"}
	if !reflect.DeepEqual(roles, want) {
		t.Fatalf("expected direct dock children roles %v (no dock.wrap), got %v", want, roles)
	}
}

func TestBypassPermissionsToggleAutoApprovesAndRestartsBackend(t *testing.T) {
	var mu sync.Mutex
	var seenSkip []bool
	var resumedIDs []string

	app := NewApp(context.Background(), Options{
		Cwd:     t.TempDir(),
		HomeDir: t.TempDir(),
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			mu.Lock()
			seenSkip = append(seenSkip, cfg.SkipPermissions)
			mu.Unlock()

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
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "Antigravity", "version": "1.5.27"}}})
					case "session/new":
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": "sess-bypass-1"}})
					case "session/resume":
						sid, _ := params["sessionId"].(string)
						mu.Lock()
						resumedIDs = append(resumedIDs, sid)
						mu.Unlock()
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": sid}})
					case "session/close", "session/set_config_option", "session/set_mode":
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
					}
				}
			}()
			return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
		},
	})
	defer app.Shutdown()

	if _, _, err := app.ensureSession(context.Background()); err != nil {
		t.Fatalf("ensureSession: %v", err)
	}

	// Queue a pending permission request, then enable bypass via `/mode bypass`.
	replyCh := make(chan acp.PermissionOutcome, 1)
	app.mu.Lock()
	app.permQueue = append(app.permQueue, &pendingPermission{
		Req: acp.PermissionRequest{
			RequestID: "p1",
			ToolCall:  acp.ToolCallPayload{ToolCallID: "tc1", Title: "Run cmd"},
			Options:   []acp.PermissionOption{{OptionID: "allow_once", Kind: "allow_once", Name: "Allow"}},
		},
		ReplyCh: replyCh,
	})
	app.mu.Unlock()

	app.SetOptionByUser("mode", "bypass")

	select {
	case out := <-replyCh:
		if out.Outcome != "selected" || out.OptionID != "allow_once" {
			t.Fatalf("expected queued permission auto-approved, got %+v", out)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for queued permission auto-approval")
	}

	// Restart banner must appear while live backend lacks --dangerously-skip-permissions.
	app.mu.Lock()
	if !app.needsBypassRestartLocked() {
		t.Fatal("expected needsBypassRestartLocked=true before restarting backend")
	}
	viewBefore := app.BuildViewLocked()
	app.mu.Unlock()
	if _, ok := findElementByRole(regionElements(viewBefore.Dock), "tagy.bypass.restart"); !ok {
		t.Fatal("expected tagy.bypass.restart banner in dock before backend restart")
	}

	// Restarting backend launches a fresh client with SkipPermissions=true and resumes sess-bypass-1.
	if err := app.RestartBackendForPermissions(); err != nil {
		t.Fatalf("RestartBackendForPermissions: %v", err)
	}

	mu.Lock()
	gotSkip := slices.Clone(seenSkip)
	gotResumed := slices.Clone(resumedIDs)
	mu.Unlock()
	if !reflect.DeepEqual(gotSkip, []bool{false, true}) {
		t.Fatalf("expected backend SkipPermissions sequence [false true], got %v", gotSkip)
	}
	if !reflect.DeepEqual(gotResumed, []string{"sess-bypass-1"}) {
		t.Fatalf("expected session/resume for sess-bypass-1, got %v", gotResumed)
	}

	app.mu.Lock()
	if app.needsBypassRestartLocked() {
		t.Fatal("expected needsBypassRestartLocked=false after restart")
	}
	modeChoices := app.buildConfigChoicesLocked("mode")
	app.mu.Unlock()
	if len(modeChoices) == 0 || modeChoices[len(modeChoices)-1].ID != bypassPermissionsModeID || !modeChoices[len(modeChoices)-1].Current {
		t.Fatalf("expected current bypass-permissions entry in mode picker, got %+v", modeChoices)
	}

	// Shift+Tab (CycleMode) exits bypass safely and prompts to restart to restore backend checks.
	app.CycleMode()
	app.mu.Lock()
	exited := !app.skipPerms && app.needsBypassRestartLocked()
	app.mu.Unlock()
	if !exited {
		t.Fatal("expected CycleMode to exit bypass and request backend restart")
	}
}
