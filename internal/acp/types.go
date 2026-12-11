// Package acp implements an Agent Client Protocol (ACP) stdio JSON-RPC 2.0
// client tailored to the native Google Antigravity CLI (`agy acp`) contract.
package acp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ProtocolVersion is the ACP wire protocol version spoken by `agy acp`.
const ProtocolVersion = 1

// RPCError represents a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("acp rpc error %d: %s (%s)", e.Code, e.Message, string(e.Data))
	}
	return fmt.Sprintf("acp rpc error %d: %s", e.Code, e.Message)
}

// InitializeParams configures the initial ACP handshake.
type InitializeParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientInfo         ClientInfo         `json:"clientInfo"`
	ClientCapabilities ClientCapabilities `json:"clientCapabilities"`
}

// ClientInfo identifies this ACP host client.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ClientCapabilities declares host callbacks supported by tagy.
type ClientCapabilities struct {
	FS          FSCapabilities           `json:"fs"`
	Terminal    bool                     `json:"terminal"`
	Elicitation *ElicitationCapabilities `json:"elicitation,omitempty"`
	Meta        *ClientCapabilitiesMeta  `json:"_meta,omitempty"`
}

// ClientCapabilitiesMeta carries standard ACP `_meta` capability extensions
// expected by `agy acp` (`clientCapabilities._meta.elicitation.form`).
type ClientCapabilitiesMeta struct {
	Elicitation *ElicitationCapabilities `json:"elicitation,omitempty"`
}

// ElicitationCapabilityFlag serializes as `{}` when non-nil even with `omitempty`.
type ElicitationCapabilityFlag struct{}

// ElicitationCapabilities declares support for structured form (`ask_question`
// in `/teamwork` & `/grill-me`) and URL confirmation elicitations.
type ElicitationCapabilities struct {
	Form *ElicitationCapabilityFlag `json:"form,omitempty"`
	URL  *ElicitationCapabilityFlag `json:"url,omitempty"`
}

// FSCapabilities declares workspace text file read/write support.
type FSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

// InitializeResult is returned by `agy acp` from `initialize`.
type InitializeResult struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentInfo         AgentInfo         `json:"agentInfo"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	AuthMethods       []AuthMethod      `json:"authMethods"`
}

// AgentInfo identifies the running ACP server version.
type AgentInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// CapabilityFlag represents an advertised ACP empty-object capability (`{}`).
type CapabilityFlag struct{}

// SessionCapabilities advertises optional session lifecycle features reported by
// `agy acp` in `initialize.result.agentCapabilities.sessionCapabilities`.
type SessionCapabilities struct {
	Resume                *CapabilityFlag `json:"resume,omitempty"`
	Close                 *CapabilityFlag `json:"close,omitempty"`
	Load                  *CapabilityFlag `json:"load,omitempty"`
	List                  *CapabilityFlag `json:"list,omitempty"`
	Fork                  *CapabilityFlag `json:"fork,omitempty"`
	AdditionalDirectories *CapabilityFlag `json:"additionalDirectories,omitempty"`
}

// AuthCapabilities advertises optional authentication operations reported by
// `agy acp` in `initialize.result.agentCapabilities.auth`.
type AuthCapabilities struct {
	Logout *CapabilityFlag `json:"logout,omitempty"`
}

// AgentCapabilities captures negotiated server capabilities.
type AgentCapabilities struct {
	LoadSession            bool                 `json:"loadSession"`
	LoadSessionSnake       bool                 `json:"load_session,omitempty"`
	PromptCapabilities     PromptCapabilities   `json:"promptCapabilities"`
	SessionCapabilities    *SessionCapabilities `json:"sessionCapabilities,omitempty"`
	SessionCapabilitiesAlt *SessionCapabilities `json:"session_capabilities,omitempty"`
	Auth                   *AuthCapabilities    `json:"auth,omitempty"`
}

// EffectiveSessionCapabilities returns the parsed session capabilities block,
// preferring camelCase `sessionCapabilities` with snake_case fallback.
func (c AgentCapabilities) EffectiveSessionCapabilities() *SessionCapabilities {
	if c.SessionCapabilities != nil {
		return c.SessionCapabilities
	}
	return c.SessionCapabilitiesAlt
}

// SupportsLoadSession reports whether the server supports `session/load`.
func (c AgentCapabilities) SupportsLoadSession() bool {
	if c.LoadSession || c.LoadSessionSnake {
		return true
	}
	if sc := c.EffectiveSessionCapabilities(); sc != nil && sc.Load != nil {
		return true
	}
	return false
}

// SupportsClose reports whether the server advertises `session/close`.
func (c AgentCapabilities) SupportsClose() bool {
	sc := c.EffectiveSessionCapabilities()
	return sc != nil && sc.Close != nil
}

// SupportsResume reports whether the server advertises `session/resume`.
func (c AgentCapabilities) SupportsResume() bool {
	sc := c.EffectiveSessionCapabilities()
	return sc != nil && sc.Resume != nil
}

// SupportsFork reports whether the server advertises `session/fork`.
func (c AgentCapabilities) SupportsFork() bool {
	sc := c.EffectiveSessionCapabilities()
	return sc != nil && sc.Fork != nil
}

// SupportsAdditionalDirectories reports whether the server advertises
// `sessionCapabilities.additionalDirectories`.
func (c AgentCapabilities) SupportsAdditionalDirectories() bool {
	sc := c.EffectiveSessionCapabilities()
	return sc != nil && sc.AdditionalDirectories != nil
}

// SupportsLogout reports whether the server advertises `auth.logout`.
func (c AgentCapabilities) SupportsLogout() bool {
	return c.Auth != nil && c.Auth.Logout != nil
}

// PromptCapabilities describes rich prompt blocks accepted by the agent.
type PromptCapabilities struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio"`
	EmbeddedContext bool `json:"embeddedContext"`
}

