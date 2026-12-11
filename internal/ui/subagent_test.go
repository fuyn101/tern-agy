package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

func writeTranscriptLines(t *testing.T, brainRoot, convID string, lines []string) string {
	t.Helper()
	dir := filepath.Join(brainRoot, convID, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir transcript dir: %v", err)
	}
	p := filepath.Join(dir, "transcript.jsonl")
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	return p
}

func fileURI(path string) string {
	slashed := filepath.ToSlash(path)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return "file://" + slashed
}

func regionElements(el tern.Element) []tern.Element {
	if el == nil {
		return nil
	}
	if ns, ok := el.(tern.Nodes); ok {
		return ns
	}
	return []tern.Element{el}
}

func findElementByRole(els []tern.Element, role string) (tern.Node, bool) {
	for _, el := range els {
		if el == nil {
			continue
		}
		n := el.Node()
		if r, _ := n.Props["role"].(string); r == role {
			return n, true
		}
		if found, ok := findElementByRole(n.Children, role); ok {
			return found, true
		}
	}
	return tern.Node{}, false
}

func findAllElementsByRole(els []tern.Element, role string) []tern.Node {
	var out []tern.Node
	for _, el := range els {
		if el == nil {
			continue
		}
		n := el.Node()
		if r, _ := n.Props["role"].(string); r == role {
			out = append(out, n)
		}
		out = append(out, findAllElementsByRole(n.Children, role)...)
	}
	return out
}

func mustJSONLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json line: %v", err)
	}
	return string(b)
}

