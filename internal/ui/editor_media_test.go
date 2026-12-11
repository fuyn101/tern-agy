package ui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
	"github.com/stencil-hq/tern-sdk/go/tern"
	ternui "github.com/stencil-hq/tern-sdk/go/tern/ui"
)

func makeSolidPNG(t *testing.T, w, h int, c color.RGBA) []byte {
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

// makeOversizedGradientPNG generates a valid uncompressed PNG strictly larger
// than minBytes with smooth gradients resembling a large desktop screenshot.
func makeOversizedGradientPNG(t *testing.T, w, h, minBytes int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		rowOff := y * img.Stride
		g := byte((y * 255) / max(1, h-1))
		for x := range w {
			off := rowOff + x*4
			img.Pix[off] = byte((x * 255) / max(1, w-1))
			img.Pix[off+1] = g
			img.Pix[off+2] = byte(((x + y) * 127) / max(1, w+h-2))
			img.Pix[off+3] = 0xFF
		}
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode gradient: %v", err)
	}
	if buf.Len() <= minBytes {
		t.Fatalf("generated gradient PNG is %d bytes, want > %d", buf.Len(), minBytes)
	}
	return buf.Bytes()
}

// makeNoisyPNG generates a high-entropy PNG that forces both JPEG quality
// step-down and proportional downscaling under tight byte budgets.
func makeNoisyPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var state uint32 = 0x12345678
	for i := 0; i < len(img.Pix); i += 4 {
		state = state*1664525 + 1013904223
		img.Pix[i] = byte(state >> 24)
		state = state*1664525 + 1013904223
		img.Pix[i+1] = byte(state >> 24)
		state = state*1664525 + 1013904223
		img.Pix[i+2] = byte(state >> 24)
		img.Pix[i+3] = 0xFF
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode noisy: %v", err)
	}
	return buf.Bytes()
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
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

func findAnyElementByKey(el tern.Element, key string) tern.Element {
	if el == nil {
		return nil
	}
	switch n := el.(type) {
	case ternui.Col:
		if n.Key == key {
			return n
		}
		for _, c := range n.Children {
			if hit := findAnyElementByKey(c, key); hit != nil {
				return hit
			}
		}
	case ternui.Row:
		if n.Key == key {
			return n
		}
		for _, c := range n.Children {
			if hit := findAnyElementByKey(c, key); hit != nil {
				return hit
			}
		}
	case ternui.Card:
		if n.Key == key {
			return n
		}
		for _, c := range n.Children {
			if hit := findAnyElementByKey(c, key); hit != nil {
				return hit
			}
		}
	case ternui.Tool:
		if n.Key == key {
			return n
		}
		for _, c := range n.Children {
			if hit := findAnyElementByKey(c, key); hit != nil {
				return hit
			}
		}
	case ternui.Icon:
		if n.Key == key {
			return n
		}
	case ternui.Text:
		if n.Key == key {
			return n
		}
	case ternui.Image:
		if n.Key == key {
			return n
		}
	case ternui.Md:
		if n.Key == key {
			return n
		}
	}
	return nil
}

func collectImagesInElement(el tern.Element) []ternui.Image {
	if el == nil {
		return nil
	}
	var out []ternui.Image
	switch n := el.(type) {
	case ternui.Image:
		out = append(out, n)
	case ternui.Col:
		for _, c := range n.Children {
			out = append(out, collectImagesInElement(c)...)
		}
	case ternui.Row:
		for _, c := range n.Children {
			out = append(out, collectImagesInElement(c)...)
		}
	case ternui.Card:
		for _, c := range n.Children {
			out = append(out, collectImagesInElement(c)...)
		}
	case ternui.Tool:
		for _, c := range n.Children {
			out = append(out, collectImagesInElement(c)...)
		}
	}
	return out
}

