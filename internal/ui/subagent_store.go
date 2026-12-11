package ui

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
)

const (
	subagentMaxPeekEvents      = 8
	subagentMaxTranscriptBytes = 4 * 1024 * 1024
	subagentMaxToolOutputLines = 60
	subagentMaxSpanCount       = 120
	subagentSendGraceWindow    = 4 * time.Second
)

// SubagentMsgKind classifies one normalized item parsed from a child agent's
// `.system_generated/logs/transcript.jsonl`.
type SubagentMsgKind int

const (
	SubagentMsgTask SubagentMsgKind = iota
	SubagentMsgMessage
	SubagentMsgThought
	SubagentMsgTool
	SubagentMsgAssistant
)

// SubagentMessage is one displayable block rendered inside the live read-only
// subagent transcript view.
type SubagentMessage struct {
	ID        string
	Kind      SubagentMsgKind
	Sender    string
	Text      string
	ToolName  string
	Target    string
	Command   string
	Output    string
	ExitCode  *int
	Status    string // "running", "done", "error"
	Model     string
	Time      string
	StartedAt time.Time
	EndedAt   time.Time
}

// SubagentEvent is one concise recent step surfaced inside `omp.tray.peek`.
type SubagentEvent struct {
	ID     string
	Tool   string
	Target string
	State  string // "run", "ok", "err"
	Time   string
}

// SubagentTapeSpan is one timed activity span fed to Tern's native `omp.tape`.
type SubagentTapeSpan struct {
	ID       string
	T0Ms     int64
	T1Ms     int64 // 0 while still open/running
	State    string
	Label    string
	FilePath string
}

// SubagentRecord aggregates live identity, status, telemetry, recent events,
// Work Tape spans, and parsed transcript turns for one subagent or swarm worker.
type SubagentRecord struct {
	ID              string
	Ref             string // stable human-readable ref matching `omp.composer.agent`
	DisplayName     string
	Role            string
	AgentType       string
	Source          string // "subagent" or "swarm"
	ConversationID  string
	TranscriptPath  string
	ToolCallID      string
	Task            string
	Model           string
	Workspace       string
	Status          string // "failed", "running", "queued", "done", "stopped"
	DoingLine       string
	DoingTitle      string
	ErrorLine       string
	FinalReply      string
	ParentMessage   string
	ParentMessageAt time.Time
	ToolCount       int
	InputTokens     int64
	CacheReadTokens int64
	OutputTokens    int64
	TotalTokens     int64
	ContextTokens   int64
	StartedAt       time.Time
	EndedAt         time.Time
	LastActiveAt    time.Time
	Order           int
	Dismissed       bool
	HasTranscript   bool
	Truncated       bool
	RecentEvents    []SubagentEvent
	Spans           []SubagentTapeSpan
	Messages        []SubagentMessage
}

func (r *SubagentRecord) isActive() bool {
	return r != nil && (r.Status == "running" || r.Status == "queued")
}

func (r *SubagentRecord) hasPeek() bool {
	if r == nil {
		return false
	}
	return len(r.RecentEvents) > 0 || strings.TrimSpace(r.Task) != "" || strings.TrimSpace(r.FinalReply) != "" || strings.TrimSpace(r.ParentMessage) != ""
}

func (r *SubagentRecord) modelBadge() string {
	return firstNonEmptyStr(compactSwarmModelBadge(r.Model), strings.TrimSpace(r.Model))
}

func (r *SubagentRecord) statsLine() string {
	if r == nil {
		return ""
	}
	if r.TotalTokens > 0 {
		return strings.ToUpper(compactCount(r.TotalTokens)) + " tok"
	}
	if r.ContextTokens > 0 {
		return strings.ToUpper(compactCount(r.ContextTokens)) + " ctx"
	}
	return strings.TrimSpace(r.AgentType)
}

func (r *SubagentRecord) durationMs(now time.Time) (elapsed float64, running bool) {
	if r == nil || r.StartedAt.IsZero() {
		return 0, false
	}
	if r.isActive() {
		return float64(max(int64(0), now.Sub(r.StartedAt).Milliseconds())), true
	}
	end := r.EndedAt
	if end.IsZero() || end.Before(r.StartedAt) {
		end = r.LastActiveAt
	}
	if end.IsZero() || end.Before(r.StartedAt) {
		return 0, false
	}
	return float64(end.Sub(r.StartedAt).Milliseconds()), false
}

type discoveredParentSubagent struct {
	ConversationID  string
	TranscriptPath  string
	Role            string
	AgentType       string
	Task            string
	Model           string
	Workspace       string
	CreatedAt       time.Time
	ManagedState    string
	ManagedDetail   string
	ManagedAt       time.Time
	ManagedKilled   bool
	ParentMessage   string
	ParentMessageAt time.Time
	Order           int
}

type observedACPSubagent struct {
	ToolCallID     string
	ConversationID string
	TranscriptPath string
	Role           string
	AgentType      string
	Task           string
	Model          string
	Workspace      string
	Status         string // raw ACP status
	Output         string
	StartedAt      time.Time
	EndedAt        time.Time
	Order          int
}

type parsedChildTranscript struct {
	ConversationID  string
	Path            string
	Model           string
	Task            string
	FinalReply      string
	ErrorLine       string
	CurrentTool     string
	CurrentTarget   string
	LastStatus      string // "running", "done", "error"
	LastStepKind    string // "planner_text", "planner_tools", "planner_send_only", "generic", "generic_send", "system"
	ToolCount       int
	InputTokens     int64
	CacheReadTokens int64
	OutputTokens    int64
	TotalTokens     int64
	ContextTokens   int64
	StartedAt       time.Time
	EndedAt         time.Time
	LastActiveAt    time.Time
	ModTime         time.Time
	Truncated       bool
	RecentEvents    []SubagentEvent
	Spans           []SubagentTapeSpan
	Messages        []SubagentMessage
}

// SubagentState holds incremental disk sync caches, live ACP observations, and
// native `omp.tray` / read-only transcript viewer UI state.
type SubagentState struct {
	Records     []*SubagentRecord
	ViewingRef  string
	PeekRef     string
	TapeOpen    bool
	TrayMounted bool
	FocusSeq    int

	dismissed            map[string]bool
	refByID              map[string]string
	usedRefs             map[string]string
	watchedSessionID     string
	parentTranscriptPath string
	parentStamp          fileStamp
	parentItems          []*discoveredParentSubagent
	ParentContextTokens  int64
	ParentPlan           []acp.PlanEntry
	acpItems             map[string]*observedACPSubagent
	acpOrder             []string
	nextACPOrder         int
	childCache           map[string]*parsedChildTranscript
	childStamps          map[string]fileStamp
	lastSwarmSig         string
}

func newSubagentState() SubagentState {
	return SubagentState{
		dismissed:   make(map[string]bool),
		refByID:     make(map[string]string),
		usedRefs:    make(map[string]string),
		acpItems:    make(map[string]*observedACPSubagent),
		childCache:  make(map[string]*parsedChildTranscript),
		childStamps: make(map[string]fileStamp),
	}
}

// Reset clears all tracked subagents and closes any active peek, viewer, or tape.
func (s *SubagentState) Reset() {
	*s = newSubagentState()
}

