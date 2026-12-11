package ui_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
	"github.com/XYZ1024-alt/tern-agy/internal/ui"
	"github.com/stencil-hq/tern-sdk/go/tern"
)

func TestBangShellProcessTreeCancelKillsRunningShellAndGrandchildren(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     t.TempDir(),
		HomeDir: t.TempDir(),
		StartBackend: func(context.Context, acp.Config) (*acp.Client, error) {
			t.Fatalf("unexpected backend start for local !cmd")
			return nil, nil
		},
	})

	cmd := `!printf 'READY_%s\n' 'MARKER'; sleep 20 & wait`
	if runtime.GOOS == "windows" {
		cmd = `!Write-Output ('READY_' + 'MARKER'); Start-Process -NoNewWindow cmd.exe -ArgumentList '/c ping -n 20 127.0.0.1 >nul'; Start-Sleep -Seconds 20`
	}

	app.SubmitPrompt(cmd)

	waitUntil(t, 6*time.Second, "bang shell printed READY_MARKER", func() bool {
		return strings.Contains(tern.Plain(app.SnapshotView(), 120), "READY_MARKER")
	})

	escAt := time.Now()
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 3*time.Second, "bang shell marked Interrupted after Escape", func() bool {
		return strings.Contains(tern.Plain(app.SnapshotView(), 120), "Interrupted")
	})
	if elapsed := time.Since(escAt); elapsed > 2*time.Second {
		t.Fatalf("process-tree cancellation took too long: %v", elapsed)
	}
}

func TestSessionLifecycleCloseAdditionalDirsAndConfigForwarding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	extra1 := t.TempDir()
	extra2 := t.TempDir()
	home := t.TempDir()

	var (
		mu             sync.Mutex
		capturedCfg    acp.Config
		closedSessions []string
		newDirs        [][]string
		resumeDirs     [][]string
		nextSessNum    int
	)

	app := ui.NewApp(ctx, ui.Options{
		Cwd:             ws,
		HomeDir:         home,
		AddDirs:         []string{extra1},
		Agent:           "code-reviewer",
		SkipPermissions: true,
		Version:         "1.2.3-test",
		StartBackend: func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
			mu.Lock()
			capturedCfg = cfg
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
				extractDirs := func(params map[string]any) []string {
					raw, _ := params["additionalDirectories"].([]any)
					out := make([]string, 0, len(raw))
					for _, item := range raw {
						out = append(out, fmt.Sprint(item))
					}
					return out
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
								"protocolVersion": 1,
								"agentInfo":       map[string]any{"name": "Antigravity ACP Server", "version": "1.5.25"},
								"agentCapabilities": map[string]any{
									"loadSession": true,
									"sessionCapabilities": map[string]any{
										"resume":                map[string]any{},
										"close":                 map[string]any{},
										"load":                  map[string]any{},
										"list":                  map[string]any{},
										"additionalDirectories": map[string]any{},
										"fork":                  map[string]any{},
									},
									"auth": map[string]any{"logout": map[string]any{}},
								},
							},
						})
					case "session/new":
						mu.Lock()
						nextSessNum++
						sid := fmt.Sprintf("sess-%d", nextSessNum)
						newDirs = append(newDirs, extractDirs(params))
						mu.Unlock()
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": sid},
						})
					case "session/load":
						sid, _ := params["sessionId"].(string)
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": sid},
						})
					case "session/resume":
						sid, _ := params["sessionId"].(string)
						mu.Lock()
						resumeDirs = append(resumeDirs, extractDirs(params))
						mu.Unlock()
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": sid},
						})
					case "session/close":
						sid, _ := params["sessionId"].(string)
						mu.Lock()
						closedSessions = append(closedSessions, sid)
						mu.Unlock()
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{},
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

	waitUntil(t, 2*time.Second, "initial sess-1 ready", func() bool {
		return app.SessionID() == "sess-1"
	})

	mu.Lock()
	if capturedCfg.Agent != "code-reviewer" || !capturedCfg.SkipPermissions || capturedCfg.ClientVersion != "1.2.3-test" {
		mu.Unlock()
		t.Fatalf("unexpected acp.Config forwarded: %+v", capturedCfg)
	}
	if len(newDirs) != 1 || !slices.Equal(newDirs[0], []string{extra1}) {
		mu.Unlock()
		t.Fatalf("session/new additionalDirectories = %v, want [[%s]]", newDirs, extra1)
	}
	mu.Unlock()

	// Dynamically add a second directory -> triggers session/resume with both extra1 & extra2.
	if err := app.AddSessionDirectory(ctx, extra2); err != nil {
		t.Fatalf("AddSessionDirectory: %v", err)
	}
	mu.Lock()
	if len(resumeDirs) != 1 || !slices.Contains(resumeDirs[0], extra1) || !slices.Contains(resumeDirs[0], extra2) {
		mu.Unlock()
		t.Fatalf("session/resume additionalDirectories = %v, want [%s %s]", resumeDirs, extra1, extra2)
	}
	mu.Unlock()

	// Switching sessions via /resume closes sess-1 before loading sess-target.
	app.SubmitPrompt("/resume sess-target")
	waitUntil(t, 2*time.Second, "switched to sess-target", func() bool {
		return app.SessionID() == "sess-target"
	})
	waitUntil(t, 2*time.Second, "sess-1 closed on switch", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(closedSessions, "sess-1")
	})

	// /new closes sess-target and opens sess-2.
	app.SubmitPrompt("/new")
	waitUntil(t, 2*time.Second, "sess-2 created after /new", func() bool {
		return app.SessionID() == "sess-2"
	})
	waitUntil(t, 2*time.Second, "sess-target closed on /new", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(closedSessions, "sess-target")
	})

	// /exit triggers Shutdown, which closes sess-2 while preserving SessionID() for exit hint.
	app.SubmitPrompt("/exit")
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("RunTSP exited with error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RunTSP exit")
	}

	if app.SessionID() != "sess-2" {
		t.Fatalf("expected SessionID() preserved for exit resume hint, got %q", app.SessionID())
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(closedSessions, "sess-2") {
		t.Fatalf("expected sess-2 closed on Shutdown, closedSessions=%v", closedSessions)
	}
}