func TestEditorMediaBangQueueAndSendToAI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	backendCalls := 0
	app := NewApp(ctx, Options{
		Cwd:     t.TempDir(),
		HomeDir: t.TempDir(),
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			backendCalls++
			return nil, context.Canceled
		},
	})
	defer app.Shutdown()

	// 1. Submitting !<cmd> while a turn is running enqueues it as IsBang without
	// consuming pendingImages or invoking the LLM backend.
	firstTurn := &ConversationTurn{
		ID:   "t1",
		User: &TurnItem{ID: "t1_u", Kind: ItemUser, Text: "busy turn"},
	}
	app.mu.Lock()
	app.turns = []*ConversationTurn{firstTurn}
	app.running = true
	app.pendingImages = []ImageAttachment{{ID: "att_1", Name: "keep.png", Path: "keep.png"}}
	app.mu.Unlock()

	app.SubmitPrompt("!echo bang-queued-ok")

	app.mu.Lock()
	if len(app.queue) != 1 || !app.queue[0].IsBang || app.queue[0].Text != "!echo bang-queued-ok" {
		t.Fatalf("unexpected queue after bang submit while running: %+v", app.queue)
	}
	if len(app.pendingImages) != 1 {
		t.Fatalf("queued bang command must not consume pendingImages, got %d", len(app.pendingImages))
	}
	app.mu.Unlock()

	// 2. Completing the active turn dequeues the IsBang entry and dispatches
	// RunBangShellCommand instead of executeTurn.
	app.finishPromptLocked(promptLaunch{Turn: firstTurn}, &acp.PromptResult{StopReason: "end_turn"}, nil, 50*time.Millisecond)

	waitForCondition(t, 8*time.Second, "queued bang command completion", func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		if len(app.turns) < 2 || len(app.turns[1].Items) == 0 || app.turns[1].Items[0].Tool == nil {
			return false
		}
		st := app.turns[1].Items[0].Tool.Status
		return st == "completed" || st == "failed"
	})

	if backendCalls != 0 {
		t.Fatalf("queued bang command must not invoke ACP backend, got %d calls", backendCalls)
	}

	app.mu.Lock()
	bangTool := app.turns[1].Items[0].Tool
	if !strings.HasSuffix(bangTool.ID, "_bang") {
		t.Fatalf("expected _bang tool ID, got %q", bangTool.ID)
	}
	if !strings.Contains(bangTool.cleanOutputText(), "bang-queued-ok") {
		t.Fatalf("expected bang output to contain bang-queued-ok, got %q", bangTool.cleanOutputText())
	}

	// 3. Completed bang card exposes both Copy and Send to AI; non-bang or
	// in-progress bang cards must not expose Send to AI.
	completedCard := app.buildToolCardLocked("bang_done", bangTool).(ternui.Tool)
	runningBang := &ToolEntry{ID: "t9_bang", Name: "run_command", Kind: "execute", Command: "echo hi", Status: "in_progress"}
	runningCard := app.buildToolCardLocked("bang_run", runningBang).(ternui.Tool)
	normalTool := &ToolEntry{ID: "call_1", Name: "run_command", Kind: "execute", Command: "echo hi", Output: "hi", Status: "completed"}
	normalCard := app.buildToolCardLocked("normal_done", normalTool).(ternui.Tool)
	app.mu.Unlock()

	var toolIDs []string
	for _, act := range completedCard.Tools {
		toolIDs = append(toolIDs, act.ID)
	}
	if !slices.Contains(toolIDs, "copy") || !slices.Contains(toolIDs, "send_to_ai") {
		t.Fatalf("completed bang card tools = %v, want copy and send_to_ai", toolIDs)
	}
	if _, ok := runningCard.OnAction["send_to_ai"]; ok {
		t.Fatal("in-progress bang card must not expose send_to_ai")
	}
	if _, ok := normalCard.OnAction["send_to_ai"]; ok {
		t.Fatal("non-bang tool card must not expose send_to_ai")
	}

	// 4. Clicking Send to AI prefills composer cleanly, requests focus, and pushes a toast.
	sendFn := completedCard.OnAction["send_to_ai"]
	if sendFn == nil {
		t.Fatal("expected send_to_ai OnAction handler")
	}
	sendFn(nil)

	app.mu.Lock()
	gotDraft := app.composer.String()
	gotFocus := app.forceFocus
	var lastToast string
	if len(app.toasts) > 0 {
		lastToast = app.toasts[len(app.toasts)-1].Message
	}
	app.mu.Unlock()

	if !strings.HasPrefix(gotDraft, "Output of `!echo bang-queued-ok`:\n```\n") || !strings.Contains(gotDraft, "bang-queued-ok") || !strings.HasSuffix(gotDraft, "\n```\n\n") {
		t.Fatalf("unexpected Send to AI composer prefill: %q", gotDraft)
	}
	if !gotFocus {
		t.Fatal("expected Send to AI to request composer focus")
	}
	if lastToast == "" {
		t.Fatal("expected toast hint after Send to AI")
	}

	// Verify fence escalation when command output itself contains triple backticks.
	fenced := formatBangOutputForAI("cat snippet.md", "```go\nfmt.Println()\n```", nil)
	if !strings.Contains(fenced, "````\n```go") {
		t.Fatalf("expected 4-backtick fence for output containing triple backticks, got %q", fenced)
	}
}