func (s *SubagentState) ensureMaps() {
	if s.dismissed == nil {
		s.dismissed = make(map[string]bool)
	}
	if s.refByID == nil {
		s.refByID = make(map[string]string)
	}
	if s.usedRefs == nil {
		s.usedRefs = make(map[string]string)
	}
	if s.acpItems == nil {
		s.acpItems = make(map[string]*observedACPSubagent)
	}
	if s.childCache == nil {
		s.childCache = make(map[string]*parsedChildTranscript)
	}
	if s.childStamps == nil {
		s.childStamps = make(map[string]fileStamp)
	}
}

// HasActive reports whether any tracked subagent or swarm worker is currently queued or running.
func (s *SubagentState) HasActive() bool {
	for _, r := range s.Records {
		if r.isActive() {
			return true
		}
	}
	return false
}

// VisibleRecords returns non-dismissed subagents ordered for `omp.tray`
// (most urgent first: failed, running, queued, done, stopped).
func (s *SubagentState) VisibleRecords() []*SubagentRecord {
	if len(s.Records) == 0 {
		return nil
	}
	out := make([]*SubagentRecord, 0, len(s.Records))
	for _, r := range s.Records {
		if r != nil && !r.Dismissed {
			out = append(out, r)
		}
	}
	return out
}

// RecordByRef locates a tracked subagent by its tray ref.
func (s *SubagentState) RecordByRef(ref string) *SubagentRecord {
	target := strings.TrimSpace(ref)
	if target == "" {
		return nil
	}
	for _, r := range s.Records {
		if r != nil && (r.Ref == target || (r.ConversationID != "" && r.ConversationID == target)) {
			return r
		}
	}
	return nil
}

// RecordForToolEntry resolves the best matching tracked subagent for an inline
// transcript `ToolEntry` representing `invoke_subagent` or `run_workflow`.
func (s *SubagentState) RecordForToolEntry(t *ToolEntry, occurrenceByRole int) *SubagentRecord {
	if t == nil || len(s.Records) == 0 {
		return nil
	}
	if t.SubagentConversationID != "" {
		for _, r := range s.Records {
			if r.ConversationID == t.SubagentConversationID {
				return r
			}
		}
	}
	if t.ID != "" {
		for _, r := range s.Records {
			if r.ToolCallID == t.ID {
				return r
			}
		}
	}
	role := strings.TrimSpace(t.SubagentRole)
	if role != "" {
		seen := 0
		for _, r := range s.Records {
			if r.Source == "subagent" && strings.EqualFold(r.Role, role) {
				if seen == occurrenceByRole {
					return r
				}
				seen++
			}
		}
	}
	return nil
}

// Dismiss marks a settled subagent hidden from the tray strip.
func (s *SubagentState) Dismiss(ref string) bool {
	s.ensureMaps()
	rec := s.RecordByRef(ref)
	if rec == nil || rec.isActive() {
		return false
	}
	s.dismissed[rec.ID] = true
	rec.Dismissed = true
	if s.PeekRef == rec.Ref {
		s.PeekRef = ""
	}
	if s.ViewingRef == rec.Ref {
		s.ViewingRef = ""
	}
	return true
}

// ObserveToolCall updates live in-memory metadata for an `invoke_subagent` or
// `run_workflow` ACP tool call and extracts `conversationId` when present in output.
func (s *SubagentState) ObserveToolCall(e *ToolEntry, tc acp.ToolCallPayload, swarm *SwarmState, now time.Time) bool {
	if e == nil {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(e.Name))
	if lower != "invoke_subagent" && lower != "run_workflow" {
		return false
	}
	s.ensureMaps()
	callID := strings.TrimSpace(e.ID)
	if callID == "" {
		return false
	}
	obs, exists := s.acpItems[callID]
	if !exists {
		s.nextACPOrder++
		obs = &observedACPSubagent{
			ToolCallID: callID,
			StartedAt:  e.StartedAt,
			Order:      s.nextACPOrder,
		}
		if obs.StartedAt.IsZero() {
			obs.StartedAt = e.QueuedAt
		}
		if obs.StartedAt.IsZero() {
			obs.StartedAt = now
		}
		s.acpItems[callID] = obs
		s.acpOrder = append(s.acpOrder, callID)
	}
	if e.SubagentRole != "" {
		obs.Role = unquoteTranscriptString(e.SubagentRole)
	}
	if e.SubagentType != "" {
		obs.AgentType = unquoteTranscriptString(e.SubagentType)
	}
	if prompt, ok := stringArg(tc.Args, "Prompt", "brief", "title", "Description"); ok {
		obs.Task = unquoteTranscriptString(prompt)
	} else if e.SubagentTask != "" && obs.Task == "" {
		obs.Task = unquoteTranscriptString(e.SubagentTask)
	}
	if e.SubagentModel != "" {
		obs.Model = unquoteTranscriptString(e.SubagentModel)
	}
	if e.SubagentWorkspace != "" {
		obs.Workspace = unquoteTranscriptString(e.SubagentWorkspace)
	}
	if e.Status != "" {
		obs.Status = e.Status
	}
	if out := e.cleanOutputText(); out != "" {
		obs.Output = out
		if cid, logPath, ok := extractSubagentCreatedPayload(out); ok {
			obs.ConversationID = cid
			e.SubagentConversationID = cid
			if logPath != "" {
				obs.TranscriptPath = logPath
			}
		}
	}
	if obs.ConversationID == "" && len(tc.RawOutput) > 0 {
		if cid, logPath, ok := extractSubagentCreatedPayload(string(tc.RawOutput)); ok {
			obs.ConversationID = cid
			e.SubagentConversationID = cid
			if logPath != "" {
				obs.TranscriptPath = logPath
			}
		}
	}
	if !e.StartedAt.IsZero() && obs.StartedAt.IsZero() {
		obs.StartedAt = e.StartedAt
	}
	if !e.EndedAt.IsZero() {
		obs.EndedAt = e.EndedAt
	}
	s.rebuildRecords(swarm, now)
	return true
}

// SyncFromDisk refreshes parent and child `transcript.jsonl` files for sessionID
// alongside active Swarm members whenever disk stamps change.
func (s *SubagentState) SyncFromDisk(sessionID, homeDir string, extraBrainRoots []string, swarm *SwarmState, force bool) bool {
	s.ensureMaps()
	roots := resolveBrainRoots(homeDir, extraBrainRoots)
	sid := strings.TrimSpace(sessionID)
	changed := false

	if sid != s.watchedSessionID {
		s.watchedSessionID = sid
		s.parentTranscriptPath = ""
		s.parentStamp = fileStamp{}
		s.parentItems = nil
		s.ParentContextTokens = 0
		s.ParentPlan = nil
		clear(s.childCache)
		clear(s.childStamps)
		changed = true
	}

	if sid != "" {
		pPath := s.parentTranscriptPath
		if pPath == "" {
			pPath = locateTranscriptFile(sid, roots)
		}
		if pPath != "" {
			if st, ok := statStamp(pPath); ok && (force || pPath != s.parentTranscriptPath || st != s.parentStamp) {
				if parsedParent, err := parseParentSubagentTranscript(pPath, roots); err == nil {
					s.parentTranscriptPath = pPath
					s.parentStamp = st
					s.parentItems = parsedParent.Items
					s.ParentContextTokens = parsedParent.ContextTokens
					s.ParentPlan = parsedParent.Plan
					changed = true
				}
			}
		}
	}

	// Collect all candidate child conversation IDs and optional transcript paths.
	candidates := make(map[string]string)
	for _, pi := range s.parentItems {
		if pi.ConversationID != "" {
			candidates[pi.ConversationID] = pi.TranscriptPath
		}
	}
	for _, obs := range s.acpItems {
		if obs.ConversationID != "" && candidates[obs.ConversationID] == "" {
			candidates[obs.ConversationID] = sanitizeBrainTranscriptPath(obs.TranscriptPath, roots)
		}
	}
	if swarm != nil {
		for _, m := range swarm.Members {
			if m.Role == "coordinator" || strings.TrimSpace(m.ConversationID) == "" {
				continue
			}
			if _, exists := candidates[m.ConversationID]; !exists {
				candidates[m.ConversationID] = ""
			}
		}
	}

	for cid, hintPath := range candidates {
		cPath := hintPath
		if cPath == "" {
			cPath = locateTranscriptFile(cid, roots)
		}
		if cPath == "" {
			continue
		}
		st, ok := statStamp(cPath)
		if !ok {
			continue
		}
		if !force && st == s.childStamps[cid] && s.childCache[cid] != nil {
			continue
		}
		parsed, err := parseChildSubagentTranscript(cPath, cid, time.Unix(0, st.modNano))
		if err != nil {
			continue
		}
		s.childCache[cid] = parsed
		s.childStamps[cid] = st
		changed = true
	}

	swSig := computeSwarmMembersSig(swarm)
	if swSig != s.lastSwarmSig {
		s.lastSwarmSig = swSig
		changed = true
	}

	if changed || force {
		s.rebuildRecords(swarm, time.Now())
	}
	return changed
}