// AuthMethod describes a login flow supported by `agy`.
type AuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// AuthenticateParams selects an advertised authentication method via `authenticate`.
type AuthenticateParams struct {
	MethodID string `json:"methodId"`
}

// IsAuthRequiredError reports whether err indicates that `agy acp` requires
// user authentication or re-authentication (e.g. RPC -32000 "Authentication required").
func IsAuthRequiredError(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		msg := strings.ToLower(strings.TrimSpace(rpcErr.Message))
		if rpcErr.Code == -32002 {
			return true
		}
		if rpcErr.Code == -32000 && (strings.Contains(msg, "authentication required") ||
			strings.Contains(msg, "unauthenticated") ||
			strings.Contains(msg, "not authenticated") ||
			strings.Contains(msg, "sign in") ||
			strings.Contains(msg, "login required")) {
			return true
		}
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "authentication required") ||
		strings.Contains(lower, "please sign in") ||
		strings.Contains(lower, "not authenticated") ||
		strings.Contains(lower, "expired oauth") ||
		strings.Contains(lower, "login required")
}

// IsPromptBlockedByPendingRequestError reports whether `session/prompt` was
// rejected with JSON-RPC -32603 because the running turn is awaiting a user
// permission or elicitation response (per live `agy acp` steering behavior).
func IsPromptBlockedByPendingRequestError(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == -32603 {
		msg := strings.ToLower(rpcErr.Message)
		return strings.Contains(msg, "waiting for a permission") ||
			strings.Contains(msg, "question answer") ||
			strings.Contains(msg, "can't add this prompt to session")
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "-32603") &&
		(strings.Contains(lower, "waiting for a permission") || strings.Contains(lower, "question answer"))
}

// SessionNewParams starts a fresh session in Cwd.
// Guardrail 1: Never include _meta.antigravity.systemPrompt overrides here.
type SessionNewParams struct {
	Cwd                   string   `json:"cwd"`
	MCPServers            []any    `json:"mcpServers"`
	AdditionalDirectories []string `json:"additionalDirectories,omitempty"`
}

// SessionOpenParams loads, resumes, or forks an existing session ID in Cwd.
type SessionOpenParams struct {
	SessionID             string   `json:"sessionId"`
	Cwd                   string   `json:"cwd"`
	MCPServers            []any    `json:"mcpServers"`
	AdditionalDirectories []string `json:"additionalDirectories,omitempty"`
}

// SessionCloseParams closes an active session on the ACP server via `session/close`.
type SessionCloseParams struct {
	SessionID string `json:"sessionId"`
}