func TestEditorMediaAtFileGitIgnoreAddDirsQuotesAndLargeToast(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	base := t.TempDir()
	ws := filepath.Join(base, "repo")
	extraDir := filepath.Join(base, "shared-lib")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{
		filepath.Join(ws, "My Docs"),
		filepath.Join(ws, "secret_dir"),
		filepath.Join(extraDir, "sub"),
		outsideDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Initialize a real git repo in ws with .gitignore.
	if _, err := pathutil.RunHiddenOutput(ctx, ws, "git", "init"); err != nil {
		t.Skipf("git not available: %v", err)
	}
	write := func(p, content string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(ws, ".gitignore"), "ignored.log\nsecret_dir/\n")
	write(filepath.Join(ws, "main.go"), "package main\n")
	write(filepath.Join(ws, "untracked.txt"), "hello\n")
	write(filepath.Join(ws, "ignored.log"), "secret log\n")
	write(filepath.Join(ws, "secret_dir", "hidden.txt"), "secret\n")
	write(filepath.Join(ws, "My Docs", "design spec.md"), "# Spec\n")
	write(filepath.Join(extraDir, "notes.md"), "shared notes\n")
	write(filepath.Join(extraDir, "sub", "team plan.md"), "team plan\n")
	write(filepath.Join(outsideDir, "secret.env"), "TOKEN=1\n")
	_ = os.Symlink(filepath.Join(outsideDir, "secret.env"), filepath.Join(ws, "escape.env"))

	// 1. Git-aware WorkspaceFiles indexing respects .gitignore, indexes AddDirs,
	// and auto-quotes paths containing spaces.
	var wf WorkspaceFiles
	ready := make(chan struct{}, 2)
	_ = wf.MatchInRoots(ws, []string{extraDir}, "@", func() {
		select {
		case ready <- struct{}{}:
		default:
		}
	})
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WorkspaceFiles.MatchInRoots scan")
	}

	allItems := wf.MatchInRoots(ws, []string{extraDir}, "@", nil)
	labels := make([]string, 0, len(allItems))
	for _, it := range allItems {
		labels = append(labels, it.Label)
	}
	if slices.Contains(labels, "ignored.log") || slices.Contains(labels, "secret_dir/hidden.txt") {
		t.Fatalf(".gitignore entries leaked into index: %v", labels)
	}
	if !slices.Contains(labels, "main.go") || !slices.Contains(labels, "untracked.txt") {
		t.Fatalf("expected tracked/untracked files in index, got %v", labels)
	}

	spaceMatches := wf.MatchInRoots(ws, []string{extraDir}, `@"My Do`, nil)
	if len(spaceMatches) == 0 || spaceMatches[0].Label != "My Docs/design spec.md" {
		t.Fatalf("expected space path match for @\"My Do, got %+v", spaceMatches)
	}
	if spaceMatches[0].Replacement != `@"My Docs/design spec.md" ` {
		t.Fatalf("expected auto-quoted replacement, got %q", spaceMatches[0].Replacement)
	}

	extraMatches := wf.MatchInRoots(ws, []string{extraDir}, "@team plan", nil)
	if len(extraMatches) == 0 || extraMatches[0].Hint != "add-dir" || extraMatches[0].Replacement != `@"shared-lib/sub/team plan.md" ` {
		t.Fatalf("expected AddDirs quoted match, got %+v", extraMatches)
	}

	// Non-git folder falls back cleanly to WalkDir.
	nonGitDir := filepath.Join(base, "plain-dir")
	if err := os.MkdirAll(filepath.Join(nonGitDir, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(nonGitDir, "hello.txt"), "hi\n")
	write(filepath.Join(nonGitDir, "node_modules", "skip.js"), "skip\n")
	var plainWF WorkspaceFiles
	plainReady := make(chan struct{}, 1)
	_ = plainWF.Match(nonGitDir, "@", func() { plainReady <- struct{}{} })
	select {
	case <-plainReady:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out scanning non-git folder")
	}
	plainItems := plainWF.Match(nonGitDir, "@", nil)
	if len(plainItems) != 1 || plainItems[0].Label != "hello.txt" {
		t.Fatalf("unexpected non-git WalkDir matches: %+v", plainItems)
	}

	// 2. Composer.Decor(), ActiveToken(), and ReplaceActiveToken() support quoted @paths.
	var comp Composer
	comp.Set(`🚀 @"My Docs/design spec.md" and @'My Docs/design spec.md' ok`)
	decors := comp.Decor()
	if len(decors) != 2 {
		t.Fatalf("expected 2 quoted @path decor spans, got %+v", decors)
	}
	// "🚀 " is 3 UTF-16 units -> @"My Docs/design spec.md" has length 25 -> [3, 28)
	if decors[0].From != 3 || decors[0].To != 28 || decors[0].S != "path accent" {
		t.Fatalf("first quoted decor = %+v, want [3,28) path accent", decors[0])
	}
	// " and " is 5 units -> [33, 58)
	if decors[1].From != 33 || decors[1].To != 58 || decors[1].S != "path accent" {
		t.Fatalf("second quoted decor = %+v, want [33,58) path accent", decors[1])
	}

	comp.Set(`check @"My Do`)
	tok, start := comp.ActiveToken()
	if tok != `@"My Do` || start != 6 {
		t.Fatalf("ActiveToken = (%q, %d), want (@\"My Do, 6)", tok, start)
	}
	comp.ReplaceActiveToken(`@"My Docs/design spec.md" `)
	if comp.String() != `check @"My Docs/design spec.md" ` {
		t.Fatalf("after ReplaceActiveToken got %q", comp.String())
	}

	// 3. ResolveAtMentionsInRoots resolves quoted spaces + AddDirs while blocking escapes.
	prompt := fmt.Sprintf(`see @"My Docs/design spec.md" @'shared-lib/sub/team plan.md' @notes.md @"../outside/secret.env" @escape.env @%s`, filepath.Join(outsideDir, "secret.env"))
	resolved := ResolveAtMentionsInRoots(ws, []string{extraDir}, prompt)
	var basenames []string
	for _, p := range resolved {
		basenames = append(basenames, filepath.Base(p))
	}
	if len(resolved) != 3 || !slices.Contains(basenames, "design spec.md") || !slices.Contains(basenames, "team plan.md") || !slices.Contains(basenames, "notes.md") {
		t.Fatalf("ResolveAtMentionsInRoots returned %v, want [design spec.md, team plan.md, notes.md]", resolved)
	}
	// Backward-compatible ResolveAtMentions still resolves quoted space paths in cwd only.
	cwdOnly := ResolveAtMentions(ws, `see @"My Docs/design spec.md" @notes.md`)
	if len(cwdOnly) != 1 || filepath.Base(cwdOnly[0]) != "design spec.md" {
		t.Fatalf("ResolveAtMentions returned %v, want only design spec.md", cwdOnly)
	}

	// 4. Non-image @file exceeding 128 KiB is skipped from inline embedding and
	// surfaces a non-intrusive info toast during executeTurn.
	largePath := filepath.Join(ws, "huge.txt")
	write(largePath, strings.Repeat("a", maxEmbeddedFileBytes+4096))
	blocks, skipped, _ := buildPromptBlocksWithRoots(ws, nil, "inspect @main.go and @huge.txt", nil)
	if len(skipped) != 1 || skipped[0] != "huge.txt" {
		t.Fatalf("skippedLarge = %v, want [huge.txt]", skipped)
	}
	hasMainResource := false
	hasHugeResource := false
	for _, blk := range blocks {
		if blk.Type == "resource" && blk.Resource != nil {
			if strings.HasSuffix(blk.Resource.URI, "/main.go") {
				hasMainResource = true
			}
			if strings.HasSuffix(blk.Resource.URI, "/huge.txt") {
				hasHugeResource = true
			}
		}
	}
	if !hasMainResource || hasHugeResource {
		t.Fatalf("unexpected embedded blocks: main=%v huge=%v", hasMainResource, hasHugeResource)
	}

	// End-to-end toast verification via fake ACP client.
	startFakeACP := func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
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
				switch method {
				case "initialize":
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1}})
				case "session/new":
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": "s-large"}})
				case "session/prompt":
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
				}
			}
		}()
		return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
	}
	app := NewApp(ctx, Options{
		Cwd:          ws,
		HomeDir:      t.TempDir(),
		StartBackend: startFakeACP,
	})
	defer app.Shutdown()

	app.SubmitPrompt("analyze @huge.txt")
	waitForCondition(t, 3*time.Second, "large file toast and turn completion", func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		return !app.running && len(app.turns) == 1 && app.turns[0].Footer != nil
	})
	app.mu.Lock()
	foundLargeToast := false
	for _, toast := range app.toasts {
		if strings.Contains(toast.Message, "huge.txt") && strings.Contains(toast.Message, "128 KB") {
			foundLargeToast = true
			break
		}
	}
	app.mu.Unlock()
	if !foundLargeToast {
		t.Fatalf("expected non-intrusive toast for >128 KB @file, got toasts=%+v", app.toasts)
	}
}

func TestEditorMediaImageCompressionAndClipCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Oversized (>5 MiB) clipboard PNG is auto-compressed to <= 5 MiB JPEG and attached with an info toast.
	bigPNG := makeOversizedGradientPNG(t, 1500, 1200, maxImageAttachBytes)
	compressedBytes, mime, w, h, compressed, err := compressImageToLimit(bigPNG, "image/png", maxImageAttachBytes)
	if err != nil {
		t.Fatalf("compressImageToLimit failed: %v", err)
	}
	if !compressed || mime != "image/jpeg" || len(compressedBytes) > maxImageAttachBytes || w <= 0 || h <= 0 {
		t.Fatalf("unexpected compressed result: compressed=%v mime=%q bytes=%d dims=%dx%d", compressed, mime, len(compressedBytes), w, h)
	}
	if _, _, decErr := image.Decode(bytes.NewReader(compressedBytes)); decErr != nil {
		t.Fatalf("compressed image is not decodable: %v", decErr)
	}

	// Also verify proportional downscale path when JPEG quality alone cannot satisfy budget.
	noisyPNG := makeNoisyPNG(t, 320, 240)
	scaledBytes, scaledMime, sw, sh, scaled, scaleErr := compressImageToLimit(noisyPNG, "image/png", 12*1024)
	if scaleErr != nil {
		t.Fatalf("compressImageToLimit downscale failed: %v", scaleErr)
	}
	if !scaled || scaledMime != "image/jpeg" || len(scaledBytes) > 12*1024 || sw >= 320 || sh >= 240 {
		t.Fatalf("expected proportional downscale, got scaled=%v mime=%q bytes=%d dims=%dx%d", scaled, scaledMime, len(scaledBytes), sw, sh)
	}

	var clipPayload ClipboardPayload
	app := NewApp(ctx, Options{
		Cwd:     t.TempDir(),
		HomeDir: t.TempDir(),
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			return nil, context.Canceled
		},
		ReadClipboard: func(context.Context, bool) (ClipboardPayload, error) {
			return clipPayload, nil
		},
	})
	defer app.Shutdown()

	clipPayload = ClipboardPayload{ImagePNG: bigPNG}
	app.HandleClipboardPaste(true)

	app.mu.Lock()
	if len(app.pendingImages) != 1 {
		t.Fatalf("expected 1 compressed clipboard image attached, got %d", len(app.pendingImages))
	}
	att := app.pendingImages[0]
	var clipToast string
	if len(app.toasts) > 0 {
		clipToast = app.toasts[len(app.toasts)-1].Message
	}
	app.mu.Unlock()
	t.Cleanup(func() { _ = os.Remove(att.Path) })

	if att.MimeType != "image/jpeg" || att.Size > maxImageAttachBytes || att.Size <= 0 {
		t.Fatalf("unexpected attached compressed clipboard image: %+v", att)
	}
	if !strings.Contains(clipToast, "Compressed") {
		t.Fatalf("expected info toast describing compression, got %q", clipToast)
	}

	// 2. Oversized (>5 MiB) copied image file on disk is also auto-compressed.
	bigFile := filepath.Join(t.TempDir(), "huge-screenshot.png")
	if err := os.WriteFile(bigFile, bigPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	clipPayload = ClipboardPayload{Files: []string{bigFile}}
	app.HandleClipboardPaste(true)

	app.mu.Lock()
	if len(app.pendingImages) != 2 {
		t.Fatalf("expected 2nd compressed image from copied file, got %d", len(app.pendingImages))
	}
	att2 := app.pendingImages[1]
	app.mu.Unlock()
	t.Cleanup(func() { _ = os.Remove(att2.Path) })

	if att2.MimeType != "image/jpeg" || att2.Size > maxImageAttachBytes {
		t.Fatalf("unexpected copied compressed image: %+v", att2)
	}

	// 3. Unreadable (>5 MiB) garbage payload is rejected cleanly with warning toast.
	garbage := bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF}, (maxImageAttachBytes/4)+64)
	clipPayload = ClipboardPayload{ImagePNG: garbage}
	app.HandleClipboardPaste(true)

	app.mu.Lock()
	if len(app.pendingImages) != 2 {
		t.Fatalf("corrupted oversized image must not be attached, got %d", len(app.pendingImages))
	}
	lastToast := app.toasts[len(app.toasts)-1]
	app.mu.Unlock()
	if lastToast.Tone != ternui.ToneWarning {
		t.Fatalf("expected warning toast for unreadable >5 MB image, got %+v", lastToast)
	}

	// 4. CleanupExpiredClipFiles deletes files older than maxAge and trims beyond maxFiles.
	clipDir := t.TempDir()
	now := time.Now()
	createAged := func(name string, age time.Duration) string {
		p := filepath.Join(clipDir, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
		return p
	}
	createAged("expired-1.png", 48*time.Hour)
	createAged("expired-2.png", 25*time.Hour)
	createAged("recent-old-1.png", 5*time.Hour)
	createAged("recent-old-2.png", 4*time.Hour)
	createAged("recent-keep-1.png", 3*time.Hour)
	createAged("recent-keep-2.png", 2*time.Hour)
	createAged("recent-keep-3.png", 1*time.Hour)
	if err := os.Mkdir(filepath.Join(clipDir, "keep-subdir"), 0o700); err != nil {
		t.Fatal(err)
	}

	removed := cleanupExpiredClipFilesInDir(clipDir, now, 24*time.Hour, 3)
	if removed != 4 {
		t.Fatalf("cleanup removed %d files, want 4", removed)
	}
	entries, err := os.ReadDir(clipDir)
	if err != nil {
		t.Fatal(err)
	}
	var remaining []string
	for _, e := range entries {
		remaining = append(remaining, e.Name())
	}
	for _, want := range []string{"recent-keep-1.png", "recent-keep-2.png", "recent-keep-3.png", "keep-subdir"} {
		if !slices.Contains(remaining, want) {
			t.Fatalf("expected %q to remain after cleanup, got %v", want, remaining)
		}
	}
	if len(remaining) != 4 {
		t.Fatalf("unexpected remaining entries: %v", remaining)
	}

	// Also verify exported CleanupExpiredClipFiles cleans an aged marker in os.TempDir()/tern-agy-clips.
	realClipDir := clipTempDir()
	if err := os.MkdirAll(realClipDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stalePath := filepath.Join(realClipDir, fmt.Sprintf("test-expired-%d.png", time.Now().UnixNano()))
	if err := os.WriteFile(stalePath, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTS := time.Now().Add(-72 * time.Hour)
	_ = os.Chtimes(stalePath, oldTS, oldTS)
	t.Cleanup(func() { _ = os.Remove(stalePath) })
	CleanupExpiredClipFiles(24*time.Hour, 200)
	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("expected exported CleanupExpiredClipFiles to remove %s", stalePath)
	}
}

func TestEditorMediaMultimodalAndReplayTimestampFix(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	app := NewApp(ctx, Options{
		Cwd:     t.TempDir(),
		HomeDir: t.TempDir(),
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			return nil, context.Canceled
		},
	})
	defer app.Shutdown()

	pngA := makeSolidPNG(t, 24, 18, color.RGBA{R: 30, G: 120, B: 220, A: 255})
	pngB := makeSolidPNG(t, 32, 20, color.RGBA{R: 220, G: 80, B: 40, A: 255})
	b64A := base64.StdEncoding.EncodeToString(pngA)
	b64B := base64.StdEncoding.EncodeToString(pngB)

	// 1. /resume replay leaves User.StartedAt zero so old turns do not render "now".
	app.mu.Lock()
	app.replaying = true
	app.mu.Unlock()

	app.onSessionUpdate(acp.SessionUpdate{Kind: acp.UpdateUserMessageChunk, Text: "old prompt"})
	app.onSessionUpdate(acp.SessionUpdate{Kind: acp.UpdateAgentMessageChunk, Text: "old reply"})

	app.mu.Lock()
	app.replaying = false
	if len(app.turns) != 1 || app.turns[0].User == nil {
		t.Fatalf("expected 1 replayed turn, got %d", len(app.turns))
	}
	if !app.turns[0].User.StartedAt.IsZero() {
		t.Fatalf("replayed User.StartedAt must be zero, got %v", app.turns[0].User.StartedAt)
	}
	replayedUserNode := app.buildUserPromptNodeLocked(app.turns[0].User)
	if findAnyElementByKey(replayedUserNode, "time") != nil {
		t.Fatal("replayed user prompt card must not render a fake current timestamp")
	}
	app.mu.Unlock()

	// 2. Live turn sets User.StartedAt, attaches assistant images, and extracts deduplicated tool images.
	app.onSessionUpdate(acp.SessionUpdate{Kind: acp.UpdateUserMessageChunk, Text: "live prompt"})
	app.onSessionUpdate(acp.SessionUpdate{
		Kind:      acp.UpdateAgentMessageChunk,
		Text:      "Here is the screenshot:",
		ImageData: b64A,
		ImageMime: "image/png",
	})
	toolPayload := acp.ToolCallPayload{
		ToolCallID: "tc_img_1",
		Name:       "read_file",
		Kind:       "read",
		Title:      "Capture diagram",
		Status:     "completed",
		Content: []acp.ToolContent{{
			Type: "content",
			Content: &acp.TextPayload{
				Type:     "image",
				Data:     b64B,
				MimeType: "image/png",
			},
		}},
	}
	app.onSessionUpdate(acp.SessionUpdate{Kind: acp.UpdateToolCall, ToolCall: &toolPayload})
	// Duplicate update with identical image payload must not duplicate ToolEntry.Images.
	app.onSessionUpdate(acp.SessionUpdate{Kind: acp.UpdateToolCallUpdate, ToolCall: &toolPayload})

	app.mu.Lock()
	liveTurn := app.turns[1]
	if liveTurn.User == nil || liveTurn.User.StartedAt.IsZero() {
		t.Fatal("live user message should record non-zero StartedAt")
	}
	if len(liveTurn.Items) != 2 {
		t.Fatalf("expected 2 items (message + tool), got %d", len(liveTurn.Items))
	}
	msgItem := liveTurn.Items[0]
	toolItem := liveTurn.Items[1]
	if len(msgItem.Images) != 1 || msgItem.Images[0].Width != 24 || msgItem.Images[0].Height != 18 {
		t.Fatalf("unexpected assistant message images: %+v", msgItem.Images)
	}
	if toolItem.Tool == nil || len(toolItem.Tool.Images) != 1 || toolItem.Tool.Images[0].Width != 32 || toolItem.Tool.Images[0].Height != 20 {
		t.Fatalf("unexpected tool images (dedupe failed?): %+v", toolItem.Tool)
	}
	t.Cleanup(func() {
		_ = os.Remove(msgItem.Images[0].Path)
		_ = os.Remove(toolItem.Tool.Images[0].Path)
	})

	// Blob updates propagate to both assistant ItemMessage and ToolEntry images.
	app.applyBlobIDLocked(msgItem.Images[0].Path, "blob_assistant_1")
	app.applyBlobIDLocked(toolItem.Tool.Images[0].Path, "blob_tool_1")
	if msgItem.Images[0].BlobID != "blob_assistant_1" || toolItem.Tool.Images[0].BlobID != "blob_tool_1" {
		t.Fatalf("applyBlobIDLocked failed: msg=%q tool=%q", msgItem.Images[0].BlobID, toolItem.Tool.Images[0].BlobID)
	}

	// Read tool containing images must NOT fold into exploration trace.
	if app.isExplorationStepLocked(toolItem) {
		t.Fatal("tool with image outputs must not be folded into exploration trace")
	}

	msgNode := app.buildTurnItemNodeLocked(msgItem)
	msgImgs := collectImagesInElement(msgNode)
	if len(msgImgs) != 1 || msgImgs[0].Blob != "blob_assistant_1" {
		t.Fatalf("expected rendered assistant ui.Image with blob_assistant_1, got %+v", msgImgs)
	}

	toolNode := app.buildToolCardLocked(toolItem.ID, toolItem.Tool).(ternui.Tool)
	if toolNode.Collapsed != nil && *toolNode.Collapsed {
		t.Fatal("tool card containing images should default to expanded")
	}
	toolImgs := collectImagesInElement(toolNode)
	if len(toolImgs) != 1 || toolImgs[0].Blob != "blob_tool_1" {
		t.Fatalf("expected rendered tool ui.Image with blob_tool_1, got %+v", toolImgs)
	}
	app.mu.Unlock()
}