func (s *SubagentState) migrateRecordIdentity(oldID, newID string) {
	if oldID == "" || newID == "" || oldID == newID {
		return
	}
	s.ensureMaps()
	if s.dismissed[oldID] {
		s.dismissed[newID] = true
		delete(s.dismissed, oldID)
	}
	if oldRef, ok := s.refByID[oldID]; ok {
		delete(s.refByID, oldID)
		if _, hasNew := s.refByID[newID]; !hasNew {
			s.refByID[newID] = oldRef
			s.usedRefs[strings.ToLower(oldRef)] = newID
		} else if s.usedRefs[strings.ToLower(oldRef)] == oldID {
			delete(s.usedRefs, strings.ToLower(oldRef))
		}
	}
}

func (s *SubagentState) assignStableRef(id, preferredName string) string {
	s.ensureMaps()
	if existing, ok := s.refByID[id]; ok && existing != "" {
		return existing
	}
	base := strings.TrimSpace(truncateSingleLine(preferredName, 40))
	if base == "" {
		base = "Subagent"
	}
	cand := base
	for n := 2; ; n++ {
		owner, taken := s.usedRefs[strings.ToLower(cand)]
		if !taken || owner == id {
			s.refByID[id] = cand
			s.usedRefs[strings.ToLower(cand)] = id
			return cand
		}
		cand = fmt.Sprintf("%s #%d", base, n)
	}
}

func (s *SubagentState) rebuildRecords(swarm *SwarmState, now time.Time) {
	s.ensureMaps()
	byID := make(map[string]*SubagentRecord)
	orderSeq := 0

	// 1. Subagents discovered from parent `transcript.jsonl`.
	parentByRoleUnmatched := make([]*discoveredParentSubagent, 0, len(s.parentItems))
	for _, pi := range s.parentItems {
		if pi.ConversationID == "" {
			continue
		}
		orderSeq++
		role := firstNonEmptyStr(pi.Role, "Subagent")
		rec := &SubagentRecord{
			ID:              pi.ConversationID,
			DisplayName:     role,
			Role:            role,
			AgentType:       pi.AgentType,
			Source:          "subagent",
			ConversationID:  pi.ConversationID,
			TranscriptPath:  pi.TranscriptPath,
			Task:            pi.Task,
			Model:           pi.Model,
			Workspace:       pi.Workspace,
			ParentMessage:   pi.ParentMessage,
			ParentMessageAt: pi.ParentMessageAt,
			StartedAt:       pi.CreatedAt,
			LastActiveAt:    pi.CreatedAt,
			Order:           orderSeq,
		}
		s.applyChildAndStatus(rec, pi.ManagedState, pi.ManagedDetail, pi.ManagedAt, pi.ManagedKilled, "", now)
		byID[rec.ID] = rec
		parentByRoleUnmatched = append(parentByRoleUnmatched, pi)
	}

	// 2. Merge live ACP `invoke_subagent` / `run_workflow` observations.
	claimedParent := make(map[string]bool)
	for _, callID := range s.acpOrder {
		obs := s.acpItems[callID]
		if obs == nil {
			continue
		}
		var target *SubagentRecord
		if obs.ConversationID != "" {
			target = byID[obs.ConversationID]
			if target != nil {
				claimedParent[obs.ConversationID] = true
			}
		}
		if target == nil && obs.Role != "" {
			for _, pi := range parentByRoleUnmatched {
				if claimedParent[pi.ConversationID] {
					continue
				}
				if strings.EqualFold(pi.Role, obs.Role) {
					target = byID[pi.ConversationID]
					claimedParent[pi.ConversationID] = true
					obs.ConversationID = pi.ConversationID
					break
				}
			}
		}
		if target != nil {
			s.migrateRecordIdentity("call:"+obs.ToolCallID, target.ID)
			target.ToolCallID = obs.ToolCallID
			if target.Task == "" && obs.Task != "" {
				target.Task = obs.Task
			}
			if target.AgentType == "" && obs.AgentType != "" {
				target.AgentType = obs.AgentType
			}
			if target.Model == "" && obs.Model != "" {
				target.Model = obs.Model
			}
			if target.Workspace == "" && obs.Workspace != "" {
				target.Workspace = obs.Workspace
			}
			if target.StartedAt.IsZero() && !obs.StartedAt.IsZero() {
				target.StartedAt = obs.StartedAt
			}
			continue
		}

		orderSeq++
		id := firstNonEmptyStr(obs.ConversationID, "call:"+obs.ToolCallID)
		role := firstNonEmptyStr(obs.Role, "Subagent")
		rec := &SubagentRecord{
			ID:             id,
			DisplayName:    role,
			Role:           role,
			AgentType:      obs.AgentType,
			Source:         "subagent",
			ConversationID: obs.ConversationID,
			TranscriptPath: obs.TranscriptPath,
			ToolCallID:     obs.ToolCallID,
			Task:           obs.Task,
			Model:          obs.Model,
			Workspace:      obs.Workspace,
			StartedAt:      obs.StartedAt,
			EndedAt:        obs.EndedAt,
			LastActiveAt:   obs.StartedAt,
			Order:          orderSeq,
		}
		s.applyChildAndStatus(rec, "", "", time.Time{}, false, obs.Status, now)
		if obs.Output != "" && rec.FinalReply == "" && !strings.Contains(obs.Output, "Created the following subagent:") {
			rec.FinalReply = firstLineSummary(obs.Output, 160)
		}
		byID[id] = rec
	}

	// 3. Merge Swarm workers (excluding coordinator) so `/swarm` workers appear
	// in the same unified `omp.tray` bar with live transcript peeking & viewing.
	if swarm != nil {
		for _, m := range swarm.Members {
			if m.Role == "coordinator" || strings.TrimSpace(m.Name) == "" {
				continue
			}
			id := firstNonEmptyStr(strings.TrimSpace(m.ConversationID), "swarm:"+strings.ToLower(m.Name))
			if existing, ok := byID[id]; ok {
				existing.Source = "swarm"
				if existing.Model == "" && m.Model != "" {
					existing.Model = m.Model
				}
				if existing.Task == "" && m.Task != "" {
					existing.Task = m.Task
				}
				if m.Killed {
					if m.HasDonePost {
						existing.Status = "done"
					} else {
						existing.Status = "stopped"
					}
				} else if m.Status == "working" {
					existing.Status = "running"
				}
				continue
			}
			orderSeq++
			display := "@" + m.Name
			rec := &SubagentRecord{
				ID:             id,
				DisplayName:    display,
				Role:           m.Name,
				AgentType:      "swarm",
				Source:         "swarm",
				ConversationID: strings.TrimSpace(m.ConversationID),
				Task:           firstNonEmptyStr(m.Task, m.LastPostLine),
				Model:          m.Model,
				Workspace:      m.WorkspaceMode,
				FinalReply:     m.LastPostLine,
				StartedAt:      swarm.CreatedAt,
				Order:          orderSeq,
			}
			s.applyChildAndStatus(rec, "", "", time.Time{}, m.Killed, "", now)
			switch {
			case m.Killed && m.HasDonePost:
				rec.Status = "done"
			case m.Killed:
				rec.Status = "stopped"
			case m.Status == "working":
				rec.Status = "running"
			case m.Status == "stopped":
				rec.Status = "stopped"
			case m.HasDonePost:
				rec.Status = "done"
			case !rec.HasTranscript:
				rec.Status = "done"
			}
			byID[id] = rec
		}
	}

	records := make([]*SubagentRecord, 0, len(byID))
	for _, rec := range byID {
		rec.Ref = s.assignStableRef(rec.ID, rec.DisplayName)
		rec.Dismissed = s.dismissed[rec.ID]
		populateSubagentDoingLine(rec)
		records = append(records, rec)
	}

	sort.SliceStable(records, func(i, j int) bool {
		ri, rj := trayStatusRank(records[i].Status), trayStatusRank(records[j].Status)
		if ri != rj {
			return ri < rj
		}
		return records[i].Order < records[j].Order
	})

	s.Records = records
	if s.PeekRef != "" && s.RecordByRef(s.PeekRef) == nil {
		s.PeekRef = ""
	}
	if s.ViewingRef != "" && s.RecordByRef(s.ViewingRef) == nil {
		s.ViewingRef = ""
	}
}