// SessionListParams queries saved sessions.
type SessionListParams struct {
	Cwd string `json:"cwd,omitempty"`
}

// SessionListResult contains stored sessions returned by `session/list`.
type SessionListResult struct {
	Sessions []SessionSummary `json:"sessions"`
}

// SessionSummary describes one saved conversation.
type SessionSummary struct {
	SessionID             string   `json:"sessionId"`
	Cwd                   string   `json:"cwd"`
	Title                 string   `json:"title"`
	UpdatedAt             string   `json:"updatedAt"`
	AdditionalDirectories []string `json:"additionalDirectories,omitempty"`
}

// SessionState is returned by `session/new`, `session/load`, and `session/resume`.
type SessionState struct {
	SessionID     string         `json:"sessionId"`
	Models        ModelsCatalog  `json:"models"`
	Modes         ModesCatalog   `json:"modes"`
	ConfigOptions []ConfigOption `json:"configOptions"`
	Meta          SessionMeta    `json:"_meta"`
}

// SessionMeta holds read-only provider metadata such as the user's account tier.
type SessionMeta struct {
	Antigravity struct {
		Tier struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			UpgradeURI string `json:"upgradeUri,omitempty"`
		} `json:"tier"`
	} `json:"antigravity"`
}

// ModelsCatalog lists combined model+effort entries reported by ACP.
type ModelsCatalog struct {
	CurrentModelID  string            `json:"currentModelId"`
	AvailableModels []ModelDescriptor `json:"availableModels"`
}

// ModelDescriptor is one entry in ModelsCatalog.
type ModelDescriptor struct {
	ModelID string `json:"modelId"`
	Name    string `json:"name"`
}

// ModesCatalog lists execution/permission modes reported by ACP.
type ModesCatalog struct {
	CurrentModeID  string           `json:"currentModeId"`
	AvailableModes []ModeDescriptor `json:"availableModes"`
}

// ModeDescriptor is one execution mode entry.
type ModeDescriptor struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// ConfigOption is a dynamic session configuration selector (`model`,
// `thought_level`, `mode`) returned in `configOptions`.
type ConfigOption struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Category     string         `json:"category"`
	Type         string         `json:"type"`
	CurrentValue string         `json:"currentValue"`
	Options      []ConfigChoice `json:"options"`
}

// ConfigChoice is one selectable value of a ConfigOption.
type ConfigChoice struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// CurrentLabel returns the human-readable name of CurrentValue, or CurrentValue itself.
func (o ConfigOption) CurrentLabel() string {
	for _, ch := range o.Options {
		if ch.Value == o.CurrentValue && ch.Name != "" {
			return ch.Name
		}
	}
	return o.CurrentValue
}

// FindConfig looks up a ConfigOption by exact ID first, then by Category.
func FindConfig(opts []ConfigOption, key string) (ConfigOption, bool) {
	for _, o := range opts {
		if strings.EqualFold(o.ID, key) {
			return o, true
		}
	}
	for _, o := range opts {
		if strings.EqualFold(o.Category, key) {
			return o, true
		}
	}
	return ConfigOption{}, false
}

// SetConfigOptionParams updates a session configuration option.
type SetConfigOptionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

// SetConfigOptionResult contains the refreshed configOptions slice.
type SetConfigOptionResult struct {
	ConfigOptions []ConfigOption `json:"configOptions"`
}

// PromptBlock is one content block in a `session/prompt` request.
type PromptBlock struct {
	Type     string            `json:"type"`
	Text     string            `json:"text,omitempty"`
	Data     string            `json:"data,omitempty"`
	MimeType string            `json:"mimeType,omitempty"`
	Resource *EmbeddedResource `json:"resource,omitempty"`
}

// EmbeddedResource embeds a local workspace file into a prompt.
type EmbeddedResource struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
}

// TextBlock constructs a plain text prompt block.
func TextBlock(text string) PromptBlock {
	return PromptBlock{Type: "text", Text: text}
}

// PromptParams sends a user turn on SessionID.
type PromptParams struct {
	SessionID string        `json:"sessionId"`
	Prompt    []PromptBlock `json:"prompt"`
}