func TestEditorMediaHistoryEditRefillAndExportMarkdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Composer.SetHistory & History deduplicate and cap at composerHistoryLimit.
	var comp Composer
	rawHist := make([]string, 0, composerHistoryLimit+20)
	for i := range composerHistoryLimit + 15 {
		rawHist = append(rawHist, fmt.Sprintf("prompt-%03d", i))
	}
	rawHist = append(rawHist, "   ", "prompt-050", "prompt-050", "final prompt")
	comp.SetHistory(rawHist)
	gotHist := comp.History()
	if len(gotHist) != composerHistoryLimit {
		t.Fatalf("History len = %d, want %d", len(gotHist), composerHistoryLimit)
	}
	if gotHist[len(gotHist)-1] != "final prompt" || gotHist[len(gotHist)-2] != "prompt-050" {
		t.Fatalf("unexpected tail of deduplicated history: %v", gotHist[len(gotHist)-3:])
	}
	// Mutating returned slice must not mutate internal Composer history.
	gotHist[0] = "tampered"
	if comp.History()[0] == "tampered" {
		t.Fatal("History() must return a defensive copy")
	}
	if !comp.BrowseHistory(-1) || comp.String() != "final prompt" {
		t.Fatalf("BrowseHistory(-1) = %q, want final prompt", comp.String())
	}

	// 2. User card Edit/Refill button restores text + still-existing images only.
	ws := t.TempDir()
	existingImgPath := filepath.Join(ws, "live.png")
	if err := os.WriteFile(existingImgPath, makeSolidPNG(t, 12, 12, color.RGBA{G: 200, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	missingImgPath := filepath.Join(ws, "deleted.png")

	app := NewApp(ctx, Options{
		Cwd:     ws,
		HomeDir: t.TempDir(),
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			return nil, context.Canceled
		},
	})
	defer app.Shutdown()

	userItem := &TurnItem{
		ID:        "t1_u",
		Kind:      ItemUser,
		Text:      "refactor @main.go",
		Files:     []string{"main.go"},
		StartedAt: time.Now(),
		Images: []ImageAttachment{
			{ID: "att_1", Name: "live.png", Path: existingImgPath, MimeType: "image/png", Width: 12, Height: 12},
			{ID: "att_2", Name: "deleted.png", Path: missingImgPath, MimeType: "image/png", Width: 12, Height: 12},
		},
	}

	app.mu.Lock()
	userCard := app.buildUserPromptNodeLocked(userItem)
	app.mu.Unlock()

	editEl := findAnyElementByKey(userCard, "edit")
	if editEl == nil {
		t.Fatal("expected edit icon button on user prompt card")
	}
	editIcon, ok := editEl.(ternui.Icon)
	if !ok || editIcon.Name != ternui.IconPen || editIcon.Title != "Load into composer to edit & resend" || editIcon.OnClick == nil {
		t.Fatalf("unexpected edit icon node: %+v", editEl)
	}
	editIcon.OnClick(nil)

	app.mu.Lock()
	if app.composer.String() != "refactor @main.go" {
		t.Fatalf("composer text after edit refill = %q", app.composer.String())
	}
	if len(app.pendingImages) != 1 || app.pendingImages[0].Path != existingImgPath {
		t.Fatalf("expected only existing image refilled, got %+v", app.pendingImages)
	}
	if !app.forceFocus {
		t.Fatal("expected edit refill to focus composer")
	}
	app.mu.Unlock()

	// 3. /export command completion + empty guard + custom path + default path.
	expMatches := MatchCommandCompletions("/exp", nil)
	if len(expMatches) == 0 || expMatches[0].Label != "/export" {
		t.Fatalf("expected /exp completion to match /export, got %+v", expMatches)
	}

	// Empty transcript warning toast.
	app.ExportTranscriptMarkdown("")
	app.mu.Lock()
	if len(app.toasts) == 0 || app.toasts[len(app.toasts)-1].Tone != ternui.ToneWarning {
		t.Fatalf("expected warning toast exporting empty transcript, got %+v", app.toasts)
	}

	// Populate rich multi-item turn for Markdown export.
	exitZero := 0
	app.sessionName = "Polish Sprint"
	app.turns = []*ConversationTurn{
		{
			ID:   "t1",
			User: userItem,
			Items: []*TurnItem{
				{ID: "th1", Kind: ItemThought, Text: "Checking file layout."},
				{
					ID:   "tc1",
					Kind: ItemTool,
					Tool: &ToolEntry{
						ID:       "call_1",
						Name:     "edit_file",
						Kind:     "edit",
						Target:   "main.go",
						Status:   "completed",
						Command:  "go test ./...",
						Output:   "ok\tpkg\t0.1s",
						ExitCode: &exitZero,
						Diffs: []DiffBlock{{
							Path:    "main.go",
							Unified: "--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-old\n+new\n",
							Added:   1,
							Deleted: 1,
						}},
					},
				},
				{ID: "msg1", Kind: ItemMessage, Text: "Updated `main.go` and verified tests."},
			},
			Footer: &TurnFooter{
				Duration: 1500 * time.Millisecond,
				Usage:    acp.TurnUsage{TotalTokens: 1234},
			},
		},
	}
	app.mu.Unlock()

	// Explicit relative path (including nested parent directory creation) via local slash router.
	app.SubmitPrompt("/export exports/sprint-notes.md")
	customFile := filepath.Join(ws, "exports", "sprint-notes.md")
	waitForCondition(t, 3*time.Second, "custom /export success toast", func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		for _, toast := range app.toasts {
			if toast.Tone == ternui.ToneSuccess && strings.Contains(toast.Message, "exports/sprint-notes.md") {
				return true
			}
		}
		return false
	})
	rawMD, err := os.ReadFile(customFile)
	if err != nil {
		t.Fatal(err)
	}
	md := string(rawMD)
	for _, want := range []string{
		"# Polish Sprint",
		"## Turn 1",
		"### User",
		"refactor @main.go",
		"<summary>Reasoning</summary>",
		"Checking file layout.",
		"```diff",
		"+new",
		"Updated `main.go` and verified tests.",
		"1,234 tokens",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("exported Markdown missing %q:\n%s", want, md)
		}
	}

	app.mu.Lock()
	foundExportToast := false
	for _, toast := range app.toasts {
		if toast.Tone == ternui.ToneSuccess && strings.Contains(toast.Message, "exports/sprint-notes.md") {
			foundExportToast = true
			break
		}
	}
	app.mu.Unlock()
	if !foundExportToast {
		t.Fatalf("expected success toast with relative export path, got %+v", app.toasts)
	}

	// Default filename under cwd when no argument is provided.
	app.ExportTranscriptMarkdown("")
	matches, err := filepath.Glob(filepath.Join(ws, "antigravity-export-*.md"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 default antigravity-export-*.md file, got %v (err=%v)", matches, err)
	}
}