func TestSubagentTranscriptSyncAndIdentityMigration(t *testing.T) {
	brainRoot := t.TempDir()
	parentID := "parent-conv-1"
	childDoneID := "1a7087d7-4f9e-443e-8374-768f5a61f43f"
	childRunID := "855b12f7-7f4b-488b-afaf-47734654daad"

	childDonePath := writeTranscriptLines(t, brainRoot, childDoneID, []string{
		mustJSONLine(t, map[string]any{
			"step_index": 0,
			"source":     "SYSTEM",
			"type":       "SYSTEM_MESSAGE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:45Z",
			"content":    "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-11T05:08:45Z sender=" + parentID + " priority=MESSAGE_PRIORITY_HIGH content=List top-level files\n</SYSTEM_MESSAGE>",
		}),
		mustJSONLine(t, map[string]any{
			"step_index":        1,
			"source":            "MODEL",
			"type":              "PLANNER_RESPONSE",
			"status":            "DONE",
			"created_at":        "2026-12-11T05:08:45Z",
			"model":             "gemini-4-hydrogen-high",
			"input_tokens":      6000,
			"cache_read_tokens": 0,
			"output_tokens":     150,
			"thinking":          "Inspect files in parallel.",
			"tool_calls": []map[string]any{
				{"name": "read_file", "args": map[string]any{"Path": `"E:\\tern-agy\\README.md"`}},
				{"name": "run_command", "args": map[string]any{"CommandLine": `"ls -la"`, "toolSummary": `"List workspace items"`}},
			},
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 2,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:46Z",
			"content":    "Created At: 2026-12-11T13:08:46+08:00\nCompleted At: 2026-12-11T13:08:47+08:00\n# tern-agy readme",
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 3,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:47Z",
			"content":    "Created At: 2026-12-11T13:08:47+08:00\nCompleted At: 2026-12-11T13:08:51+08:00\nCommand exited with code 0.\n\nREADME.md\ngo.mod",
		}),
		mustJSONLine(t, map[string]any{
			"step_index":        4,
			"source":            "MODEL",
			"type":              "PLANNER_RESPONSE",
			"status":            "DONE",
			"created_at":        "2026-12-11T05:08:52Z",
			"model":             "gemini-4-hydrogen-high",
			"input_tokens":      2000,
			"cache_read_tokens": 5000,
			"output_tokens":     200,
			"tool_calls": []map[string]any{
				{"name": "send_message", "args": map[string]any{"Message": `"Top-level files: README.md, go.mod"`, "Recipient": `"` + parentID + `"`}},
			},
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 5,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:53Z",
			"content":    "Created At: 2026-12-11T13:08:53+08:00\nCompleted At: 2026-12-11T13:08:53+08:00\nMessage sent.",
		}),
		mustJSONLine(t, map[string]any{
			"step_index":        6,
			"source":            "MODEL",
			"type":              "PLANNER_RESPONSE",
			"status":            "DONE",
			"created_at":        "2026-12-11T05:08:54Z",
			"model":             "gemini-4-hydrogen-high",
			"input_tokens":      1000,
			"cache_read_tokens": 6000,
			"output_tokens":     50,
			"content":           "Reported files to parent.",
		}),
	})

	childRunPath := writeTranscriptLines(t, brainRoot, childRunID, []string{
		mustJSONLine(t, map[string]any{
			"step_index": 0,
			"source":     "SYSTEM",
			"type":       "SYSTEM_MESSAGE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:45Z",
			"content":    "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-11T05:08:45Z sender=" + parentID + " content=Check git status\n</SYSTEM_MESSAGE>",
		}),
		mustJSONLine(t, map[string]any{
			"step_index":   1,
			"source":       "MODEL",
			"type":         "PLANNER_RESPONSE",
			"status":       "DONE",
			"created_at":   "2026-12-11T05:08:46Z",
			"model":        "gemini-4-hydrogen-high",
			"input_tokens": 4000,
			"tool_calls": []map[string]any{
				{"name": "run_command", "args": map[string]any{"CommandLine": `"git status"`, "toolSummary": `"Check git status"`}},
			},
		}),
	})

	outsideFile := filepath.Join(t.TempDir(), "escape.jsonl")
	_ = os.WriteFile(outsideFile, []byte(`{"step_index":0}`), 0o600)

	writeTranscriptLines(t, brainRoot, parentID, []string{
		mustJSONLine(t, map[string]any{
			"step_index": 1,
			"source":     "MODEL",
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:44Z",
			"tool_calls": []map[string]any{
				{"name": "invoke_subagent", "args": map[string]any{"Role": `"Workspace Explorer"`, "TypeName": `"research"`, "Prompt": `"List top-level files"`}},
				{"name": "invoke_subagent", "args": map[string]any{"Role": `"Workspace Explorer"`, "TypeName": `"research"`, "Prompt": `"Check git status"`}},
			},
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 2,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:45Z",
			"content":    fmt.Sprintf("Created At: 2026-12-11T13:08:44+08:00\nCompleted At: 2026-12-11T13:08:45+08:00\nCreated the following subagent:\n{\n  \"conversationId\": %q,\n  \"logAbsoluteUri\": %q\n}", childDoneID, fileURI(childDonePath)),
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 3,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:45Z",
			"content":    fmt.Sprintf("Created At: 2026-12-11T13:08:45+08:00\nCompleted At: 2026-12-11T13:08:45+08:00\nCreated the following subagent:\n{\n  \"conversationId\": %q,\n  \"logAbsoluteUri\": %q\n}", childRunID, fileURI(outsideFile)),
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 4,
			"source":     "SYSTEM",
			"type":       "SYSTEM_MESSAGE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:53Z",
			"content":    "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-11T05:08:53Z sender=" + childDoneID + " content=Top-level files: README.md, go.mod\n</SYSTEM_MESSAGE>",
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 5,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:48Z",
			"content":    fmt.Sprintf("You have 2 active subagent(s):\n[{\"role\":\"Workspace Explorer\",\"type\":\"research\",\"conversationId\":%q,\"transcript\":%q,\"state\":\"waiting_for_input\",\"stateDetail\":\"run_command: Check git status\",\"lastStepTime\":\"2026-12-11T05:08:47Z\"}]", childRunID, fileURI(childRunPath)),
		}),
	})

	st := newSubagentState()
	// Pre-observe first call before conversationId lands to assert sticky Ref migration.
	preEntry := &ToolEntry{
		ID:           "call_1",
		Name:         "invoke_subagent",
		SubagentRole: "Workspace Explorer",
		SubagentType: "research",
		Status:       "in_progress",
	}
	st.ObserveToolCall(preEntry, acp.ToolCallPayload{Args: map[string]any{"Prompt": "List top-level files"}}, nil, time.Now())
	if len(st.Records) != 1 || st.Records[0].Ref != "Workspace Explorer" {
		t.Fatalf("expected initial Ref 'Workspace Explorer', got %+v", st.Records)
	}
	st.ViewingRef = "Workspace Explorer"

	if !st.SyncFromDisk(parentID, "", []string{brainRoot}, nil, false) {
		t.Fatal("expected SyncFromDisk to report change")
	}
	if len(st.Records) != 2 {
		t.Fatalf("expected 2 merged subagents, got %d", len(st.Records))
	}
	// Running agent must sort ahead of done agent.
	if st.Records[0].ConversationID != childRunID || st.Records[0].Status != "running" {
		t.Fatalf("expected running subagent first, got id=%s status=%s", st.Records[0].ConversationID, st.Records[0].Status)
	}
	if !strings.Contains(st.Records[0].DoingLine, "Waiting approval") {
		t.Fatalf("expected waiting_for_input hint in DoingLine, got %q", st.Records[0].DoingLine)
	}
	if st.Records[0].Ref != "Workspace Explorer #2" {
		t.Fatalf("expected second duplicate role to get '#2', got %q", st.Records[0].Ref)
	}

	doneRec := st.Records[1]
	if doneRec.ConversationID != childDoneID || doneRec.Status != "done" {
		t.Fatalf("expected done subagent second, got id=%s status=%s", doneRec.ConversationID, doneRec.Status)
	}
	if doneRec.Ref != "Workspace Explorer" || st.ViewingRef != "Workspace Explorer" {
		t.Fatalf("expected sticky Ref preserved across ID migration, got ref=%q viewing=%q", doneRec.Ref, st.ViewingRef)
	}
	if doneRec.ToolCount != 3 {
		t.Fatalf("expected 3 tool calls parsed, got %d", doneRec.ToolCount)
	}
	if doneRec.TotalTokens != 20400 {
		t.Fatalf("expected cumulative 20400 tokens, got %d", doneRec.TotalTokens)
	}
	// Verify both parallel tool calls paired with their respective GENERIC results (no slice-reallocation drift).
	var readOut, cmdOut string
	for _, m := range doneRec.Messages {
		if m.Kind == SubagentMsgTool && m.ToolName == "read_file" {
			readOut = m.Output
		}
		if m.Kind == SubagentMsgTool && m.ToolName == "run_command" {
			cmdOut = m.Output
		}
	}
	if !strings.Contains(readOut, "tern-agy readme") {
		t.Fatalf("expected read_file paired output, got %q", readOut)
	}
	if !strings.Contains(cmdOut, "README.md") {
		t.Fatalf("expected run_command paired output, got %q", cmdOut)
	}
	// Verify outside-brain URI was rejected by sanitizeBrainTranscriptPath.
	if sanitizeBrainTranscriptPath(fileURI(outsideFile), []string{brainRoot}) != "" {
		t.Fatal("expected transcript path outside brainRoots to be rejected")
	}
}