// PromptResult concludes a `session/prompt` turn.
type PromptResult struct {
	StopReason string    `json:"stopReason"`
	Usage      TurnUsage `json:"usage"`
}

// TurnUsage holds token metrics reported at the end of a turn.
type TurnUsage struct {
	InputTokens       int64 `json:"inputTokens"`
	OutputTokens      int64 `json:"outputTokens"`
	CachedReadTokens  int64 `json:"cachedReadTokens"`
	CachedWriteTokens int64 `json:"cachedWriteTokens"`
	ThoughtTokens     int64 `json:"thoughtTokens"`
	TotalTokens       int64 `json:"totalTokens"`
}

// CancelParams interrupts an active turn on SessionID.
type CancelParams struct {
	SessionID string `json:"sessionId"`
}

// UpdateKind enumerates `session/update` variants emitted by `agy acp`.
type UpdateKind string

const (
	UpdateAgentMessageChunk UpdateKind = "agent_message_chunk"
	UpdateAgentThoughtChunk UpdateKind = "agent_thought_chunk"
	UpdateUserMessageChunk  UpdateKind = "user_message_chunk"
	UpdateToolCall          UpdateKind = "tool_call"
	UpdateToolCallUpdate    UpdateKind = "tool_call_update"
	UpdatePlan              UpdateKind = "plan"
	UpdateAvailableCommands UpdateKind = "available_commands_update"
	UpdateConfigOptions     UpdateKind = "config_option_update"
	UpdateCurrentMode       UpdateKind = "current_mode_update"
	UpdateSessionInfo       UpdateKind = "session_info_update"
	UpdateUsage             UpdateKind = "usage_update"
)

// SlashCommand describes an available slash command or skill reported by ACP.
type SlashCommand struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Input       *struct {
		Hint string `json:"hint"`
	} `json:"input,omitempty"`
}

// PlanEntry is one item in a `plan` session update or `update_steps` tool call.
type PlanEntry struct {
	Content  string `json:"content"`
	Title    string `json:"title,omitempty"`
	Text     string `json:"text,omitempty"`
	Phase    string `json:"phase,omitempty"`
	Note     string `json:"note,omitempty"`
	Status   string `json:"status"`
	Priority string `json:"priority,omitempty"`
}