func (s *SubagentState) applyChildAndStatus(
	rec *SubagentRecord,
	managedState, managedDetail string,
	managedAt time.Time,
	managedKilled bool,
	rawACPStatus string,
	now time.Time,
) {
	child := s.childCache[rec.ConversationID]
	if child != nil {
		rec.HasTranscript = true
		rec.TranscriptPath = firstNonEmptyStr(child.Path, rec.TranscriptPath)
		rec.Model = firstNonEmptyStr(child.Model, rec.Model)
		if rec.Task == "" && child.Task != "" {
			rec.Task = child.Task
		}
		rec.FinalReply = firstNonEmptyStr(child.FinalReply, rec.FinalReply)
		rec.ErrorLine = child.ErrorLine
		rec.ToolCount = child.ToolCount
		rec.InputTokens = child.InputTokens
		rec.CacheReadTokens = child.CacheReadTokens
		rec.OutputTokens = child.OutputTokens
		rec.TotalTokens = child.TotalTokens
		rec.ContextTokens = child.ContextTokens
		rec.Truncated = child.Truncated
		rec.RecentEvents = child.RecentEvents
		rec.Spans = child.Spans
		rec.Messages = child.Messages
		if !child.StartedAt.IsZero() && (rec.StartedAt.IsZero() || child.StartedAt.Before(rec.StartedAt)) {
			rec.StartedAt = child.StartedAt
		}
		if !child.LastActiveAt.IsZero() {
			rec.LastActiveAt = child.LastActiveAt
		}
		if !child.EndedAt.IsZero() {
			rec.EndedAt = child.EndedAt
		}
		if child.CurrentTool != "" {
			line := child.CurrentTool
			if child.CurrentTarget != "" {
				line += " · " + child.CurrentTarget
			}
			rec.DoingLine = line
			rec.DoingTitle = line
		}
	}

	parentRepliedAfterLast := !rec.ParentMessageAt.IsZero() && (child == nil || child.LastActiveAt.IsZero() || !child.LastActiveAt.After(rec.ParentMessageAt.Add(time.Second)))

	status := "running"
	switch {
	case managedKilled:
		status = "stopped"
	case child != nil:
		switch {
		case child.LastStatus == "error":
			status = "failed"
		case child.LastStatus == "running":
			status = "running"
		case child.LastStepKind == "planner_text":
			status = "done"
		case child.LastStepKind == "planner_send_only" && parentRepliedAfterLast:
			status = "done"
		case child.LastStepKind == "generic_send" && parentRepliedAfterLast && (strings.EqualFold(managedState, "idle") || now.Sub(child.ModTime) >= subagentSendGraceWindow):
			status = "done"
		case child.LastStepKind == "planner_tools" || child.LastStepKind == "planner_send_only" || child.LastStepKind == "generic" || child.LastStepKind == "generic_send" || child.LastStepKind == "system":
			status = "running"
		default:
			status = "done"
		}
		if managedState != "" && !managedAt.IsZero() && (child.LastActiveAt.IsZero() || !child.LastActiveAt.After(managedAt)) {
			mapped := mapManagedSubagentState(managedState, status)
			settledFinalText := child.LastStepKind == "planner_text" && child.LastStatus == "done"
			staleSendMsg := mapped == "running" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(managedDetail)), "send_message") && parentRepliedAfterLast
			if mapped == "stopped" || mapped == "done" || mapped == "failed" || (!settledFinalText && !staleSendMsg) {
				status = mapped
			}
		}
	case managedState != "":
		status = mapManagedSubagentState(managedState, "running")
	case parentRepliedAfterLast:
		status = "done"
	default:
		switch strings.ToLower(strings.TrimSpace(rawACPStatus)) {
		case "failed", "error":
			status = "failed"
		case "cancelled":
			status = "stopped"
		default:
			if rec.ConversationID == "" {
				status = "queued"
			} else {
				status = "running"
			}
		}
	}
	rec.Status = status

	if strings.EqualFold(managedState, "waiting_for_input") && managedDetail != "" && rec.Status == "running" {
		if child == nil || managedAt.IsZero() || !child.LastActiveAt.After(managedAt) {
			rec.DoingLine = "Waiting approval · " + managedDetail
			rec.DoingTitle = rec.DoingLine
		}
	}

	if !rec.isActive() && rec.EndedAt.IsZero() {
		if !rec.ParentMessageAt.IsZero() && rec.ParentMessageAt.After(rec.LastActiveAt) {
			rec.EndedAt = rec.ParentMessageAt
		} else {
			rec.EndedAt = rec.LastActiveAt
		}
	}
	// Close trailing span visually once the agent has settled.
	if !rec.isActive() && len(rec.Spans) > 0 && rec.Spans[len(rec.Spans)-1].T1Ms == 0 {
		spans := slices.Clone(rec.Spans)
		endMs := rec.EndedAt.UnixMilli()
		if endMs < spans[len(spans)-1].T0Ms {
			endMs = spans[len(spans)-1].T0Ms
		}
		spans[len(spans)-1].T1Ms = endMs
		if spans[len(spans)-1].State == "run" {
			if rec.Status == "failed" {
				spans[len(spans)-1].State = "err"
			} else {
				spans[len(spans)-1].State = "ok"
			}
		}
		rec.Spans = spans
	}
}