func TestEditorMediaBangDispatchMarksRunningSynchronously(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	app := NewApp(ctx, Options{
		Cwd:     t.TempDir(),
		HomeDir: t.TempDir(),
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			return nil, context.Canceled
		},
	})
	defer app.Shutdown()

	// 1. Dequeueing a queued IsBang item marks app.running=true while still holding a.mu.
	app.mu.Lock()
	app.queue = []queuedPrompt{{ID: "q1", Text: "!echo queued", IsBang: true}}
	app.running = false
	nextTurn, nextItem := app.dequeueNextEntryLocked()
	runningAfterDequeue := app.running
	actAfterDequeue := app.lastAct.State
	app.mu.Unlock()

	if nextTurn != nil || nextItem == nil || !nextItem.IsBang {
		t.Fatalf("expected (nil, IsBang item), got (%v, %+v)", nextTurn, nextItem)
	}
	if !runningAfterDequeue || actAfterDequeue != "working" {
		t.Fatalf("expected running=true and working activity immediately on bang dequeue, got running=%v act=%q", runningAfterDequeue, actAfterDequeue)
	}

	// 2. Idle SubmitPrompt("!cmd") sets running=true before returning, so an
	// immediate second SubmitPrompt("!cmd2") is deterministically queued rather than raced.
	app.mu.Lock()
	app.running = false
	app.queue = nil
	app.mu.Unlock()

	app.SubmitPrompt("!echo first-bang")
	app.mu.Lock()
	runningImmediately := app.running
	app.mu.Unlock()
	if !runningImmediately {
		t.Fatal("idle SubmitPrompt(!cmd) must set app.running=true before returning")
	}

	app.SubmitPrompt("!echo second-bang")
	waitForCondition(t, 8*time.Second, "both serialized bang commands completed", func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		if app.running || len(app.queue) > 0 || len(app.turns) < 2 {
			return false
		}
		for _, turn := range app.turns {
			if len(turn.Items) == 0 || turn.Items[0].Tool == nil {
				return false
			}
			st := turn.Items[0].Tool.Status
			if st != "completed" && st != "failed" {
				return false
			}
		}
		return true
	})
}