// DisplayText returns the human-readable label for a plan entry across `content`,
// `title`, and `text` wire variants.
func (p PlanEntry) DisplayText() string {
	for _, s := range []string{p.Content, p.Title, p.Text} {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// ToolLocation points to a file and optional 1-based line touched by a tool.
type ToolLocation struct {
	Path string `json:"path"`
	Line int    `json:"line,omitempty"`
}

// TextPayload holds inner text or image content inside a tool or chunk block.
type TextPayload struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// ToolContent represents one output item in `tool_call` / `tool_call_update`.
type ToolContent struct {
	Type       string       `json:"type"` // "diff", "content", "terminal"
	Path       string       `json:"path,omitempty"`
	OldText    string       `json:"oldText,omitempty"`
	NewText    string       `json:"newText,omitempty"`
	Content    *TextPayload `json:"content,omitempty"`
	TerminalID string       `json:"terminalId,omitempty"`
}

// ToolCallPayload carries tool execution state in `tool_call` and `tool_call_update`.
type ToolCallPayload struct {
	SessionUpdate string          `json:"sessionUpdate"`
	ToolCallID    string          `json:"toolCallId"`
	Name          string          `json:"name"`
	Title         string          `json:"title"`
	Kind          string          `json:"kind"`   // "read", "edit", "execute", "search", "think", "other"
	Status        string          `json:"status"` // "pending", "in_progress", "completed", "failed", "cancelled"
	Args          map[string]any  `json:"args,omitempty"`
	Locations     []ToolLocation  `json:"locations,omitempty"`
	Content       []ToolContent   `json:"content,omitempty"`
	RawInput      json.RawMessage `json:"rawInput,omitempty"`
	RawOutput     json.RawMessage `json:"rawOutput,omitempty"`
}

// ExtractExitCode inspects RawOutput for an integer `exit_code` or `exitCode` when present.
func (tc ToolCallPayload) ExtractExitCode() (int, bool) {
	trimmed := bytes.TrimSpace(tc.RawOutput)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return 0, false
	}
	var out struct {
		ExitCodeSnake *int `json:"exit_code"`
		ExitCodeCamel *int `json:"exitCode"`
	}
	if json.Unmarshal(trimmed, &out) == nil {
		if out.ExitCodeSnake != nil {
			return *out.ExitCodeSnake, true
		}
		if out.ExitCodeCamel != nil {
			return *out.ExitCodeCamel, true
		}
	}
	return 0, false
}

// ExtractOutputText concatenates text content blocks, falling back to RawOutput fields.
func (tc ToolCallPayload) ExtractOutputText() string {
	var parts []string
	for _, c := range tc.Content {
		if c.Content != nil && c.Content.Text != "" {
			parts = append(parts, c.Content.Text)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	trimmed := bytes.TrimSpace(tc.RawOutput)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	switch trimmed[0] {
	case '"':
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
	case '{':
		var out struct {
			Output  string `json:"output"`
			Content string `json:"content"`
			Stdout  string `json:"stdout"`
			Stderr  string `json:"stderr"`
		}
		if json.Unmarshal(trimmed, &out) == nil {
			if out.Output != "" {
				return out.Output
			}
			if out.Content != "" {
				return out.Content
			}
			if out.Stdout != "" && out.Stderr != "" {
				return out.Stdout + "\n" + out.Stderr
			}
			if out.Stdout != "" {
				return out.Stdout
			}
			if out.Stderr != "" {
				return out.Stderr
			}
		}
	}
	return ""
}

// ImageBlock holds one base64-encoded image returned in a session chunk or tool result.
type ImageBlock struct {
	Data     string `json:"data"`
	MimeType string `json:"mimeType,omitempty"`
}

// ExtractImages returns all image content blocks attached to this tool call payload.
func (tc ToolCallPayload) ExtractImages() []ImageBlock {
	var out []ImageBlock
	for _, c := range tc.Content {
		if c.Content != nil && strings.EqualFold(c.Content.Type, "image") && c.Content.Data != "" {
			out = append(out, ImageBlock{
				Data:     c.Content.Data,
				MimeType: c.Content.MimeType,
			})
		}
	}
	if len(out) > 0 {
		return out
	}
	trimmed := bytes.TrimSpace(tc.RawOutput)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	_, imgs := decodeMessageChunkContent(trimmed)
	if len(imgs) > 0 {
		return imgs
	}
	if trimmed[0] == '{' {
		var wrapper struct {
			Content json.RawMessage `json:"content"`
			Images  []ImageBlock    `json:"images"`
		}
		if json.Unmarshal(trimmed, &wrapper) == nil {
			for _, img := range wrapper.Images {
				if img.Data != "" {
					out = append(out, img)
				}
			}
			if len(out) > 0 {
				return out
			}
			if len(wrapper.Content) > 0 {
				_, imgs = decodeMessageChunkContent(wrapper.Content)
				if len(imgs) > 0 {
					return imgs
				}
			}
		}
	}
	return nil
}

// SessionUpdate is a parsed `session/update` notification from `agy acp`.
type SessionUpdate struct {
	SessionID         string
	Kind              UpdateKind
	Text              string
	ImageData         string
	ImageMime         string
	Images            []ImageBlock
	Title             string
	CurrentModeID     string
	UsedTokens        int64
	ContextSize       int64
	AvailableCommands []SlashCommand
	ConfigOptions     []ConfigOption
	Plan              []PlanEntry
	ToolCall          *ToolCallPayload
}

type wireToolMeta struct {
	Name        string `json:"name,omitempty"`
	ToolName    string `json:"toolName,omitempty"`
	Antigravity struct {
		Name     string `json:"name,omitempty"`
		ToolName string `json:"toolName,omitempty"`
	} `json:"antigravity,omitempty"`
}

func (m wireToolMeta) resolvedToolName() string {
	switch {
	case m.ToolName != "":
		return m.ToolName
	case m.Name != "":
		return m.Name
	case m.Antigravity.ToolName != "":
		return m.Antigravity.ToolName
	case m.Antigravity.Name != "":
		return m.Antigravity.Name
	default:
		return ""
	}
}

type wireUpdateBody struct {
	SessionUpdate     UpdateKind      `json:"sessionUpdate"`
	Content           json.RawMessage `json:"content,omitempty"`
	Title             string          `json:"title,omitempty"`
	CurrentModeID     string          `json:"currentModeId,omitempty"`
	Used              int64           `json:"used,omitempty"`
	Size              int64           `json:"size,omitempty"`
	AvailableCommands []SlashCommand  `json:"availableCommands,omitempty"`
	ConfigOptions     []ConfigOption  `json:"configOptions,omitempty"`
	Entries           []PlanEntry     `json:"entries,omitempty"`

	// Tool call fields decoded in the same single pass.
	ToolCallID string          `json:"toolCallId,omitempty"`
	Name       string          `json:"name,omitempty"`
	Kind       string          `json:"kind,omitempty"`
	Status     string          `json:"status,omitempty"`
	Args       map[string]any  `json:"args,omitempty"`
	Locations  []ToolLocation  `json:"locations,omitempty"`
	RawInput   json.RawMessage `json:"rawInput,omitempty"`
	RawOutput  json.RawMessage `json:"rawOutput,omitempty"`
	Meta       wireToolMeta    `json:"_meta,omitempty"`
}

type wireSessionUpdateParams struct {
	SessionID string         `json:"sessionId"`
	Update    wireUpdateBody `json:"update"`
}

// ParseSessionUpdate decodes the wire `session/update` notification payload.
func ParseSessionUpdate(params json.RawMessage) (SessionUpdate, error) {
	var env wireSessionUpdateParams
	if err := json.Unmarshal(params, &env); err != nil {
		return SessionUpdate{}, fmt.Errorf("decode session/update envelope: %w", err)
	}
	body := env.Update
	u := SessionUpdate{
		SessionID: env.SessionID,
		Kind:      body.SessionUpdate,
	}
	switch body.SessionUpdate {
	case UpdateAgentMessageChunk, UpdateAgentThoughtChunk, UpdateUserMessageChunk:
		u.Text, u.Images = decodeMessageChunkContent(body.Content)
		if len(u.Images) > 0 {
			u.ImageData = u.Images[0].Data
			u.ImageMime = u.Images[0].MimeType
		}
	case UpdateToolCall, UpdateToolCallUpdate:
		tc := ToolCallPayload{
			SessionUpdate: string(body.SessionUpdate),
			ToolCallID:    body.ToolCallID,
			Name:          body.Name,
			Title:         body.Title,
			Kind:          body.Kind,
			Status:        body.Status,
			Args:          body.Args,
			Locations:     body.Locations,
			Content:       decodeToolContentList(body.Content),
			RawInput:      body.RawInput,
			RawOutput:     body.RawOutput,
		}
		normalizeToolCall(&tc, body.Meta)
		u.ToolCall = &tc
	case UpdatePlan:
		u.Plan = body.Entries
	case UpdateAvailableCommands:
		u.AvailableCommands = body.AvailableCommands
	case UpdateConfigOptions:
		u.ConfigOptions = body.ConfigOptions
	case UpdateCurrentMode:
		u.CurrentModeID = body.CurrentModeID
	case UpdateSessionInfo:
		u.Title = body.Title
	case UpdateUsage:
		u.UsedTokens = body.Used
		u.ContextSize = body.Size
	}
	return u, nil
}

func decodeMessageChunkContent(raw json.RawMessage) (text string, images []ImageBlock) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "", nil
	}
	switch trimmed[0] {
	case '{':
		var payload struct {
			Type     string          `json:"type"`
			Text     string          `json:"text,omitempty"`
			Data     string          `json:"data,omitempty"`
			MimeType string          `json:"mimeType,omitempty"`
			Content  json.RawMessage `json:"content,omitempty"`
		}
		if json.Unmarshal(trimmed, &payload) == nil {
			if strings.EqualFold(payload.Type, "image") && payload.Data != "" {
				return "", []ImageBlock{{Data: payload.Data, MimeType: payload.MimeType}}
			}
			if strings.EqualFold(payload.Type, "content") && len(payload.Content) > 0 {
				return decodeMessageChunkContent(payload.Content)
			}
			return payload.Text, nil
		}
	case '[':
		var elems []json.RawMessage
		if json.Unmarshal(trimmed, &elems) == nil {
			var sb strings.Builder
			for _, elem := range elems {
				t, imgs := decodeMessageChunkContent(elem)
				sb.WriteString(t)
				images = append(images, imgs...)
			}
			return sb.String(), images
		}
	case '"':
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s, nil
		}
	}
	return "", nil
}

