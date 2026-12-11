package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

// RunBangShellCommand executes a local `!<command>` directly inside the active
// workspace without consuming an LLM turn, binding the child process via
// `pathutil.BindKillOnClose`, rendering live output in a native `ui.Tool` card,
// and allowing `Esc` / `Ctrl+C` interruption.
func (a *App) RunBangShellCommand(rawCmd string) {
	cmdLine := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rawCmd), "!"))
	if cmdLine == "" {
		return
	}

	now := time.Now()
	cmdCtx, cmdCancel := context.WithCancel(a.ctx)

	a.mu.Lock()
	a.seqCounter++
	tid := fmt.Sprintf("t%d", a.seqCounter)
	toolEntry := &ToolEntry{
		ID:         tid + "_bang",
		Name:       "run_command",
		Title:      cmdLine,
		Kind:       "execute",
		Status:     "in_progress",
		Target:     cmdLine,
		TargetKind: ui.TargetCommand,
		Command:    cmdLine,
		StartedAt:  now,
	}
	turn := &ConversationTurn{
		ID: tid,
		User: &TurnItem{
			ID:        tid + "_u",
			Kind:      ItemUser,
			Text:      "!" + cmdLine,
			StartedAt: now,
		},
		Items: []*TurnItem{{
			ID:        tid + "_it",
			Kind:      ItemTool,
			StartedAt: now,
			Tool:      toolEntry,
		}},
	}
	a.turns = append(a.turns, turn)
	a.bangRunning = true
	a.running = true
	a.turnStart = now
	a.localCmdCancel = cmdCancel
	a.lastAct = Activity{State: "working"}
	cwd := a.cwd
	a.mu.Unlock()
	a.requestRedraw()

	go func() {
		defer cmdCancel()
		cmd := buildPlatformShellCommand(cmdCtx, cwd, cmdLine)
		cmd.WaitDelay = 500 * time.Millisecond
		tree := pathutil.NewProcessTree(cmd)
		defer tree.Close()

		pr, pw := io.Pipe()
		cmd.Stdout = pw
		cmd.Stderr = pw

		const (
			maxBangOutputBytes    = 2 * 1024 * 1024 // 2 MiB output cap
			bangInitialFlushDelay = 60 * time.Millisecond
			bangStreamFlushPeriod = 40 * time.Millisecond
		)
		var (
			outMu     sync.Mutex
			outBuf    bytes.Buffer
			truncated bool
		)
		flushCh := make(chan struct{}, 1)
		readDone := make(chan struct{})
		flushDone := make(chan struct{})

		go func() {
			defer close(flushDone)
			var timer *time.Timer
			var timerC <-chan time.Time
			dirty := false
			flushedOnce := false

			stopTimer := func() {
				if timer != nil {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timerC = nil
				}
			}
			defer stopTimer()

			for {
				select {
				case <-readDone:
					return
				case <-flushCh:
					dirty = true
					if timerC == nil {
						delay := bangStreamFlushPeriod
						if !flushedOnce {
							delay = bangInitialFlushDelay
						}
						if timer == nil {
							timer = time.NewTimer(delay)
						} else {
							timer.Reset(delay)
						}
						timerC = timer.C
					}
				case <-timerC:
					timerC = nil
					if !dirty {
						continue
					}
					dirty = false
					flushedOnce = true
					outMu.Lock()
					snapshot := outBuf.String()
					if truncated {
						snapshot += "\n… [output truncated at 2 MiB]"
					}
					outMu.Unlock()
					a.mu.Lock()
					toolEntry.setOutput(snapshot)
					a.mu.Unlock()
					a.requestRedraw()
				}
			}
		}()

		go func() {
			defer close(readDone)
			chunk := make([]byte, 4096)
			for {
				n, rErr := pr.Read(chunk)
				if n > 0 {
					outMu.Lock()
					if outBuf.Len() < maxBangOutputBytes {
						rem := maxBangOutputBytes - outBuf.Len()
						if n > rem {
							outBuf.Write(chunk[:rem])
							truncated = true
						} else {
							outBuf.Write(chunk[:n])
						}
					} else {
						truncated = true
					}
					outMu.Unlock()
					select {
					case flushCh <- struct{}{}:
					default:
					}
				}
				if rErr != nil {
					return
				}
			}
		}()

		err := cmd.Start()
		if err == nil {
			_ = tree.Attach(cmd.Process)
			err = cmd.Wait()
		}
		_ = tree.Close()
		_ = pw.Close()
		<-readDone
		<-flushDone
		_ = pr.Close()

		ended := time.Now()
		outMu.Lock()
		finalOut := outBuf.String()
		if truncated {
			finalOut += "\n… [output truncated at 2 MiB]"
		}
		outMu.Unlock()

		exitCode := 0
		status := "completed"
		aborted := false
		switch {
		case errors.Is(cmdCtx.Err(), context.Canceled):
			status = "cancelled"
			aborted = true
		case err != nil:
			status = "failed"
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = 1
				if finalOut == "" {
					finalOut = err.Error()
				}
			}
		}

		a.mu.Lock()
		toolEntry.setOutput(finalOut)
		toolEntry.Status = status
		toolEntry.EndedAt = ended
		toolEntry.ExitCode = &exitCode
		turn.Footer = &TurnFooter{
			Duration: ended.Sub(now),
			Aborted:  aborted,
		}
		a.localCmdCancel = nil
		a.bangRunning = false
		a.running = len(a.inFlightPrompts) > 0
		if status == "failed" {
			a.lastAct = Activity{State: "idle"}
		} else {
			a.lastAct = Activity{State: "done"}
		}

		var nextLaunch promptLaunch
		var nextItem *queuedPrompt
		if !aborted && len(a.inFlightPrompts) == 0 {
			var nextTurn *ConversationTurn
			nextTurn, nextItem = a.dequeueNextEntryLocked()
			if nextTurn != nil && nextItem != nil && !nextItem.IsBang {
				nextLaunch = a.registerPromptLocked(nextTurn, nextItem.Text, nextItem.Images, false)
			}
		}
		a.mu.Unlock()
		a.requestRedraw()
		go a.probeGitBranchAsync()

		if nextItem != nil && nextItem.IsBang {
			go a.RunBangShellCommand(nextItem.Text)
		} else if nextLaunch.ReqID != 0 {
			a.launchPrompt(nextLaunch)
		}
	}()
}

func buildPlatformShellCommand(ctx context.Context, cwd, cmdLine string) *exec.Cmd {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		if pwsh, err := exec.LookPath("pwsh.exe"); err == nil {
			cmd = pathutil.BackgroundCommandContext(ctx, pwsh, "-NoLogo", "-NoProfile", "-Command", cmdLine)
		} else {
			cmd = pathutil.BackgroundCommandContext(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-Command", cmdLine)
		}
	} else {
		sh := firstNonEmptyStr(os.Getenv("SHELL"), "/bin/sh")
		cmd = pathutil.BackgroundCommandContext(ctx, sh, "-c", cmdLine)
	}
	cmd.Dir = filepath.Clean(cwd)
	return cmd
}