func TestDisconnectedSegClickReconnectsAndAuthRecoveryFlow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()

	var (
		authed        atomic.Bool
		authMethodHit atomic.Value
		logoutCount   atomic.Int32
		loginCLICalls atomic.Int32
	)

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		RunAgyCLI: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if slices.Equal(args, []string{"acp", "--login"}) {
				loginCLICalls.Add(1)
				authed.Store(true)
				return []byte("Signed in"), nil
			}
			return nil, fmt.Errorf("unexpected cli args: %v", args)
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
							"result": map[string]any{
								"protocolVersion": 1,
								"agentInfo":       map[string]any{"name": "Antigravity ACP Server", "version": "1.5.25"},
								"agentCapabilities": map[string]any{
									"loadSession": true,
									"sessionCapabilities": map[string]any{
										"close":  map[string]any{},
										"resume": map[string]any{},
									},
									"auth": map[string]any{"logout": map[string]any{}},
								},
								"authMethods": []map[string]any{
									{"id": "oauth-personal", "name": "Log in with Google", "description": "Google account"},
									{"id": "gemini-api-key", "name": "Gemini API key", "description": "API key"},
								},
							},
						})
					case "session/new", "session/resume":
						if !authed.Load() {
							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      id,
								"error":   map[string]any{"code": -32000, "message": "Authentication required"},
							})
							continue
						}
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": "auth-sess-1"},
						})
					case "session/close":
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
					case "authenticate":
						mid, _ := params["methodId"].(string)
						authMethodHit.Store(mid)
						authed.Store(true)
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
					case "logout":
						logoutCount.Add(1)
						authed.Store(false)
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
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

	// 1. Unauthenticated startup surfaces both the auth recovery card and clickable `disconnected` Seg.
	waitUntil(t, 2*time.Second, "auth recovery card and disconnected seg rendered", func() bool {
		wv := inspectView(t, app.SnapshotView())
		authCard := findWireNodeByID(wv.Dock, "dock.auth_recovery")
		stateSeg := findWireNodeByID(wv.Dock, "dock.composer.bar.extras.state")
		return authCard != nil && stateSeg != nil && stateSeg.P["text"] == "disconnected" &&
			harness.hasRenderedNode("dock.auth_recovery.actions.authenticate")
	})

	// 2. Clicking the Authenticate button in the auth recovery card invokes ACP `authenticate`
	// and opens the session cleanly.
	harness.sendEvent(map[string]any{
		"ev":  "action",
		"id":  "dock.auth_recovery.actions.authenticate",
		"act": "click",
	})
	waitUntil(t, 2*time.Second, "authenticated and auth recovery card dismissed", func() bool {
		wv := inspectView(t, app.SnapshotView())
		rawLayer, _ := json.Marshal(wv.Layer)
		return app.SessionID() == "auth-sess-1" &&
			findWireNodeByID(wv.Dock, "dock.auth_recovery") == nil &&
			!harness.hasRenderedNode("dock.auth_recovery") &&
			strings.Contains(string(rawLayer), "Signed in to Antigravity")
	})
	if got, _ := authMethodHit.Load().(string); got != "oauth-personal" {
		t.Fatalf("authenticate methodId = %q, want oauth-personal", got)
	}

	// 3. Logout transitions back to authRequired + disconnected state.
	if err := app.LogoutAccount(); err != nil {
		t.Fatalf("LogoutAccount: %v", err)
	}
	if logoutCount.Load() != 1 {
		t.Fatalf("expected 1 logout RPC call, got %d", logoutCount.Load())
	}
	waitUntil(t, 2*time.Second, "auth recovery restored after logout", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return findWireNodeByID(wv.Dock, "dock.auth_recovery") != nil &&
			findWireNodeByID(wv.Dock, "dock.composer.bar.extras.state") != nil &&
			harness.hasRenderedNode("dock.auth_recovery.actions.login")
	})

	// 4. Clicking `agy acp --login` runs terminal login via RunAgyCLI and auto-reconnects.
	harness.sendEvent(map[string]any{
		"ev":  "action",
		"id":  "dock.auth_recovery.actions.login",
		"act": "click",
	})
	waitUntil(t, 2*time.Second, "terminal login reconnected session", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return loginCLICalls.Load() == 1 &&
			app.SessionID() == "auth-sess-1" &&
			findWireNodeByID(wv.Dock, "dock.auth_recovery") == nil &&
			!harness.hasRenderedNode("dock.auth_recovery") &&
			!harness.hasRenderedNode("dock.composer.bar.extras.state")
	})

	// 5. Logout again, flip authed externally, and click the `disconnected` Seg directly to reconnect!
	if err := app.LogoutAccount(); err != nil {
		t.Fatalf("second LogoutAccount: %v", err)
	}
	waitUntil(t, 2*time.Second, "disconnected seg rendered again", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return findWireNodeByID(wv.Dock, "dock.composer.bar.extras.state") != nil &&
			harness.hasRenderedNode("dock.composer.bar.extras.state")
	})
	authed.Store(true)
	harness.sendEvent(map[string]any{
		"ev":  "action",
		"id":  "dock.composer.bar.extras.state",
		"act": "click",
	})
	waitUntil(t, 2*time.Second, "clicking disconnected seg reconnected immediately", func() bool {
		wv := inspectView(t, app.SnapshotView())
		return app.SessionID() == "auth-sess-1" && findWireNodeByID(wv.Dock, "dock.composer.bar.extras.state") == nil
	})
}