func decodeToolContentList(raw json.RawMessage) []ToolContent {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	switch trimmed[0] {
	case '[':
		var elems []json.RawMessage
		if json.Unmarshal(trimmed, &elems) != nil {
			return nil
		}
		out := make([]ToolContent, 0, len(elems))
		for _, elem := range elems {
			if tc, ok := decodeSingleToolContent(elem); ok {
				out = append(out, tc)
			}
		}
		return out
	default:
		if tc, ok := decodeSingleToolContent(trimmed); ok {
			return []ToolContent{tc}
		}
		return nil
	}
}

func decodeSingleToolContent(raw json.RawMessage) (ToolContent, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ToolContent{}, false
	}
	switch trimmed[0] {
	case '{':
		var tc ToolContent
		if json.Unmarshal(trimmed, &tc) == nil {
			if (strings.EqualFold(tc.Type, "text") || strings.EqualFold(tc.Type, "image")) && tc.Content == nil {
				var tp TextPayload
				if json.Unmarshal(trimmed, &tp) == nil && (tp.Text != "" || tp.Data != "") {
					return ToolContent{Type: "content", Content: &tp}, true
				}
			}
			if tc.Type != "" || tc.Content != nil || tc.Path != "" || tc.TerminalID != "" {
				return tc, true
			}
		}
		var tp TextPayload
		if json.Unmarshal(trimmed, &tp) == nil && (tp.Text != "" || tp.Data != "") {
			return ToolContent{Type: "content", Content: &tp}, true
		}
	case '"':
		var s string
		if json.Unmarshal(trimmed, &s) == nil && s != "" {
			return ToolContent{
				Type:    "content",
				Content: &TextPayload{Type: "text", Text: s},
			}, true
		}
	}
	return ToolContent{}, false
}