func TestEditorMediaReplaceActiveTokenPreservesTrailingTextOnUnclosedQuote(t *testing.T) {
	var c Composer
	// Cursor right after `My Do` with NO closing quote before trailing text.
	c.Set(`explain @"My Do and compare main.go`)
	c.cursor = len([]rune(`explain @"My Do`))

	tok, start := c.ActiveToken()
	if tok != `@"My Do` || start != 8 {
		t.Fatalf("ActiveToken = (%q, %d), want (@\"My Do, 8)", tok, start)
	}
	c.ReplaceActiveToken(`@"My Docs/spec.md"`)
	want := `explain @"My Docs/spec.md" and compare main.go`
	if c.String() != want {
		t.Fatalf("unclosed quote ReplaceActiveToken = %q, want %q", c.String(), want)
	}

	// Cursor inside a CLOSED quoted path should still replace through the closing quote
	// while keeping everything after it intact.
	c.Set(`explain @"My Docs/old.md" and compare main.go`)
	c.cursor = len([]rune(`explain @"My Do`))
	c.ReplaceActiveToken(`@"My Docs/new.md"`)
	wantClosed := `explain @"My Docs/new.md" and compare main.go`
	if c.String() != wantClosed {
		t.Fatalf("closed quote ReplaceActiveToken = %q, want %q", c.String(), wantClosed)
	}
}