func mapManagedSubagentState(raw, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "idle", "done", "completed":
		return "done"
	case "failed", "error":
		return "failed"
	case "killed", "stopped", "cancelled":
		return "stopped"
	case "queued", "pending":
		return "queued"
	case "running", "working", "waiting_for_input":
		return "running"
	default:
		return fallback
	}
}

func populateSubagentDoingLine(rec *SubagentRecord) {
	if rec == nil {
		return
	}
	if rec.Status == "failed" && rec.ErrorLine != "" {
		rec.DoingLine = firstLineSummary(rec.ErrorLine, 96)
		rec.DoingTitle = rec.ErrorLine
		return
	}
	if rec.isActive() && rec.DoingLine != "" {
		rec.DoingLine = truncateSingleLine(rec.DoingLine, 96)
		return
	}
	if summary := firstLineSummary(firstNonEmptyStr(rec.Task, rec.ParentMessage, rec.FinalReply, rec.DoingLine), 96); summary != "" {
		rec.DoingLine = summary
		rec.DoingTitle = firstNonEmptyStr(truncateSingleLine(rec.Task, 200), summary)
		return
	}
	rec.DoingLine = firstNonEmptyStr(rec.AgentType, rec.Status)
	rec.DoingTitle = rec.DoingLine
}

func trayStatusRank(status string) int {
	switch status {
	case "failed":
		return 0
	case "running":
		return 1
	case "queued":
		return 2
	case "done":
		return 3
	case "stopped":
		return 4
	default:
		return 5
	}
}

func computeSwarmMembersSig(swarm *SwarmState) string {
	if swarm == nil || len(swarm.Members) == 0 {
		return ""
	}
	var b strings.Builder
	for _, m := range swarm.Members {
		if m.Role == "coordinator" {
			continue
		}
		fmt.Fprintf(&b, "%s|%s|%s|%t|%t|%s;", m.Name, m.ConversationID, m.Status, m.Killed, m.HasDonePost, m.LastPostLine)
	}
	return b.String()
}

// pollSubagentsUnlocked performs a lock-free stat probe on the active parent
// session's transcript and all tracked child transcripts, acquiring `a.mu` only
// when a file stamp or Swarm roster actually changed.
func (a *App) pollSubagentsUnlocked() bool {
	a.mu.Lock()
	sid := strings.TrimSpace(a.sessionID)
	homeDir := a.opts.HomeDir
	extraRoots := slices.Clone(a.opts.BrainRoots)
	watchedSID := a.subagents.watchedSessionID
	parentPath := a.subagents.parentTranscriptPath
	parentSt := a.subagents.parentStamp
	childPaths := make(map[string]string, len(a.subagents.parentItems)+len(a.subagents.acpItems))
	childStamps := make(map[string]fileStamp, len(a.subagents.childStamps))
	for _, pi := range a.subagents.parentItems {
		if pi.ConversationID != "" {
			childPaths[pi.ConversationID] = pi.TranscriptPath
		}
	}
	for _, obs := range a.subagents.acpItems {
		if obs.ConversationID != "" && childPaths[obs.ConversationID] == "" {
			childPaths[obs.ConversationID] = obs.TranscriptPath
		}
	}
	for _, m := range a.swarm.Members {
		if m.Role != "coordinator" && strings.TrimSpace(m.ConversationID) != "" {
			if _, ok := childPaths[m.ConversationID]; !ok {
				childPaths[m.ConversationID] = ""
			}
		}
	}
	for k, v := range a.subagents.childStamps {
		childStamps[k] = v
	}
	prevSwarmSig := a.subagents.lastSwarmSig
	curSwarmSig := computeSwarmMembersSig(&a.swarm)
	hasRunningSend := false
	for _, r := range a.subagents.Records {
		if r.isActive() && !r.ParentMessageAt.IsZero() {
			hasRunningSend = true
			break
		}
	}
	a.mu.Unlock()

	needsSync := sid != watchedSID || curSwarmSig != prevSwarmSig || hasRunningSend
	roots := resolveBrainRoots(homeDir, extraRoots)
	if !needsSync && sid != "" {
		if parentPath == "" {
			parentPath = locateTranscriptFile(sid, roots)
		}
		if parentPath != "" {
			if st, ok := statStamp(parentPath); ok && st != parentSt {
				needsSync = true
			}
		}
	}
	if !needsSync {
		for cid, hint := range childPaths {
			cPath := sanitizeBrainTranscriptPath(hint, roots)
			if cPath == "" {
				cPath = locateTranscriptFile(cid, roots)
			}
			if cPath == "" {
				continue
			}
			if st, ok := statStamp(cPath); ok && st != childStamps[cid] {
				needsSync = true
				break
			}
		}
	}
	if !needsSync {
		return false
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if strings.TrimSpace(a.sessionID) != sid {
		return false
	}
	changed := a.subagents.SyncFromDisk(sid, a.opts.HomeDir, a.opts.BrainRoots, &a.swarm, hasRunningSend)
	if a.applyParentTranscriptTelemetryLocked() {
		changed = true
	}
	if changed {
		a.bumpViewCacheLocked()
	}
	return changed
}

type rawTranscriptLine struct {
	StepIndex       int                 `json:"step_index"`
	Source          string              `json:"source"`
	Type            string              `json:"type"`
	Status          string              `json:"status"`
	CreatedAt       string              `json:"created_at"`
	Model           string              `json:"model"`
	InputTokens     int64               `json:"input_tokens"`
	CacheReadTokens int64               `json:"cache_read_tokens"`
	OutputTokens    int64               `json:"output_tokens"`
	Thinking        string              `json:"thinking"`
	Content         string              `json:"content"`
	Response        string              `json:"response"`
	ToolCalls       []rawTranscriptCall `json:"tool_calls"`
}

type rawTranscriptCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type pendingParentInvoke struct {
	Role      string
	AgentType string
	Task      string
	Model     string
	Workspace string
	CreatedAt time.Time
}

func readBoundedFile(path string, maxBytes int64) (data []byte, truncated bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if st.Size() > maxBytes {
		if _, err := f.Seek(st.Size()-maxBytes, io.SeekStart); err != nil {
			return nil, false, err
		}
		truncated = true
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, false, err
	}
	if truncated {
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			raw = raw[nl+1:]
		}
	}
	return raw, truncated, nil
}

type parsedParentTranscript struct {
	Items         []*discoveredParentSubagent
	ContextTokens int64
	Plan          []acp.PlanEntry
}