func normalizeToolCall(tc *ToolCallPayload, meta wireToolMeta) {
	if tc.Name == "" {
		tc.Name = meta.resolvedToolName()
	}
	if len(tc.Args) == 0 {
		trimmed := bytes.TrimSpace(tc.RawInput)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var parsed map[string]any
			if json.Unmarshal(trimmed, &parsed) == nil && len(parsed) > 0 {
				tc.Args = parsed
			}
		}
	}
}

// PermissionOption is one choice presented in `session/request_permission`.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"` // "allow_once", "allow_always", "reject_once", "reject_always"
}

// PermissionRequest is sent by `agy acp` when a tool call requires user approval.
type PermissionRequest struct {
	RequestID string             `json:"-"`
	SessionID string             `json:"sessionId"`
	ToolCall  ToolCallPayload    `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

// ParsePermissionRequest decodes and normalizes a `session/request_permission` payload.
func ParsePermissionRequest(reqID string, params json.RawMessage) (PermissionRequest, error) {
	var wire struct {
		SessionID string             `json:"sessionId"`
		ToolCall  wireUpdateBody     `json:"toolCall"`
		Options   []PermissionOption `json:"options"`
	}
	if err := json.Unmarshal(params, &wire); err != nil {
		return PermissionRequest{}, err
	}
	tc := ToolCallPayload{
		SessionUpdate: string(wire.ToolCall.SessionUpdate),
		ToolCallID:    wire.ToolCall.ToolCallID,
		Name:          wire.ToolCall.Name,
		Title:         wire.ToolCall.Title,
		Kind:          wire.ToolCall.Kind,
		Status:        wire.ToolCall.Status,
		Args:          wire.ToolCall.Args,
		Locations:     wire.ToolCall.Locations,
		Content:       decodeToolContentList(wire.ToolCall.Content),
		RawInput:      wire.ToolCall.RawInput,
		RawOutput:     wire.ToolCall.RawOutput,
	}
	normalizeToolCall(&tc, wire.ToolCall.Meta)
	return PermissionRequest{
		RequestID: reqID,
		SessionID: wire.SessionID,
		ToolCall:  tc,
		Options:   wire.Options,
	}, nil
}

// SelectOptionID finds the matching optionId for an allow/deny intent.
func (r PermissionRequest) SelectOptionID(allow bool, always bool) string {
	if allow {
		if always {
			for _, o := range r.Options {
				if strings.Contains(o.Kind, "allow_always") {
					return o.OptionID
				}
			}
		}
		for _, o := range r.Options {
			if strings.Contains(o.Kind, "allow_once") {
				return o.OptionID
			}
		}
		for _, o := range r.Options {
			if strings.Contains(o.Kind, "allow") {
				return o.OptionID
			}
		}
	} else {
		if always {
			for _, o := range r.Options {
				if strings.Contains(o.Kind, "reject_always") {
					return o.OptionID
				}
			}
		}
		for _, o := range r.Options {
			if strings.Contains(o.Kind, "reject_once") {
				return o.OptionID
			}
		}
		for _, o := range r.Options {
			if strings.Contains(o.Kind, "reject") || strings.Contains(o.OptionID, "deny") {
				return o.OptionID
			}
		}
	}
	if len(r.Options) > 0 {
		if allow {
			return r.Options[0].OptionID
		}
		return r.Options[len(r.Options)-1].OptionID
	}
	if allow {
		return "allow"
	}
	return "deny"
}

// PermissionOutcome is returned inside `session/request_permission` result.
type PermissionOutcome struct {
	Outcome  string `json:"outcome"`            // "selected" or "cancelled"
	OptionID string `json:"optionId,omitempty"` // set when Outcome == "selected"
}

// ElicitationRequest represents a structured `elicitation/create` server request.
type ElicitationRequest struct {
	RequestID       string          `json:"-"`
	SessionID       string          `json:"sessionId,omitempty"`
	ToolCallID      string          `json:"toolCallId,omitempty"`
	ElicitationID   string          `json:"elicitationId,omitempty"`
	Mode            string          `json:"mode,omitempty"`
	Title           string          `json:"title,omitempty"`
	Message         string          `json:"message,omitempty"`
	URL             string          `json:"url,omitempty"`
	RequestedSchema json.RawMessage `json:"requestedSchema,omitempty"`
}

// ParseElicitationRequest decodes and normalizes an `elicitation/create` payload.
func ParseElicitationRequest(reqID string, params json.RawMessage) (ElicitationRequest, error) {
	var wire struct {
		SessionID       string          `json:"sessionId,omitempty"`
		ToolCallID      string          `json:"toolCallId,omitempty"`
		ElicitationID   string          `json:"elicitationId,omitempty"`
		Mode            string          `json:"mode,omitempty"`
		Title           string          `json:"title,omitempty"`
		Message         string          `json:"message,omitempty"`
		URL             string          `json:"url,omitempty"`
		RequestedSchema json.RawMessage `json:"requestedSchema,omitempty"`
		Schema          json.RawMessage `json:"schema,omitempty"`
		Meta            struct {
			ToolCallID  string `json:"toolCallId,omitempty"`
			Antigravity struct {
				ToolCallID string `json:"toolCallId,omitempty"`
			} `json:"antigravity,omitempty"`
		} `json:"_meta,omitempty"`
	}
	if err := json.Unmarshal(params, &wire); err != nil {
		return ElicitationRequest{}, err
	}
	schema := wire.RequestedSchema
	if len(bytes.TrimSpace(schema)) == 0 || string(bytes.TrimSpace(schema)) == "null" {
		schema = wire.Schema
	}
	tcID := wire.ToolCallID
	if tcID == "" {
		tcID = wire.Meta.ToolCallID
	}
	if tcID == "" {
		tcID = wire.Meta.Antigravity.ToolCallID
	}
	return ElicitationRequest{
		RequestID:       reqID,
		SessionID:       wire.SessionID,
		ToolCallID:      tcID,
		ElicitationID:   wire.ElicitationID,
		Mode:            wire.Mode,
		Title:           wire.Title,
		Message:         wire.Message,
		URL:             wire.URL,
		RequestedSchema: schema,
	}, nil
}

// ElicitationResponse answers an `elicitation/create` server request.
type ElicitationResponse struct {
	Action  string         `json:"action"` // "accept", "decline", or "cancel"
	Content map[string]any `json:"content,omitempty"`
}