func TestEditorMediaEditRefillAndMentionImageDeduplication(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	shotPath := filepath.Join(ws, "shot.png")
	pastedPath := filepath.Join(ws, "pasted.png")
	if err := os.WriteFile(shotPath, makeSolidPNG(t, 16, 16, color.RGBA{R: 255, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pastedPath, makeSolidPNG(t, 16, 16, color.RGBA{B: 255, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}

	app := NewApp(ctx, Options{
		Cwd:     ws,
		HomeDir: t.TempDir(),
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			return nil, context.Canceled
		},
	})
	defer app.Shutdown()

	pastedAtt := ImageAttachment{ID: "att_1", Name: "pasted.png", Path: pastedPath, MimeType: "image/png", Width: 16, Height: 16}

	app.mu.Lock()
	turn1 := app.beginUserTurnLocked("compare @shot.png", []ImageAttachment{pastedAtt})
	if len(turn1.User.Images) != 2 {
		t.Fatalf("turn1 images = %d, want 2 (1 pasted + 1 @mention)", len(turn1.User.Images))
	}
	userCard := app.buildUserPromptNodeLocked(turn1.User)
	app.mu.Unlock()

	editIcon := findAnyElementByKey(userCard, "edit").(ternui.Icon)
	editIcon.OnClick(nil)

	app.mu.Lock()
	refilledText := app.composer.String()
	refilledImgs := slices.Clone(app.pendingImages)
	app.mu.Unlock()

	if refilledText != "compare @shot.png" {
		t.Fatalf("refilled text = %q, want %q", refilledText, "compare @shot.png")
	}
	if len(refilledImgs) != 1 || refilledImgs[0].Path != pastedPath {
		t.Fatalf("Edit refill must exclude @mention images already in text; got %+v", refilledImgs)
	}

	// Resending produces exactly 2 images (no duplication of @shot.png).
	blocks, _, _ := buildPromptBlocksWithRoots(ws, nil, refilledText, refilledImgs)
	imgBlocks := 0
	for _, blk := range blocks {
		if blk.Type == "image" {
			imgBlocks++
		}
	}
	if imgBlocks != 2 {
		t.Fatalf("resend prompt image blocks = %d, want 2", imgBlocks)
	}

	// Explicit duplicate path across extraImages and @mention also deduplicates to 1.
	dupAtt := ImageAttachment{ID: "att_9", Name: "shot.png", Path: shotPath, MimeType: "image/png", Width: 16, Height: 16}
	app.mu.Lock()
	turn2 := app.beginUserTurnLocked("check @shot.png", []ImageAttachment{dupAtt})
	app.mu.Unlock()
	if len(turn2.User.Images) != 1 {
		t.Fatalf("beginUserTurnLocked should deduplicate extraImages vs @mention, got %d", len(turn2.User.Images))
	}
	dupBlocks, _, _ := buildPromptBlocksWithRoots(ws, nil, "check @shot.png", []ImageAttachment{dupAtt})
	dupImgCount := 0
	for _, blk := range dupBlocks {
		if blk.Type == "image" {
			dupImgCount++
		}
	}
	if dupImgCount != 1 {
		t.Fatalf("buildPromptBlocksWithRoots should deduplicate extraImages vs @mention, got %d", dupImgCount)
	}
}

func TestEditorMediaWorkspaceFilesInvalidateDuringInFlightScan(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	extraDir := filepath.Join(base, "extra")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extraDir, "added.md"), []byte("# added\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var wf WorkspaceFiles
	// Simulate an in-flight scan started at gen=1 for ws only.
	wf.mu.Lock()
	wf.loading = true
	wf.gen = 1
	oldKey := buildWorkspaceRootsKey(ws, nil)
	wf.mu.Unlock()

	// While that scan is in flight, /add-dir calls Invalidate() and MatchInRoots requests [ws, extraDir].
	wf.Invalidate()
	freshReady := make(chan struct{}, 1)
	_ = wf.MatchInRoots(ws, []string{extraDir}, "@added", func() {
		select {
		case freshReady <- struct{}{}:
		default:
		}
	})

	// Now the stale scan finishes; it must NOT overwrite rootsKey/updated with oldKey,
	// and must immediately chain a fresh scan for [ws, extraDir].
	staleCalled := false
	wf.scanRoots(ws, nil, oldKey, 1, func() { staleCalled = true })
	if staleCalled {
		t.Fatal("stale in-flight scan must not invoke its onReady callback after Invalidate()")
	}

	select {
	case <-freshReady:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for chained fresh scan after in-flight Invalidate()")
	}

	matches := wf.MatchInRoots(ws, []string{extraDir}, "@added", nil)
	if len(matches) != 1 || matches[0].Label != "extra/added.md" {
		t.Fatalf("expected extra/added.md after in-flight Invalidate(), got %+v", matches)
	}
}

func TestEditorMediaLargeAtImageCompressedOnceOffLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	bigPath := filepath.Join(ws, "huge.png")
	bigPNG := makeOversizedGradientPNG(t, 1500, 1200, maxImageAttachBytes)
	if err := os.WriteFile(bigPath, bigPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	app := NewApp(ctx, Options{
		Cwd:     ws,
		HomeDir: t.TempDir(),
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			return nil, context.Canceled
		},
	})
	defer app.Shutdown()

	// 1. beginUserTurnLocked stays lightweight under a.mu and does not compress >5 MiB images.
	app.mu.Lock()
	turn := app.beginUserTurnLocked("inspect @huge.png", nil)
	if len(turn.User.Images) != 1 || turn.User.Images[0].Path != bigPath || turn.User.Images[0].Size <= maxImageAttachBytes {
		t.Fatalf("beginUserTurnLocked should record raw metadata without compressing under lock, got %+v", turn.User.Images)
	}
	app.mu.Unlock()

	// 2. Off-lock buildPromptBlocksWithRoots compresses once and applyPreparedMentionImages updates the turn.
	blocks, _, prepared := buildPromptBlocksWithRoots(ws, nil, "inspect @huge.png", nil)
	if len(prepared) != 1 || !prepared[0].Compressed || prepared[0].Size > maxImageAttachBytes {
		t.Fatalf("expected single compressed prepared image, got %+v", prepared)
	}
	t.Cleanup(func() { _ = os.Remove(prepared[0].StagedPath) })

	hasImgBlock := false
	for _, blk := range blocks {
		if blk.Type == "image" && blk.MimeType == "image/jpeg" && blk.Data != "" {
			hasImgBlock = true
		}
	}
	if !hasImgBlock {
		t.Fatalf("expected compressed JPEG prompt block, got %+v", blocks)
	}

	app.applyPreparedMentionImages(turn, prepared)
	app.mu.Lock()
	gotImg := turn.User.Images[0]
	app.mu.Unlock()
	if gotImg.Path != prepared[0].StagedPath || gotImg.MimeType != "image/jpeg" || gotImg.Size > maxImageAttachBytes {
		t.Fatalf("applyPreparedMentionImages did not sync compressed image onto turn: %+v", gotImg)
	}
}

func TestEditorMediaUTF8SafeTruncationAndNoticeOnlyExport(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. UTF-8 safe truncation never splits multibyte runes across any byte boundary.
	sample := "hello 世界 🚀 テスト"
	for limit := 0; limit <= len(sample)+2; limit++ {
		out := truncateUTF8Bytes(sample, limit)
		if !utf8.ValidString(out) {
			t.Fatalf("truncateUTF8Bytes(%q, %d) produced invalid UTF-8: %x", sample, limit, []byte(out))
		}
		if len(out) > limit {
			t.Fatalf("truncateUTF8Bytes(%q, %d) exceeded limit: len=%d", sample, limit, len(out))
		}
	}

	// 2. Notice-only sessions produce empty snapshot and trigger warning toast instead of empty Turn 1.
	ws := t.TempDir()
	app := NewApp(ctx, Options{
		Cwd:     ws,
		HomeDir: t.TempDir(),
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			return nil, context.Canceled
		},
	})
	defer app.Shutdown()

	app.mu.Lock()
	app.turns = []*ConversationTurn{{
		ID:    "t_notice",
		Items: []*TurnItem{{ID: "n1", Kind: ItemNotice, Notice: ternui.Text{Text: "usage card"}}},
	}}
	app.mu.Unlock()

	app.ExportTranscriptMarkdown("")
	app.mu.Lock()
	if len(app.toasts) == 0 || app.toasts[len(app.toasts)-1].Tone != ternui.ToneWarning {
		t.Fatalf("expected warning toast for notice-only export, got %+v", app.toasts)
	}
	app.mu.Unlock()

	matches, err := filepath.Glob(filepath.Join(ws, "antigravity-export-*.md"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("notice-only export must not write an empty file, got %v (err=%v)", matches, err)
	}
}