func TestPersistedCustomTitlesPromptHistoryAndOpenResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()
	stateDir := t.TempDir()

	// Seed persisted custom title and per-cwd prompt history before App starts.
	if err := acp.SaveSessionTitle(stateDir, "sess-saved-1", "My Custom Sprint Title"); err != nil {
		t.Fatalf("SaveSessionTitle: %v", err)
	}
	if err := acp.AppendPromptHistory(stateDir, ws, "earlier prompt one"); err != nil {
		t.Fatalf("AppendPromptHistory(1): %v", err)
	}
	if err := acp.AppendPromptHistory(stateDir, ws, "earlier prompt two"); err != nil {
		t.Fatalf("AppendPromptHistory(2): %v", err)
	}

	app := ui.NewApp(ctx, ui.Options{
		Cwd:        ws,
		HomeDir:    home,
		StateDir:   stateDir,
		OpenResume: true,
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
								"protocolVersion": 1,
								"agentInfo":       map[string]any{"name": "Antigravity ACP Server", "version": "1.5.25"},
								"agentCapabilities": map[string]any{
									"loadSession": true,
								},
							},
						})
					case "session/list":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]any{
								"sessions": []map[string]any{
									{
										"sessionId": "sess-saved-1",
										"cwd":       ws,
										"title":     "Original Server Title",
										"updatedAt": "2026-12-08T00:00:00Z",
									},
								},
							},
						})
					case "session/load":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": params["sessionId"]},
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

	// 1. OpenResume automatically opens the /resume picker on startup, displaying the
	// persisted custom title instead of the raw server title.
	waitUntil(t, 2*time.Second, "resume picker opened automatically with custom title", func() bool {
		wv := inspectView(t, app.SnapshotView())
		picker := findWireNodeByID(wv.Layer, "layer.picker")
		if picker == nil {
			return false
		}
		raw, _ := json.Marshal(picker)
		return strings.Contains(string(raw), "My Custom Sprint Title")
	})

	// 2. Press Enter to pick sess-saved-1 and close the picker.
	if err := app.HandleKey(tern.Key{Name: "enter"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "picked session loaded", func() bool {
		return app.SessionID() == "sess-saved-1"
	})

	// 3. Pressing Up in the empty composer recalls the persisted per-cwd prompt history.
	if err := app.HandleKey(tern.Key{Name: "up"}); err != nil {
		t.Fatal(err)
	}
	wv1 := inspectView(t, app.SnapshotView())
	ed1 := findWireNodeByID(wv1.Dock, "dock.composer.body.input")
	if ed1 == nil || ed1.P["text"] != "earlier prompt two" {
		t.Fatalf("expected Up to recall 'earlier prompt two', got %+v", ed1)
	}
	if err := app.HandleKey(tern.Key{Name: "up"}); err != nil {
		t.Fatal(err)
	}
	wv2 := inspectView(t, app.SnapshotView())
	ed2 := findWireNodeByID(wv2.Dock, "dock.composer.body.input")
	if ed2 == nil || ed2.P["text"] != "earlier prompt one" {
		t.Fatalf("expected second Up to recall 'earlier prompt one', got %+v", ed2)
	}

	// 4. Verify SaveSessionCustomTitle & PersistPromptHistory write back to stateDir.
	app.SaveSessionCustomTitle("sess-saved-1", "Updated Sprint Title")
	app.PersistPromptHistory("brand new prompt")

	titles, err := acp.LoadSessionTitles(stateDir)
	if err != nil || titles["sess-saved-1"] != "Updated Sprint Title" {
		t.Fatalf("LoadSessionTitles after SaveSessionCustomTitle = %v, %v", titles, err)
	}
	hist, err := acp.LoadPromptHistory(stateDir, ws)
	if err != nil || len(hist) != 3 || hist[2] != "brand new prompt" {
		t.Fatalf("LoadPromptHistory after PersistPromptHistory = %v, %v", hist, err)
	}
}