func parseParentSubagentTranscript(path string, brainRoots []string) (parsedParentTranscript, error) {
	raw, _, err := readBoundedFile(path, subagentMaxTranscriptBytes)
	if err != nil {
		return parsedParentTranscript{}, err
	}
	byID := make(map[string]*discoveredParentSubagent)
	var ordered []*discoveredParentSubagent
	var pendingInvokes []pendingParentInvoke
	var latestContextTokens int64
	var latestPlan []acp.PlanEntry

	ensureEntry := func(cid string, createdAt time.Time) *discoveredParentSubagent {
		if existing, ok := byID[cid]; ok {
			return existing
		}
		ent := &discoveredParentSubagent{
			ConversationID: cid,
			CreatedAt:      createdAt,
			Order:          len(ordered) + 1,
		}
		byID[cid] = ent
		ordered = append(ordered, ent)
		return ent
	}

	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec rawTranscriptLine
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		ts := parseTranscriptTime(rec.CreatedAt)

		switch strings.ToUpper(rec.Type) {
		case "PLANNER_RESPONSE":
			if rec.InputTokens+rec.CacheReadTokens > 0 {
				latestContextTokens = rec.InputTokens + rec.CacheReadTokens
			}
			pendingInvokes = pendingInvokes[:0]
			for _, tc := range rec.ToolCalls {
				name := strings.ToLower(strings.TrimPrefix(tc.Name, "default_api:"))
				switch name {
				case "update_steps":
					if parsed := extractPlanEntriesFromArgs(tc.Args); len(parsed) > 0 {
						latestPlan = parsed
					}
				case "invoke_subagent":
					inv := pendingParentInvoke{
						Role:      transcriptStringArg(tc.Args, "Role", "role"),
						AgentType: transcriptStringArg(tc.Args, "TypeName", "type"),
						Task:      transcriptStringArg(tc.Args, "Prompt", "prompt"),
						Model:     transcriptStringArg(tc.Args, "Model", "model"),
						Workspace: transcriptStringArg(tc.Args, "Workspace", "workspace"),
						CreatedAt: ts,
					}
					if strings.EqualFold(inv.Model, "inherit") {
						inv.Model = ""
					}
					pendingInvokes = append(pendingInvokes, inv)
				case "manage_subagents":
					act := strings.ToLower(transcriptStringArg(tc.Args, "Action", "action"))
					switch act {
					case "kill_all":
						for _, ent := range ordered {
							ent.ManagedKilled = true
							ent.ManagedState = "killed"
							ent.ManagedAt = ts
						}
					case "kill":
						for _, cid := range transcriptStringSliceArg(tc.Args, "ConversationIds", "conversationIds") {
							if ent, ok := byID[cid]; ok {
								ent.ManagedKilled = true
								ent.ManagedState = "killed"
								ent.ManagedAt = ts
							}
						}
					}
				}
			}

		case "GENERIC":
			content := rec.Content
			if cid, logPath, ok := extractSubagentCreatedPayload(content); ok {
				createdAt, completedAt, _ := stripGenericHeader(content)
				effCreated := firstNonZeroTime(createdAt, ts, completedAt)
				ent := ensureEntry(cid, effCreated)
				if safe := sanitizeBrainTranscriptPath(logPath, brainRoots); safe != "" {
					ent.TranscriptPath = safe
				}
				if len(pendingInvokes) > 0 {
					inv := pendingInvokes[0]
					pendingInvokes = pendingInvokes[1:]
					ent.Role = firstNonEmptyStr(inv.Role, ent.Role)
					ent.AgentType = firstNonEmptyStr(inv.AgentType, ent.AgentType)
					ent.Task = firstNonEmptyStr(inv.Task, ent.Task)
					ent.Model = firstNonEmptyStr(inv.Model, ent.Model)
					ent.Workspace = firstNonEmptyStr(inv.Workspace, ent.Workspace)
					if !inv.CreatedAt.IsZero() {
						ent.CreatedAt = inv.CreatedAt
					}
				}
			}
			if listed := extractManagedSubagentsList(content); len(listed) > 0 {
				_, completedAt, _ := stripGenericHeader(content)
				snapAt := firstNonZeroTime(completedAt, ts)
				for _, item := range listed {
					cid := strings.TrimSpace(item.ConversationID)
					if cid == "" {
						continue
					}
					lastStep := parseTranscriptTime(item.LastStepTime)
					ent := ensureEntry(cid, firstNonZeroTime(lastStep, snapAt))
					ent.Role = firstNonEmptyStr(strings.TrimSpace(item.Role), ent.Role)
					ent.AgentType = firstNonEmptyStr(strings.TrimSpace(item.Type), ent.AgentType)
					if safe := sanitizeBrainTranscriptPath(item.Transcript, brainRoots); safe != "" {
						ent.TranscriptPath = safe
					}
					ent.ManagedState = strings.TrimSpace(item.State)
					ent.ManagedDetail = strings.TrimSpace(item.StateDetail)
					ent.ManagedAt = firstNonZeroTime(lastStep, snapAt)
					ent.ManagedKilled = strings.EqualFold(ent.ManagedState, "killed")
				}
			}

		case "SYSTEM_MESSAGE":
			if sender, msgTS, body, ok := parseSystemMessageBlock(rec.Content); ok {
				if ent, exists := byID[sender]; exists {
					ent.ParentMessage = strings.TrimSpace(body)
					ent.ParentMessageAt = firstNonZeroTime(msgTS, ts)
				}
			}
		}
	}

	return parsedParentTranscript{
		Items:         ordered,
		ContextTokens: latestContextTokens,
		Plan:          latestPlan,
	}, nil
}