func TestSubagentTrayPeekOpenTapeAndDismiss(t *testing.T) {
	brainRoot := t.TempDir()
	parentID := "parent-ui-1"
	childID := "child-ui-1"

	childPath := writeTranscriptLines(t, brainRoot, childID, []string{
		mustJSONLine(t, map[string]any{
			"step_index": 0,
			"source":     "SYSTEM",
			"type":       "SYSTEM_MESSAGE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:45Z",
			"content":    "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-11T05:08:45Z sender=" + parentID + " content=Audit styles.css\n</SYSTEM_MESSAGE>",
		}),
		mustJSONLine(t, map[string]any{
			"step_index":   1,
			"source":       "MODEL",
			"type":         "PLANNER_RESPONSE",
			"status":       "DONE",
			"created_at":   "2026-12-11T05:08:46Z",
			"model":        "gemini-4-neon",
			"input_tokens": 5000,
			"thinking":     "Checking CSS scoping rules.",
			"tool_calls": []map[string]any{
				{"name": "read_file", "args": map[string]any{"Path": filepath.Join(t.TempDir(), "styles.css")}},
			},
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 2,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:47Z",
			"content":    "Created At: 2026-12-11T13:08:46+08:00\nCompleted At: 2026-12-11T13:08:48+08:00\n/* ok */",
		}),
		mustJSONLine(t, map[string]any{
			"step_index":    3,
			"source":        "MODEL",
			"type":          "PLANNER_RESPONSE",
			"status":        "DONE",
			"created_at":    "2026-12-11T05:08:49Z",
			"model":         "gemini-4-neon",
			"output_tokens": 120,
			"content":       "Audit complete.",
		}),
	})
	writeTranscriptLines(t, brainRoot, parentID, []string{
		mustJSONLine(t, map[string]any{
			"step_index": 1,
			"source":     "MODEL",
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:44Z",
			"tool_calls": []map[string]any{
				{"name": "invoke_subagent", "args": map[string]any{"Role": `"CSS Auditor"`, "TypeName": `"research"`, "Prompt": `"Audit styles.css"`}},
			},
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 2,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:45Z",
			"content":    fmt.Sprintf("Created the following subagent:\n{\"conversationId\":%q,\"logAbsoluteUri\":%q}", childID, fileURI(childPath)),
		}),
	})

	app := NewApp(context.Background(), Options{
		Cwd:        t.TempDir(),
		BrainRoots: []string{brainRoot},
	})
	app.mu.Lock()
	app.sessionID = parentID
	app.upsertToolCallLocked(acp.ToolCallPayload{
		ToolCallID: "tc_sub_1",
		Name:       "invoke_subagent",
		Status:     "completed",
		Args:       map[string]any{"Role": "CSS Auditor", "TypeName": "research", "Prompt": "Audit styles.css"},
		Content: []acp.ToolContent{{
			Type:    "content",
			Content: &acp.TextPayload{Type: "text", Text: fmt.Sprintf("Created the following subagent:\n{\"conversationId\":%q}", childID)},
		}},
	}, time.Now())
	app.mu.Unlock()

	view := app.SnapshotView()
	wrap := regionElements(view.Dock)[0].Node()
	actIdx, trayIdx := -1, -1
	for i, ch := range wrap.Children {
		role, _ := ch.Node().Props["role"].(string)
		if role == "omp.hud.activity" {
			actIdx = i
		}
		if role == "omp.tray" {
			trayIdx = i
		}
	}
	if actIdx < 0 || trayIdx != actIdx+1 {
		t.Fatalf("expected omp.tray right after omp.hud.activity, got actIdx=%d trayIdx=%d", actIdx, trayIdx)
	}
	trayNode := wrap.Children[trayIdx].Node()
	if quiet, _ := trayNode.Props["quiet"].(bool); !quiet {
		t.Fatalf("expected quiet=true for settled tray, got %+v", trayNode.Props)
	}
	cards := findAllElementsByRole(trayNode.Children, "omp.tray.card")
	if len(cards) != 1 || cards[0].Props["ref"] != "CSS Auditor" || cards[0].Props["status"] != "done" {
		t.Fatalf("unexpected tray cards: %+v", cards)
	}
	if _, ok := findElementByRole(cards[0].Children, "omp.tray.tools"); !ok {
		t.Fatal("expected omp.tray.tools counter inside tray card")
	}

	// Trigger tray.peek and confirm omp.tray.peek renders event rows.
	trayNode.Handlers.OnAction["tray.peek"](&tern.Action{Act: "tray.peek", Value: "CSS Auditor"})
	viewPeek := app.SnapshotView()
	peekNode, ok := findElementByRole(regionElements(viewPeek.Dock), "omp.tray.peek")
	if !ok || peekNode.Props["ref"] != "CSS Auditor" {
		t.Fatalf("expected omp.tray.peek for CSS Auditor, got ok=%v props=%+v", ok, peekNode.Props)
	}
	if evs := findAllElementsByRole(peekNode.Children, "omp.tray.ev"); len(evs) == 0 {
		t.Fatal("expected omp.tray.ev rows inside peek tail")
	}

	// Trigger tray.open and verify Main shows read-only subagent view while sessionID stays parentID.
	trayNode.Handlers.OnAction["tray.open"](&tern.Action{Act: "tray.open", Value: "CSS Auditor"})
	if app.SessionID() != parentID {
		t.Fatalf("expected parent sessionID preserved, got %q", app.SessionID())
	}
	viewOpen := app.SnapshotView()
	if _, ok := findElementByRole(regionElements(viewOpen.Main), "tagy.subagent.head"); !ok {
		t.Fatal("expected tagy.subagent.head in Main while viewing subagent")
	}
	agentLabel, ok := findElementByRole(regionElements(viewOpen.Dock), "omp.composer.agent")
	if !ok || agentLabel.Props["text"] != "CSS Auditor" {
		t.Fatalf("expected omp.composer.agent matching card ref 'CSS Auditor', got ok=%v props=%+v", ok, agentLabel.Props)
	}

	// Clicking omp.composer.exit returns to parent transcript.
	exitBtn, ok := findElementByRole(regionElements(viewOpen.Dock), "omp.composer.exit")
	if !ok || exitBtn.Handlers.OnClick == nil {
		t.Fatal("expected omp.composer.exit button with OnClick handler")
	}
	exitBtn.Handlers.OnClick(&tern.Action{Act: "click"})
	viewBack := app.SnapshotView()
	if _, ok := findElementByRole(regionElements(viewBack.Main), "tagy.subagent.head"); ok {
		t.Fatal("expected exit action to return to main session transcript")
	}

	// Trigger Work Tape overlay via fleet.tape=on.
	trayNode.Handlers.OnAction["fleet.tape"](&tern.Action{Act: "fleet.tape", Value: "on"})
	viewTape := app.SnapshotView()
	layerSlice := regionElements(viewTape.Layer)
	if _, ok := findElementByRole(layerSlice, "omp.overlay.tape"); !ok {
		t.Fatal("expected omp.overlay.tape modal overlay")
	}
	spans := findAllElementsByRole(layerSlice, "omp.tape.span")
	if len(spans) != 1 {
		t.Fatalf("expected 1 omp.tape.span, got %d", len(spans))
	}
	if tgt, ok := spans[0].Props["target"].(map[string]any); !ok || tgt["kind"] != "file" {
		t.Fatalf("expected file door target on read_file tape span, got %+v", spans[0].Props["target"])
	}
	// Esc closes Tape overlay.
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatalf("HandleKey escape: %v", err)
	}
	if app.SnapshotView().Layer != nil {
		t.Fatal("expected Esc to close Work Tape overlay")
	}

	// Dismissing the settled card keeps omp.tray mounted with hidden=true.
	trayNode.Handlers.OnAction["tray.dismiss"](&tern.Action{Act: "tray.dismiss", Value: "CSS Auditor"})
	viewDismissed := app.SnapshotView()
	hiddenTray, ok := findElementByRole(regionElements(viewDismissed.Dock), "omp.tray")
	if !ok {
		t.Fatal("expected dismissed omp.tray to remain mounted with hidden=true")
	}
	if hidden, _ := hiddenTray.Props["hidden"].(bool); !hidden {
		t.Fatalf("expected hidden=true on empty mounted tray, got %+v", hiddenTray.Props)
	}

	// Verify inline ui.Agent card exposes click-to-open and avoids raw Created payload.
	agentNode := findAllElementsByKind(regionElements(viewBack.Main), tern.KindAgent)
	if len(agentNode) != 1 || agentNode[0].Handlers.OnClick == nil {
		t.Fatalf("expected clickable inline ui.Agent card, got %d nodes", len(agentNode))
	}
	agentNode[0].Handlers.OnClick(&tern.Action{Act: "click"})
	if _, ok := findElementByRole(regionElements(app.SnapshotView().Main), "tagy.subagent.head"); !ok {
		t.Fatal("expected clicking inline ui.Agent card to open read-only transcript view")
	}
}