func TestLogoutConcurrencyGuardAndTerminalLoginHint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := t.TempDir()
	home := t.TempDir()

	logoutEntered := make(chan struct{}, 2)
	releaseLogout := make(chan struct{})
	var logoutCalls atomic.Int32

	loginEntered := make(chan struct{}, 2)
	releaseLogin := make(chan struct{})

	app := ui.NewApp(ctx, ui.Options{
		Cwd:     ws,
		HomeDir: home,
		RunAgyCLI: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if slices.Equal(args, []string{"acp", "--login"}) {
				loginEntered <- struct{}{}
				<-releaseLogin
				return []byte("Signed in"), nil
			}
			return nil, fmt.Errorf("unexpected cli args: %v", args)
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
					switch method {
					case "initialize":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]any{
								"protocolVersion": 1,
								"agentInfo":       map[string]any{"name": "Antigravity ACP Server", "version": "1.5.25"},
								"agentCapabilities": map[string]any{
									"sessionCapabilities": map[string]any{"close": map[string]any{}},
									"auth":                map[string]any{"logout": map[string]any{}},
								},
							},
						})
					case "session/new":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"sessionId": "logout-guard-sess"},
						})
					case "session/close":
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
					case "logout":
						logoutCalls.Add(1)
						go func(reqID any) {
							logoutEntered <- struct{}{}
							<-releaseLogout
							send(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{}})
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
		return app.SessionID() == "logout-guard-sess"
	})

	// 1. Start first LogoutAccount; while it is in flight, a second concurrent LogoutAccount
	// must return immediately without issuing a duplicate RPC.
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- app.LogoutAccount()
	}()
	select {
	case <-logoutEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first LogoutAccount RPC")
	}

	if err := app.LogoutAccount(); err != nil {
		t.Fatalf("concurrent LogoutAccount returned error: %v", err)
	}
	if logoutCalls.Load() != 1 {
		t.Fatalf("expected concurrent LogoutAccount to be ignored while authInFlight, got %d RPC calls", logoutCalls.Load())
	}
	close(releaseLogout)
	if err := <-firstDone; err != nil {
		t.Fatalf("first LogoutAccount failed: %v", err)
	}

	// 2. LaunchTerminalLogin surfaces an immediate in-flight toast hint while agy acp --login runs.
	loginDone := make(chan error, 1)
	go func() {
		loginDone <- app.LaunchTerminalLogin()
	}()
	select {
	case <-loginEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for LaunchTerminalLogin CLI call")
	}
	waitUntil(t, 2*time.Second, "terminal login in-flight toast visible", func() bool {
		wv := inspectView(t, app.SnapshotView())
		raw, _ := json.Marshal(wv.Layer)
		return strings.Contains(string(raw), "agy acp --login")
	})
	close(releaseLogin)
	if err := <-loginDone; err != nil {
		t.Fatalf("LaunchTerminalLogin failed: %v", err)
	}
}