func parseChildSubagentTranscript(path, convID string, modTime time.Time) (*parsedChildTranscript, error) {
	raw, truncated, err := readBoundedFile(path, subagentMaxTranscriptBytes)
	if err != nil {
		return nil, err
	}
	out := &parsedChildTranscript{
		ConversationID: convID,
		Path:           path,
		ModTime:        modTime,
		Truncated:      truncated,
	}

	var pendingToolIdx []int
	var pendingSpanIdx []int
	var pendingEventIdx []int
	var events []SubagentEvent
	var spans []SubagentTapeSpan
	var messages []SubagentMessage

	settlePending := func(endAt time.Time) {
		for _, idx := range pendingToolIdx {
			if idx >= 0 && idx < len(messages) {
				if messages[idx].Status == "running" {
					messages[idx].Status = "done"
				}
				if messages[idx].EndedAt.IsZero() && !endAt.IsZero() {
					messages[idx].EndedAt = endAt
				}
			}
		}
		for _, idx := range pendingSpanIdx {
			if idx >= 0 && idx < len(spans) {
				if spans[idx].State == "run" {
					spans[idx].State = "ok"
				}
				if spans[idx].T1Ms == 0 && !endAt.IsZero() {
					spans[idx].T1Ms = max(spans[idx].T0Ms, endAt.UnixMilli())
				}
			}
		}
		for _, idx := range pendingEventIdx {
			if idx >= 0 && idx < len(events) && events[idx].State == "run" {
				events[idx].State = "ok"
			}
		}
		pendingToolIdx = pendingToolIdx[:0]
		pendingSpanIdx = pendingSpanIdx[:0]
		pendingEventIdx = pendingEventIdx[:0]
	}

	lastToolWasSend := false
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec rawTranscriptLine
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		ts := parseTranscriptTime(rec.CreatedAt)
		clock := shortClockOrStamp(rec.CreatedAt)
		if !ts.IsZero() {
			if out.StartedAt.IsZero() || ts.Before(out.StartedAt) {
				out.StartedAt = ts
			}
			if ts.After(out.LastActiveAt) {
				out.LastActiveAt = ts
			}
		}
		if rec.Model != "" {
			out.Model = rec.Model
		}
		if rec.InputTokens > 0 {
			out.InputTokens += rec.InputTokens
		}
		if rec.CacheReadTokens > 0 {
			out.CacheReadTokens += rec.CacheReadTokens
		}
		if rec.OutputTokens > 0 {
			out.OutputTokens += rec.OutputTokens
		}
		stepTotal := rec.InputTokens + rec.CacheReadTokens + rec.OutputTokens
		if stepTotal > 0 {
			out.TotalTokens += stepTotal
		}
		if rec.InputTokens+rec.CacheReadTokens > 0 {
			out.ContextTokens = rec.InputTokens + rec.CacheReadTokens
		}

		stepStatus := normalizeTranscriptStepStatus(rec.Status)
		out.LastStatus = stepStatus
		recType := strings.ToUpper(rec.Type)

		switch recType {
		case "SYSTEM_MESSAGE", "USER_INPUT":
			settlePending(ts)
			body := strings.TrimSpace(rec.Content)
			sender := ""
			if recType == "SYSTEM_MESSAGE" {
				if s, msgTS, parsedBody, ok := parseSystemMessageBlock(rec.Content); ok {
					sender = s
					body = strings.TrimSpace(parsedBody)
					if !msgTS.IsZero() && out.StartedAt.IsZero() {
						out.StartedAt = msgTS
					}
				}
			}
			if body != "" {
				kind := SubagentMsgMessage
				if out.Task == "" {
					out.Task = body
					kind = SubagentMsgTask
				}
				messages = append(messages, SubagentMessage{
					ID:        fmt.Sprintf("m_%d", rec.StepIndex),
					Kind:      kind,
					Sender:    sender,
					Text:      body,
					Status:    stepStatus,
					Time:      clock,
					StartedAt: ts,
				})
			}
			out.LastStepKind = "system"
			lastToolWasSend = false

		case "PLANNER_RESPONSE":
			settlePending(ts)
			if thought := strings.TrimSpace(rec.Thinking); thought != "" {
				messages = append(messages, SubagentMessage{
					ID:        fmt.Sprintf("th_%d", rec.StepIndex),
					Kind:      SubagentMsgThought,
					Text:      thought,
					Status:    stepStatus,
					Model:     rec.Model,
					Time:      clock,
					StartedAt: ts,
				})
			}
			if reply := strings.TrimSpace(firstNonEmptyStr(rec.Response, rec.Content)); reply != "" {
				out.FinalReply = reply
				messages = append(messages, SubagentMessage{
					ID:        fmt.Sprintf("as_%d", rec.StepIndex),
					Kind:      SubagentMsgAssistant,
					Text:      reply,
					Status:    stepStatus,
					Model:     rec.Model,
					Time:      clock,
					StartedAt: ts,
				})
			}
			if len(rec.ToolCalls) > 0 {
				allSend := true
				for idx, tc := range rec.ToolCalls {
					toolName := strings.TrimPrefix(tc.Name, "default_api:")
					if !strings.EqualFold(toolName, "send_message") {
						allSend = false
					}
					unquotedArgs := unquoteTranscriptArgs(tc.Args)
					target := summarizeWorkerToolTarget(toolName, unquotedArgs)
					cmdStr := transcriptStringArg(unquotedArgs, "CommandLine", "command")
					filePath := ""
					switch strings.ToLower(toolName) {
					case "read_file", "edit_file", "write_file", "view_file":
						if p := transcriptStringArg(unquotedArgs, "Path", "AbsolutePath", "TargetFile", "file_path", "path"); p != "" {
							filePath = pathutil.NormalizeACPPath(p)
						}
					}
					if strings.EqualFold(toolName, "send_message") {
						if msg := transcriptStringArg(unquotedArgs, "Message", "message"); msg != "" {
							target = firstLineSummary(msg, 72)
							if out.FinalReply == "" {
								out.FinalReply = msg
							}
						}
					}
					toolState := "running"
					evState := "run"
					if stepStatus == "error" {
						toolState = "error"
						evState = "err"
					}
					out.ToolCount++
					out.CurrentTool = toolName
					out.CurrentTarget = target

					msg := SubagentMessage{
						ID:        fmt.Sprintf("tc_%d_%d", rec.StepIndex, idx),
						Kind:      SubagentMsgTool,
						ToolName:  toolName,
						Target:    target,
						Command:   cmdStr,
						Status:    toolState,
						Time:      clock,
						StartedAt: ts,
					}
					if strings.EqualFold(toolName, "send_message") {
						msg.Text = transcriptStringArg(unquotedArgs, "Message", "message")
					}
					messages = append(messages, msg)
					pendingToolIdx = append(pendingToolIdx, len(messages)-1)

					evID := fmt.Sprintf("ev_%d_%d", rec.StepIndex, idx)
					events = append(events, SubagentEvent{
						ID:     evID,
						Tool:   toolName,
						Target: target,
						State:  evState,
						Time:   clock,
					})
					pendingEventIdx = append(pendingEventIdx, len(events)-1)

					if !ts.IsZero() {
						label := toolName
						if target != "" {
							label = toolName + " " + target
						}
						spans = append(spans, SubagentTapeSpan{
							ID:       fmt.Sprintf("sp_%d_%d", rec.StepIndex, idx),
							T0Ms:     ts.UnixMilli(),
							State:    evState,
							Label:    truncateSingleLine(label, 80),
							FilePath: filePath,
						})
						pendingSpanIdx = append(pendingSpanIdx, len(spans)-1)
					}
				}
				lastToolWasSend = allSend
				if allSend {
					out.LastStepKind = "planner_send_only"
				} else {
					out.LastStepKind = "planner_tools"
				}
			} else {
				out.LastStepKind = "planner_text"
				if stepStatus == "done" && !ts.IsZero() {
					out.EndedAt = ts
				}
				if reply := strings.TrimSpace(firstNonEmptyStr(rec.Response, rec.Content)); reply != "" {
					evState := "ok"
					if stepStatus == "running" {
						evState = "run"
					} else if stepStatus == "error" {
						evState = "err"
					}
					events = append(events, SubagentEvent{
						ID:     fmt.Sprintf("msg_%d", rec.StepIndex),
						Tool:   "reply",
						Target: firstLineSummary(reply, 76),
						State:  evState,
						Time:   clock,
					})
				}
				lastToolWasSend = false
			}

		case "GENERIC":
			createdAt, completedAt, body := stripGenericHeader(rec.Content)
			endAt := firstNonZeroTime(completedAt, ts, createdAt)
			if !endAt.IsZero() && endAt.After(out.LastActiveAt) {
				out.LastActiveAt = endAt
			}
			exitCode, hasExit := parseCommandExitCode(body)
			resStatus := stepStatus
			if hasExit && exitCode != 0 {
				resStatus = "error"
			}
			evState := "ok"
			if resStatus == "running" {
				evState = "run"
			} else if resStatus == "error" {
				evState = "err"
				if out.ErrorLine == "" || stepStatus == "error" {
					out.ErrorLine = firstLineSummary(body, 140)
				}
			}
			if len(pendingToolIdx) > 0 {
				ti := pendingToolIdx[0]
				pendingToolIdx = pendingToolIdx[1:]
				if ti >= 0 && ti < len(messages) {
					tm := &messages[ti]
					tm.Output = strings.TrimRight(body, "\r\n")
					tm.Status = resStatus
					if hasExit {
						code := exitCode
						tm.ExitCode = &code
					}
					if !createdAt.IsZero() {
						tm.StartedAt = createdAt
					}
					if !endAt.IsZero() && resStatus != "running" {
						tm.EndedAt = endAt
					}
				}
			}
			if len(pendingEventIdx) > 0 {
				ei := pendingEventIdx[0]
				pendingEventIdx = pendingEventIdx[1:]
				if ei >= 0 && ei < len(events) {
					events[ei].State = evState
				}
			}
			if len(pendingSpanIdx) > 0 {
				si := pendingSpanIdx[0]
				pendingSpanIdx = pendingSpanIdx[1:]
				if si >= 0 && si < len(spans) {
					if !createdAt.IsZero() {
						spans[si].T0Ms = createdAt.UnixMilli()
					}
					if !endAt.IsZero() && resStatus != "running" {
						spans[si].T1Ms = max(spans[si].T0Ms, endAt.UnixMilli())
					}
					spans[si].State = evState
				}
			}
			if lastToolWasSend && len(pendingToolIdx) == 0 {
				out.LastStepKind = "generic_send"
				if !endAt.IsZero() {
					out.EndedAt = endAt
				}
			} else {
				out.LastStepKind = "generic"
			}
		}
	}

	if len(events) > subagentMaxPeekEvents {
		events = events[len(events)-subagentMaxPeekEvents:]
	}
	if len(spans) > subagentMaxSpanCount {
		spans = spans[len(spans)-subagentMaxSpanCount:]
	}
	out.RecentEvents = events
	out.Spans = spans
	out.Messages = messages
	return out, nil
}