func findAllElementsByKind(els []tern.Element, kind string) []tern.Node {
	var out []tern.Node
	for _, el := range els {
		if el == nil {
			continue
		}
		n := el.Node()
		if n.Kind == kind {
			out = append(out, n)
		}
		out = append(out, findAllElementsByKind(n.Children, kind)...)
	}
	return out
}

func TestSwarmWorkerMergedIntoSubagentTrayAndKillCommand(t *testing.T) {
	brainRoot := t.TempDir()
	parentID := "parent-sw-1"
	killedID := "killed-sub-1"
	writeTranscriptLines(t, brainRoot, parentID, []string{
		mustJSONLine(t, map[string]any{
			"step_index": 1,
			"source":     "MODEL",
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:44Z",
			"tool_calls": []map[string]any{
				{"name": "invoke_subagent", "args": map[string]any{"Role": `"Temp Worker"`, "TypeName": `"self"`}},
			},
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 2,
			"source":     "MODEL",
			"type":       "GENERIC",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:45Z",
			"content":    fmt.Sprintf("Created the following subagent:\n{\"conversationId\":%q}", killedID),
		}),
		mustJSONLine(t, map[string]any{
			"step_index": 3,
			"source":     "MODEL",
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": "2026-12-11T05:08:49Z",
			"tool_calls": []map[string]any{
				{"name": "manage_subagents", "args": map[string]any{"Action": `"kill"`, "ConversationIds": fmt.Sprintf("[%q]", killedID)}},
			},
		}),
	})

	sw := newSwarmState()
	sw.Members = []SwarmMember{
		{Name: "coordinator", Role: "coordinator", Status: "working"},
		{Name: "builder", Role: "worker", ConversationID: "sw-builder-1", Status: "working", Task: "Compile binary", Model: "gemini-4-neon"},
	}

	st := newSubagentState()
	st.SyncFromDisk(parentID, "", []string{brainRoot}, &sw, true)
	if len(st.Records) != 2 {
		t.Fatalf("expected 2 tray records (builder + Temp Worker, excluding coordinator), got %d", len(st.Records))
	}
	if st.Records[0].DisplayName != "@builder" || st.Records[0].Status != "running" {
		t.Fatalf("expected running @builder first, got %+v", st.Records[0])
	}
	if st.Records[1].DisplayName != "Temp Worker" || st.Records[1].Status != "stopped" {
		t.Fatalf("expected killed Temp Worker stopped second, got %+v", st.Records[1])
	}
	if st.Dismiss("@builder") {
		t.Fatal("must not dismiss an active running subagent")
	}
	if !st.Dismiss("Temp Worker") {
		t.Fatal("expected settled Temp Worker to dismiss cleanly")
	}
	if vis := st.VisibleRecords(); len(vis) != 1 || vis[0].DisplayName != "@builder" {
		t.Fatalf("unexpected visible records after dismiss: %+v", vis)
	}
}

func TestSubagentMenuItemUsesExpectedTone(t *testing.T) {
	if subagentTrayTone("failed") != ui.ToneError || subagentTrayTone("running") != ui.ToneAccent || subagentTrayTone("done") != ui.ToneSuccess {
		t.Fatal("unexpected tray tone mapping")
	}
}