func TestWave2IntegratedEndToEndFlows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	ws := t.TempDir()
	extraDir := t.TempDir()
	home := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "tagy-state")

	// Prepare an extra workspace directory for /add-dir + @file verification.
	if err := os.WriteFile(filepath.Join(extraDir, "external_helper.go"), []byte("package extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Prepare a real Git workspace with distinct staged vs unstaged changes for `/diff --staged`.
	runGit := func(args ...string) {
		t.Helper()
		gctx, gcancel := context.WithTimeout(ctx, 5*time.Second)
		defer gcancel()
		full := append([]string{
			"--no-optional-locks",
			"-C", ws,
			"-c", "commit.gpgsign=false",
			"-c", "tag.gpgsign=false",
			"-c", "core.fsmonitor=false",
		}, args...)
		if out, err := pathutil.RunHiddenCombinedOutput(gctx, "", "git", full...); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "e2e@example.com")
	runGit("config", "user.name", "E2E")
	stagedFile := filepath.Join(ws, "staged.txt")
	unstagedFile := filepath.Join(ws, "unstaged.txt")
	if err := os.WriteFile(stagedFile, []byte("staged-base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unstagedFile, []byte("unstaged-base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "staged.txt", "unstaged.txt")
	runGit("commit", "--no-gpg-sign", "-m", "initial")
	if err := os.WriteFile(stagedFile, []byte("staged-base\nstaged-delta-line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "staged.txt")
	if err := os.WriteFile(unstagedFile, []byte("unstaged-base\nunstaged-only-line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4 distinct PNG images (2 for assistant message chunk, 2 for tool call update).
	imgA1 := base64.StdEncoding.EncodeToString(samplePNGBytes(t, 16, 12, color.RGBA{R: 220, G: 40, B: 40, A: 255}))
	imgA2 := base64.StdEncoding.EncodeToString(samplePNGBytes(t, 18, 12, color.RGBA{R: 40, G: 190, B: 60, A: 255}))
	imgT1 := base64.StdEncoding.EncodeToString(samplePNGBytes(t, 20, 12, color.RGBA{R: 40, G: 90, B: 230, A: 255}))
	imgT2 := base64.StdEncoding.EncodeToString(samplePNGBytes(t, 22, 12, color.RGBA{R: 210, G: 180, B: 30, A: 255}))

	var (
		mu          sync.Mutex
		resumeDirs  [][]string
		logoutCalls atomic.Int32
	)

	startMockBackend := func(bctx context.Context, cfg acp.Config) (*acp.Client, error) {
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
							"protocolVersion": 1,
							"agentInfo":       map[string]any{"name": "Antigravity ACP Server", "version": "1.5.25"},
							"authMethods": []map[string]any{
								{"id": "google-oauth", "name": "Google Account", "description": "Sign in with Google"},
							},
							"agentCapabilities": map[string]any{
								"loadSession": true,
								"sessionCapabilities": map[string]any{
									"resume":                map[string]any{},
									"close":                 map[string]any{},
									"load":                  map[string]any{},
									"list":                  map[string]any{},
									"additionalDirectories": map[string]any{},
								},
								"auth": map[string]any{"logout": map[string]any{}},
							},
						},
					})
				case "session/new":
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"result":  map[string]any{"sessionId": "sess-e2e-1"},
					})
				case "session/list":
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"result": map[string]any{
							"sessions": []map[string]any{
								{
									"sessionId": "sess-e2e-1",
									"cwd":       ws,
									"title":     "Raw Server Title",
									"updatedAt": "2026-12-08T00:00:00Z",
								},
							},
						},
					})
				case "session/resume":
					rawDirs, _ := params["additionalDirectories"].([]any)
					dirs := make([]string, 0, len(rawDirs))
					for _, d := range rawDirs {
						dirs = append(dirs, fmt.Sprint(d))
					}
					mu.Lock()
					resumeDirs = append(resumeDirs, dirs)
					mu.Unlock()
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"result":  map[string]any{"sessionId": params["sessionId"]},
					})
				case "session/prompt":
					sid, _ := params["sessionId"].(string)
					// Multi-image tool_call + tool_call_update (direct image entries in array).
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "tc-multi-img",
								"name":          "capture_screenshots",
								"title":         "Capture two screenshots",
								"kind":          "read",
								"status":        "in_progress",
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update": map[string]any{
								"sessionUpdate": "tool_call_update",
								"toolCallId":    "tc-multi-img",
								"status":        "completed",
								"content": []map[string]any{
									{"type": "image", "data": imgT1, "mimeType": "image/png"},
									{"type": "image", "data": imgT2, "mimeType": "image/png"},
								},
							},
						},
					})
					// Multi-image agent_message_chunk in a single array payload.
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content": []map[string]any{
									{"type": "text", "text": "Here are both comparison renders."},
									{"type": "image", "data": imgA1, "mimeType": "image/png"},
									{"type": "image", "data": imgA2, "mimeType": "image/png"},
								},
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"result":  map[string]any{"stopReason": "end_turn"},
					})
				case "logout":
					logoutCalls.Add(1)
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
				case "session/close":
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
				}
			}
		}()
		return acp.NewClientOverIO(bctx, clientInR, clientOutW, cfg), nil
	}

	app := ui.NewApp(ctx, ui.Options{
		Cwd:          ws,
		HomeDir:      home,
		StateDir:     stateDir,
		StartBackend: startMockBackend,
	})

	harness := newTSPHarness(t, ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- app.RunTSP(harness.session, nil)
	}()

	waitUntil(t, 3*time.Second, "sess-e2e-1 ready", func() bool {
		return app.SessionID() == "sess-e2e-1"
	})

	// 1. `/rename` persists custom title and `/resume` picker renders it.
	app.SubmitPrompt("/rename Wave 2 Ship Ready")
	waitUntil(t, 2*time.Second, "custom title persisted on disk", func() bool {
		titles, err := acp.LoadSessionTitles(stateDir)
		return err == nil && titles["sess-e2e-1"] == "Wave 2 Ship Ready"
	})
	app.SubmitPrompt("/resume")
	waitUntil(t, 2*time.Second, "/resume picker shows persisted custom title", func() bool {
		wv := inspectView(t, app.SnapshotView())
		picker := findWireNodeByID(wv.Layer, "layer.picker")
		if picker == nil {
			return false
		}
		raw, _ := json.Marshal(picker)
		return strings.Contains(string(raw), "Wave 2 Ship Ready")
	})
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatal(err)
	}

	// 2. `/diff --staged` routes through SubmitPrompt and renders only staged changes.
	app.SubmitPrompt("/diff --staged")
	waitUntil(t, 3*time.Second, "/diff --staged card rendered", func() bool {
		plain := tern.Plain(app.SnapshotView(), 120)
		return strings.Contains(plain, "staged.txt") && strings.Contains(plain, "staged-delta-line")
	})
	if plain := tern.Plain(app.SnapshotView(), 120); strings.Contains(plain, "unstaged-only-line") {
		t.Fatalf("/diff --staged must not include unstaged-only-line:\n%s", plain)
	}

	// 3. Multi-image agent_message_chunk & tool_call_update render all 4 images.
	app.SubmitPrompt("inspect all visual outputs")
	waitUntil(t, 3*time.Second, "all 4 images rendered in transcript", func() bool {
		wv := inspectView(t, app.SnapshotView())
		plain := tern.Plain(app.SnapshotView(), 120)
		return strings.Contains(plain, "Here are both comparison renders.") &&
			len(findWireNodesByKind(wv.Main, tern.KindImage)) >= 4
	})

	// 4. `/add-dir` updates both ACP additionalDirectories (via session/resume) and @file roots.
	app.SubmitPrompt("/add-dir " + extraDir)
	waitUntil(t, 3*time.Second, "ACP session/resume received extraDir", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(resumeDirs) > 0 && slices.Contains(resumeDirs[len(resumeDirs)-1], extraDir)
	})
	for _, r := range "@external_helper" {
		if err := app.HandleKey(tern.Key{Name: string(r), Text: string(r)}); err != nil {
			t.Fatal(err)
		}
	}
	waitUntil(t, 3*time.Second, "@file completion indexes extraDir", func() bool {
		wv := inspectView(t, app.SnapshotView())
		raw, _ := json.Marshal(wv.Layer)
		return strings.Contains(string(raw), "external_helper.go")
	})
	// Dismiss completion & clear composer before auth checks.
	_ = app.HandleKey(tern.Key{Name: "escape"})
	for range len("@external_helper") {
		_ = app.HandleKey(tern.Key{Name: "backspace"})
	}

	// 5. `/login` opens Auth Picker and `/logout` invokes ACP logout RPC.
	app.SubmitPrompt("/login")
	waitUntil(t, 2*time.Second, "/login opened Auth Picker", func() bool {
		wv := inspectView(t, app.SnapshotView())
		picker := findWireNodeByID(wv.Layer, "layer.picker")
		if picker == nil {
			return false
		}
		raw, _ := json.Marshal(picker)
		return strings.Contains(string(raw), "Antigravity Authentication") &&
			strings.Contains(string(raw), "Google Account")
	})
	if err := app.HandleKey(tern.Key{Name: "escape"}); err != nil {
		t.Fatal(err)
	}
	app.SubmitPrompt("/logout")
	waitUntil(t, 2*time.Second, "/logout called ACP logout RPC", func() bool {
		return logoutCalls.Load() == 1
	})

	// 6. Close app1 via `/exit` and verify persisted prompt history reloads in a fresh NewApp (excluding /exit).
	app.SubmitPrompt("/exit")
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("app1 RunTSP exited with error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for app1 exit")
	}

	savedHist, err := acp.LoadPromptHistory(stateDir, ws)
	if err != nil {
		t.Fatalf("LoadPromptHistory: %v", err)
	}
	if slices.Contains(savedHist, "/exit") {
		t.Fatalf("expected /exit excluded from persisted prompt history, got %v", savedHist)
	}
	for _, want := range []string{"/rename Wave 2 Ship Ready", "/diff --staged", "inspect all visual outputs"} {
		if !slices.Contains(savedHist, want) {
			t.Fatalf("expected %q in persisted prompt history, got %v", want, savedHist)
		}
	}

	app2 := ui.NewApp(ctx, ui.Options{
		Cwd:          ws,
		HomeDir:      home,
		StateDir:     stateDir,
		StartBackend: startMockBackend,
	})
	if err := app2.HandleKey(tern.Key{Name: "up"}); err != nil {
		t.Fatal(err)
	}
	wv2 := inspectView(t, app2.SnapshotView())
	ed2 := findWireNodeByID(wv2.Dock, "dock.composer.body.input")
	if ed2 == nil || ed2.P["text"] != "/logout" {
		t.Fatalf("expected fresh NewApp Up key to recall latest persisted prompt '/logout', got %+v", ed2)
	}
}