func normalizeTranscriptStepStatus(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "RUNNING", "PENDING", "IN_PROGRESS":
		return "running"
	case "ERROR", "FAILED":
		return "error"
	default:
		return "done"
	}
}

func parseTranscriptTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func firstNonZeroTime(times ...time.Time) time.Time {
	for _, t := range times {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

func unquoteTranscriptString(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		var out string
		if json.Unmarshal([]byte(trimmed), &out) == nil {
			return out
		}
	}
	return s
}

func unquoteTranscriptArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		if s, ok := v.(string); ok {
			out[k] = unquoteTranscriptString(s)
		} else {
			out[k] = v
		}
	}
	return out
}

func transcriptStringArg(args map[string]any, keys ...string) string {
	if raw, ok := stringArg(args, keys...); ok {
		return strings.TrimSpace(unquoteTranscriptString(raw))
	}
	return ""
}

func transcriptStringSliceArg(args map[string]any, keys ...string) []string {
	for _, k := range keys {
		v, ok := args[k]
		if !ok || v == nil {
			continue
		}
		switch tv := v.(type) {
		case []any:
			out := make([]string, 0, len(tv))
			for _, elem := range tv {
				if s, ok := elem.(string); ok {
					if clean := strings.TrimSpace(unquoteTranscriptString(s)); clean != "" {
						out = append(out, clean)
					}
				}
			}
			return out
		case []string:
			out := make([]string, 0, len(tv))
			for _, s := range tv {
				if clean := strings.TrimSpace(unquoteTranscriptString(s)); clean != "" {
					out = append(out, clean)
				}
			}
			return out
		case string:
			clean := strings.TrimSpace(unquoteTranscriptString(tv))
			var parsed []string
			if json.Unmarshal([]byte(clean), &parsed) == nil {
				return parsed
			}
		}
	}
	return nil
}

func extractBalancedJSON(s string, openByte, closeByte byte) string {
	start := strings.IndexByte(s, openByte)
	if start < 0 {
		return ""
	}
	depth := 0
	inStr := false
	escaped := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case openByte:
			depth++
		case closeByte:
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	return ""
}

func extractSubagentCreatedPayload(text string) (convID, logPath string, ok bool) {
	if !strings.Contains(text, "conversationId") {
		return "", "", false
	}
	scope := text
	if idx := strings.Index(text, "Created the following subagent:"); idx >= 0 {
		scope = text[idx:]
	} else if strings.Contains(text, "active subagent(s):") {
		return "", "", false
	}
	blob := extractBalancedJSON(scope, '{', '}')
	if blob == "" {
		return "", "", false
	}
	var payload struct {
		ConversationID string `json:"conversationId"`
		LogAbsoluteURI string `json:"logAbsoluteUri"`
		Transcript     string `json:"transcript"`
	}
	if json.Unmarshal([]byte(blob), &payload) != nil {
		return "", "", false
	}
	cid := strings.TrimSpace(payload.ConversationID)
	if cid == "" {
		return "", "", false
	}
	return cid, strings.TrimSpace(firstNonEmptyStr(payload.LogAbsoluteURI, payload.Transcript)), true
}

type managedSubagentSnapshot struct {
	Role           string `json:"role"`
	Type           string `json:"type"`
	ConversationID string `json:"conversationId"`
	Transcript     string `json:"transcript"`
	State          string `json:"state"`
	StateDetail    string `json:"stateDetail"`
	LastStepTime   string `json:"lastStepTime"`
}

func extractManagedSubagentsList(text string) []managedSubagentSnapshot {
	if !strings.Contains(text, "conversationId") {
		return nil
	}
	scope := text
	if idx := strings.Index(text, "active subagent(s):"); idx >= 0 {
		scope = text[idx:]
	} else if trimmed := strings.TrimSpace(text); !strings.HasPrefix(trimmed, "[") {
		return nil
	}
	blob := extractBalancedJSON(scope, '[', ']')
	if blob == "" {
		return nil
	}
	var out []managedSubagentSnapshot
	if json.Unmarshal([]byte(blob), &out) != nil {
		return nil
	}
	return out
}

func parseSystemMessageBlock(raw string) (sender string, ts time.Time, body string, ok bool) {
	scope := raw
	if start := strings.LastIndex(raw, "<SYSTEM_MESSAGE>"); start >= 0 {
		scope = raw[start+len("<SYSTEM_MESSAGE>"):]
		if end := strings.Index(scope, "</SYSTEM_MESSAGE>"); end >= 0 {
			scope = scope[:end]
		}
	}
	scope = strings.TrimSpace(scope)
	if !strings.HasPrefix(scope, "[Message]") {
		return "", time.Time{}, "", false
	}
	contentIdx := strings.Index(scope, " content=")
	if contentIdx < 0 {
		return "", time.Time{}, "", false
	}
	header := scope[len("[Message]"):contentIdx]
	body = strings.TrimSpace(scope[contentIdx+len(" content="):])
	for _, field := range strings.Fields(header) {
		k, v, hasEq := strings.Cut(field, "=")
		if !hasEq {
			continue
		}
		switch k {
		case "sender":
			sender = strings.TrimSpace(v)
		case "timestamp":
			ts = parseTranscriptTime(v)
		}
	}
	return sender, ts, body, sender != "" || body != ""
}

func stripGenericHeader(raw string) (createdAt, completedAt time.Time, body string) {
	rest := strings.ReplaceAll(raw, "\r\n", "\n")
	for range 3 {
		line, after, hasNL := strings.Cut(rest, "\n")
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "Created At:"):
			createdAt = parseTranscriptTime(strings.TrimPrefix(trimmed, "Created At:"))
		case strings.HasPrefix(trimmed, "Completed At:"):
			completedAt = parseTranscriptTime(strings.TrimPrefix(trimmed, "Completed At:"))
		default:
			return createdAt, completedAt, strings.TrimLeft(rest, "\n")
		}
		if !hasNL {
			return createdAt, completedAt, ""
		}
		rest = after
	}
	return createdAt, completedAt, strings.TrimLeft(rest, "\n")
}

func parseCommandExitCode(body string) (int, bool) {
	first, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
	const prefix = "Command exited with code "
	if !strings.HasPrefix(first, prefix) {
		return 0, false
	}
	numStr := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(first, prefix)), ".")
	code, err := strconv.Atoi(numStr)
	if err != nil {
		return 0, false
	}
	return code, true
}

func sanitizeBrainTranscriptPath(raw string, brainRoots []string) string {
	norm := pathutil.NormalizeACPPath(raw)
	if norm == "" || !filepath.IsAbs(norm) {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(norm))
	if err != nil {
		return ""
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() {
		return ""
	}
	if !isPathWithinAnyDir(resolved, brainRoots) {
		return ""
	}
	return resolved
}
