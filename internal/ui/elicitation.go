package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/XYZ1024-alt/tern-agy/internal/acp"
	"github.com/XYZ1024-alt/tern-agy/internal/pathutil"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

type parsedQuestionOption struct {
	Value       string
	Label       string
	Detail      string
	Recommended bool
}

type parsedQuestion struct {
	Key          string // JSON schema property key, e.g. "q0"
	OtherKey     string // companion write-in key, e.g. "q0_other" (if present in schema)
	Prompt       string
	Description  string
	Multi        bool
	Required     bool
	AllowOther   bool
	Options      []parsedQuestionOption
	Selected     []string
	OtherBuf     Composer
	Skipped      bool
	EditingOther bool
	CursorIdx    int
}

type elicitationSession struct {
	Req            acp.ElicitationRequest
	Questions      []parsedQuestion
	Step           int
	TextKeys       []string // fallback non-choice string schema keys
	DraftBuf       Composer // fallback single-input draft
	LastNativeEdit time.Time
	ReplyCh        chan acp.ElicitationResponse
}

func newElicitationSession(req acp.ElicitationRequest) *elicitationSession {
	qs, textKeys := parseElicitationSchema(req.RequestedSchema)
	for i := range qs {
		if !qs[i].Multi && len(qs[i].Options) > 0 {
			for idx, opt := range qs[i].Options {
				if opt.Recommended {
					qs[i].Selected = []string{opt.Value}
					qs[i].CursorIdx = idx
					break
				}
			}
		}
	}
	return &elicitationSession{
		Req:       req,
		Questions: qs,
		TextKeys:  textKeys,
		ReplyCh:   make(chan acp.ElicitationResponse, 1),
	}
}

func (es *elicitationSession) HasQuestions() bool {
	return len(es.Questions) > 0
}

// ActiveFocusTarget returns the exact Dock input node ID that holds native text
// editing focus while this elicitation is active, or "" when keyboard navigation
// drives the choice cards directly.
func (es *elicitationSession) ActiveFocusTarget() string {
	if !es.HasQuestions() {
		if es.Req.Mode != "url" {
			return elicPromptInputID
		}
		return ""
	}
	idx := max(0, min(es.Step, len(es.Questions)-1))
	q := &es.Questions[idx]
	if q.AllowOther && q.EditingOther {
		return questionsNodePrefix + q.Key + ".other"
	}
	return ""
}

// SummaryAnswers formats answered questions into structured prompt/answer items
// for full-width vertical rendering in the transcript `ask_question` summary.
func (es *elicitationSession) SummaryAnswers() []QuestionAnswer {
	var out []QuestionAnswer
	for i := range es.Questions {
		q := &es.Questions[i]
		otherText := strings.TrimSpace(q.OtherBuf.String())
		var ans string
		switch {
		case q.Skipped:
			out = append(out, QuestionAnswer{
				Prompt:  q.Prompt,
				Answer:  "Skipped",
				Skipped: true,
			})
			continue
		case otherText != "" && len(q.Selected) == 0:
			ans = otherText
		case len(q.Selected) > 0:
			labels := make([]string, 0, len(q.Selected))
			for _, sel := range q.Selected {
				lbl := sel
				for _, opt := range q.Options {
					if opt.Value == sel && opt.Label != "" {
						lbl = opt.Label
						break
					}
				}
				labels = append(labels, lbl)
			}
			ans = strings.Join(labels, ", ")
			if otherText != "" {
				ans += " · " + otherText
			}
		default:
			continue
		}
		out = append(out, QuestionAnswer{
			Prompt: q.Prompt,
			Answer: ans,
		})
	}
	return out
}

func (a *App) onElicitationRequest(ctx context.Context, req acp.ElicitationRequest) (acp.ElicitationResponse, error) {
	el := newElicitationSession(req)
	a.mu.Lock()
	a.closeTransientPanelsLocked()
	a.elicQueue = append(a.elicQueue, el)
	a.forceFocus = true
	a.mu.Unlock()
	a.requestRedraw()

	select {
	case resp := <-el.ReplyCh:
		return resp, nil
	case <-ctx.Done():
		a.mu.Lock()
		wasActive := len(a.elicQueue) > 0
		if idx := slices.Index(a.elicQueue, el); idx >= 0 {
			a.elicQueue = slices.Delete(a.elicQueue, idx, idx+1)
		}
		nowDone := wasActive && len(a.elicQueue) == 0
		if nowDone {
			a.forceFocus = true
		}
		a.mu.Unlock()
		if nowDone {
			a.requestRedraw()
			a.focusComposer()
		}
		return acp.ElicitationResponse{Action: "cancel"}, ctx.Err()
	}
}

func (a *App) resolveElicitationLocked(accept bool) {
	if len(a.elicQueue) == 0 {
		return
	}
	front := a.elicQueue[0]
	a.elicQueue = a.elicQueue[1:]
	resp := acp.ElicitationResponse{Action: "decline"}
	if accept {
		resp = acp.ElicitationResponse{
			Action:  "accept",
			Content: front.BuildAcceptContent(),
		}
		a.attachElicitationSummaryLocked(front)
	}
	select {
	case front.ReplyCh <- resp:
	default:
	}
	a.forceFocus = true
	a.bumpViewCacheLocked()
}

func (a *App) attachElicitationSummaryLocked(es *elicitationSession) {
	items := es.SummaryAnswers()
	if len(items) == 0 {
		return
	}
	if tcID := es.Req.ToolCallID; tcID != "" {
		if it, ok := a.toolIndex[tcID]; ok && it.Tool != nil {
			it.Tool.QuestionSummary = items
			return
		}
	}
	if len(a.turns) == 0 {
		return
	}
	last := a.turns[len(a.turns)-1]
	for i := len(last.Items) - 1; i >= 0; i-- {
		it := last.Items[i]
		if it.Tool != nil && it.Tool.IsQuestion {
			it.Tool.QuestionSummary = items
			return
		}
	}
}

type rawJSONSchema struct {
	Type        string                   `json:"type"`
	Title       string                   `json:"title"`
	Description string                   `json:"description"`
	Required    []string                 `json:"required"`
	Properties  map[string]rawPropSchema `json:"properties"`
}

type rawPropSchema struct {
	Type        string          `json:"type"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Enum        []string        `json:"enum"`
	EnumNames   []string        `json:"enumNames"`
	OneOf       []rawEnumChoice `json:"oneOf"`
	AnyOf       []rawEnumChoice `json:"anyOf"`
	Items       *rawItemsSchema `json:"items"`
}

type rawItemsSchema struct {
	Type      string          `json:"type"`
	Enum      []string        `json:"enum"`
	EnumNames []string        `json:"enumNames"`
	OneOf     []rawEnumChoice `json:"oneOf"`
	AnyOf     []rawEnumChoice `json:"anyOf"`
}

type rawEnumChoice struct {
	Type        string   `json:"type"`
	Const       string   `json:"const"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Enum        []string `json:"enum"`
	EnumNames   []string `json:"enumNames"`
}

func parseElicitationSchema(raw json.RawMessage) (questions []parsedQuestion, plainTextKeys []string) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var schema rawJSONSchema
	if json.Unmarshal(raw, &schema) != nil || len(schema.Properties) == 0 {
		return nil, nil
	}

	reqSet := make(map[string]bool, len(schema.Required))
	for _, r := range schema.Required {
		reqSet[r] = true
	}

	keys := make([]string, 0, len(schema.Properties))
	for k := range schema.Properties {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return naturalSchemaKeyLess(keys[i], keys[j])
	})

	consumedOther := make(map[string]bool)
	for _, k := range keys {
		if strings.HasSuffix(k, "_other") || strings.HasSuffix(k, "_write_in") {
			base := strings.TrimSuffix(strings.TrimSuffix(k, "_other"), "_write_in")
			if _, hasBase := schema.Properties[base]; hasBase {
				consumedOther[k] = true
			}
		}
	}

	for _, k := range keys {
		if consumedOther[k] {
			continue
		}
		prop := schema.Properties[k]
		opts, isMulti, unionAllowsOther := extractSchemaChoices(prop)
		if len(opts) == 0 {
			plainTextKeys = append(plainTextKeys, k)
			continue
		}

		otherKey := ""
		allowOther := unionAllowsOther
		for _, suffix := range []string{"_other", "_write_in"} {
			if _, ok := schema.Properties[k+suffix]; ok {
				otherKey = k + suffix
				allowOther = true
				break
			}
		}

		prompt := strings.TrimSpace(firstNonEmptyStr(prop.Title, prop.Description, k))
		desc := ""
		if prop.Title != "" && prop.Description != "" && prop.Description != prop.Title {
			desc = strings.TrimSpace(prop.Description)
		}

		questions = append(questions, parsedQuestion{
			Key:         k,
			OtherKey:    otherKey,
			Prompt:      prompt,
			Description: desc,
			Multi:       isMulti,
			Required:    reqSet[k],
			AllowOther:  allowOther,
			Options:     opts,
		})
	}
	return questions, plainTextKeys
}

func extractSchemaChoices(prop rawPropSchema) (choices []parsedQuestionOption, multi bool, hasFreeformBranch bool) {
	if prop.Type == "array" && prop.Items != nil {
		opts, free := buildChoicesFromLists(prop.Items.OneOf, prop.Items.AnyOf, prop.Items.Enum, prop.Items.EnumNames)
		return opts, true, free
	}
	opts, free := buildChoicesFromLists(prop.OneOf, prop.AnyOf, prop.Enum, prop.EnumNames)
	return opts, false, free
}

func buildChoicesFromLists(oneOf, anyOf []rawEnumChoice, enums, enumNames []string) ([]parsedQuestionOption, bool) {
	titled := oneOf
	if len(titled) == 0 {
		titled = anyOf
	}
	var out []parsedQuestionOption
	hasFreeform := false
	if len(titled) > 0 {
		for _, item := range titled {
			if len(item.Enum) > 0 {
				nested, _ := buildChoicesFromLists(nil, nil, item.Enum, item.EnumNames)
				out = append(out, nested...)
				continue
			}
			if item.Const == "" {
				if item.Type == "string" {
					hasFreeform = true
					continue
				}
				if item.Title == "" {
					continue
				}
			}
			val := firstNonEmptyStr(item.Const, item.Title)
			lbl, detail, rec := formatChoiceLabelAndDetail(firstNonEmptyStr(item.Title, item.Const), item.Description)
			out = append(out, parsedQuestionOption{
				Value:       val,
				Label:       lbl,
				Detail:      detail,
				Recommended: rec,
			})
		}
		if len(out) > 0 {
			return out, hasFreeform
		}
	}

	for i, val := range enums {
		rawLabel := val
		if i < len(enumNames) && enumNames[i] != "" {
			rawLabel = enumNames[i]
		}
		lbl, detail, rec := formatChoiceLabelAndDetail(rawLabel, "")
		out = append(out, parsedQuestionOption{
			Value:       val,
			Label:       lbl,
			Detail:      detail,
			Recommended: rec,
		})
	}
	return out, hasFreeform
}

func formatChoiceLabelAndDetail(rawTitle, schemaDesc string) (label string, detail string, recommended bool) {
	clean, rec := splitRecommendedPrefix(rawTitle)
	desc := strings.TrimSpace(schemaDesc)
	if desc == "" {
		clean, desc = splitLongChoiceHeadline(clean)
	}
	switch {
	case rec && desc != "":
		detail = "Recommended · " + desc
	case rec:
		detail = "Recommended"
	default:
		detail = desc
	}
	return clean, detail, rec
}

func splitLongChoiceHeadline(text string) (headline, detail string) {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= 22 {
		return string(runes), ""
	}
	depth := 0
	for i, r := range runes {
		switch r {
		case '(', '（', '[', '【':
			depth++
		case ')', '）', ']', '】':
			if depth > 0 {
				depth--
			}
		case '：':
			if depth == 0 && i >= 2 && i <= 36 && len(runes)-(i+1) >= 4 {
				left := strings.TrimSpace(string(runes[:i]))
				right := strings.TrimSpace(string(runes[i+1:]))
				if left != "" && right != "" {
					return left, right
				}
			}
		case ':':
			if depth == 0 && i >= 2 && i <= 36 && i+1 < len(runes) && runes[i+1] == ' ' && len(runes)-(i+2) >= 4 {
				left := strings.TrimSpace(string(runes[:i]))
				right := strings.TrimSpace(string(runes[i+2:]))
				if left != "" && right != "" {
					return left, right
				}
			}
		}
	}
	for _, sep := range []string{" —— ", " — "} {
		if left, right, ok := strings.Cut(string(runes), sep); ok {
			lRunes := []rune(strings.TrimSpace(left))
			rRunes := []rune(strings.TrimSpace(right))
			if len(lRunes) >= 2 && len(lRunes) <= 36 && len(rRunes) >= 4 {
				return string(lRunes), string(rRunes)
			}
		}
	}
	return string(runes), ""
}

func splitRecommendedPrefix(s string) (clean string, recommended bool) {
	trimmed := strings.TrimSpace(s)
	for _, pfx := range []string{"(Recommended)", "(recommended)", "（推荐）"} {
		if strings.HasPrefix(trimmed, pfx) {
			rest := strings.TrimSpace(trimmed[len(pfx):])
			if rest != "" {
				return rest, true
			}
		}
	}
	return trimmed, false
}

func naturalSchemaKeyLess(a, b string) bool {
	var ai, bi int
	_, errA := fmt.Sscanf(a, "q%d", &ai)
	_, errB := fmt.Sscanf(b, "q%d", &bi)
	if errA == nil && errB == nil && ai != bi {
		return ai < bi
	}
	return a < b
}

func (es *elicitationSession) BuildAcceptContent() map[string]any {
	if !es.HasQuestions() {
		ans := strings.TrimSpace(es.DraftBuf.String())
		if len(es.TextKeys) > 0 {
			out := make(map[string]any, len(es.TextKeys))
			for _, k := range es.TextKeys {
				out[k] = ans
			}
			return out
		}
		return map[string]any{"value": ans}
	}

	content := make(map[string]any, len(es.Questions)*2)
	for i := range es.Questions {
		q := &es.Questions[i]
		if q.Skipped {
			continue
		}
		other := strings.TrimSpace(q.OtherBuf.String())
		if q.OtherKey != "" && other != "" {
			content[q.OtherKey] = other
		}
		if q.Multi {
			vals := slices.Clone(q.Selected)
			if len(vals) == 0 && other != "" && q.OtherKey == "" {
				vals = []string{other}
			}
			if vals == nil {
				vals = []string{}
			}
			content[q.Key] = vals
		} else {
			chosen := ""
			if len(q.Selected) > 0 {
				chosen = q.Selected[0]
			} else if other != "" && q.OtherKey == "" {
				chosen = other
			}
			if chosen != "" {
				content[q.Key] = chosen
			}
		}
	}
	return content
}

func applySingleLineKeyEdit(buf *Composer, k tern.Key, recentNativeEdit time.Time) (edited bool, inserted bool) {
	switch {
	case k.Is("ctrl+y"), k.Is("ctrl+shift+z"), k.Is("shift+meta+z"):
		return buf.Redo(), false
	case k.Is("ctrl+z"), k.Is("meta+z"):
		return buf.Undo(), false
	case k.Is("backspace"):
		if time.Since(recentNativeEdit) < 50*time.Millisecond {
			return false, false
		}
		buf.DeleteRange(buf.PrevChar(), buf.cursor)
		return true, false
	case k.Is("alt+backspace"), k.Is("ctrl+backspace"), k.Is("ctrl+w"):
		buf.DeleteRange(buf.PrevWord(), buf.cursor)
		return true, false
	case k.Is("delete"):
		if time.Since(recentNativeEdit) < 50*time.Millisecond {
			return false, false
		}
		buf.DeleteRange(buf.cursor, buf.NextChar())
		return true, false
	case k.Is("ctrl+u"):
		buf.Reset()
		return true, false
	case k.Is("left"), k.Is("ctrl+b"):
		buf.cursor = buf.PrevChar()
		return true, false
	case k.Is("right"), k.Is("ctrl+f"):
		buf.cursor = buf.NextChar()
		return true, false
	case k.Is("alt+left"), k.Is("ctrl+left"), k.Is("alt+b"):
		buf.cursor = buf.PrevWord()
		return true, false
	case k.Is("alt+right"), k.Is("ctrl+right"), k.Is("alt+f"):
		buf.cursor = buf.NextWord()
		return true, false
	case k.Is("home"), k.Is("ctrl+a"), k.Is("meta+left"):
		buf.cursor = 0
		return true, false
	case k.Is("end"), k.Is("ctrl+e"), k.Is("meta+right"):
		buf.cursor = len(buf.text)
		return true, false
	case k.Is("meta+backspace"):
		buf.DeleteRange(0, buf.cursor)
		return true, false
	case k.Name == "paste" || (k.Text != "" && !k.Ctrl && !k.Alt && !k.Meta):
		if time.Since(recentNativeEdit) < 60*time.Millisecond {
			return false, false
		}
		clean := strings.ReplaceAll(strings.ReplaceAll(k.Text, "\r", " "), "\n", " ")
		if clean != "" {
			buf.Insert(clean)
			return true, true
		}
	}
	return false, false
}

func (es *elicitationSession) HandleKey(k tern.Key) (done bool, accept bool) {
	if !es.HasQuestions() {
		switch {
		case k.Is("enter"):
			return true, true
		case k.Is("escape"):
			return true, false
		case k.Is("ctrl+o") && es.Req.URL != "":
			openExternalBrowserURL(es.Req.URL)
			return false, false
		default:
			applySingleLineKeyEdit(&es.DraftBuf, k, es.LastNativeEdit)
		}
		return false, false
	}

	es.Step = max(0, min(es.Step, len(es.Questions)-1))
	q := &es.Questions[es.Step]
	totalSlots := len(q.Options)
	if q.AllowOther {
		totalSlots++
	}

	if q.EditingOther {
		switch {
		case k.Is("escape"):
			q.EditingOther = false
			if len(q.Options) > 0 && q.CursorIdx >= len(q.Options) {
				q.CursorIdx = len(q.Options) - 1
			}
			return false, false
		case k.Is("up"):
			q.EditingOther = false
			if len(q.Options) > 0 {
				q.CursorIdx = len(q.Options) - 1
			}
			return false, false
		case k.Is("enter"):
			return es.confirmCurrentStep(q)
		default:
			if _, inserted := applySingleLineKeyEdit(&q.OtherBuf, k, es.LastNativeEdit); inserted {
				q.Skipped = false
				if !q.Multi {
					q.Selected = nil
				}
			}
		}
		return false, false
	}

	switch {
	case k.Is("escape"):
		return true, false

	case k.Is("left"), k.Is("shift+tab"):
		if es.Step > 0 {
			es.Step--
		}
		return false, false

	case k.Is("right"), k.Is("tab"):
		if es.Step+1 < len(es.Questions) {
			es.Step++
		} else if k.Is("tab") && q.AllowOther {
			q.CursorIdx = len(q.Options)
			q.EditingOther = true
		}
		return false, false

	case k.Is("up"), k.Is("k"):
		if totalSlots > 0 {
			q.CursorIdx = (q.CursorIdx - 1 + totalSlots) % totalSlots
			if q.AllowOther && q.CursorIdx == len(q.Options) {
				q.EditingOther = true
			} else if !q.Multi && q.CursorIdx < len(q.Options) {
				q.Selected = []string{q.Options[q.CursorIdx].Value}
				q.Skipped = false
			}
		}
		return false, false

	case k.Is("down"), k.Is("j"):
		if totalSlots > 0 {
			q.CursorIdx = (q.CursorIdx + 1) % totalSlots
			if q.AllowOther && q.CursorIdx == len(q.Options) {
				q.EditingOther = true
			} else if !q.Multi && q.CursorIdx < len(q.Options) {
				q.Selected = []string{q.Options[q.CursorIdx].Value}
				q.Skipped = false
			}
		}
		return false, false

	case k.Text == " " && !k.Ctrl && !k.Alt && !k.Meta:
		if q.CursorIdx >= 0 && q.CursorIdx < len(q.Options) {
			es.toggleChoice(q, q.Options[q.CursorIdx].Value)
		}
		return false, false

	case k.Is("o") && q.AllowOther:
		q.CursorIdx = len(q.Options)
		q.EditingOther = true
		return false, false

	case k.Is("s") && !q.Required:
		return es.skipCurrentStep(q)

	case len(k.Text) == 1 && k.Text[0] >= '1' && k.Text[0] <= '9' && !k.Ctrl && !k.Alt && !k.Meta:
		idx := int(k.Text[0] - '1')
		if idx < len(q.Options) {
			q.CursorIdx = idx
			val := q.Options[idx].Value
			if q.Multi {
				es.toggleChoice(q, val)
			} else {
				q.Selected = []string{val}
				q.Skipped = false
			}
		} else if q.AllowOther && idx == len(q.Options) {
			q.CursorIdx = len(q.Options)
			q.EditingOther = true
		}
		return false, false

	case k.Name == "paste" && q.AllowOther && k.Text != "":
		q.CursorIdx = len(q.Options)
		q.EditingOther = true
		if time.Since(es.LastNativeEdit) >= 60*time.Millisecond {
			clean := strings.ReplaceAll(strings.ReplaceAll(k.Text, "\r", " "), "\n", " ")
			q.OtherBuf.Insert(clean)
		}
		q.Skipped = false
		if !q.Multi {
			q.Selected = nil
		}
		return false, false

	case k.Is("enter"):
		return es.confirmCurrentStep(q)
	}
	return false, false
}

func (es *elicitationSession) confirmCurrentStep(q *parsedQuestion) (done bool, accept bool) {
	otherText := strings.TrimSpace(q.OtherBuf.String())
	if !q.Multi && len(q.Selected) == 0 && otherText == "" && q.CursorIdx >= 0 && q.CursorIdx < len(q.Options) {
		q.Selected = []string{q.Options[q.CursorIdx].Value}
		q.Skipped = false
	}
	if q.Required && len(q.Selected) == 0 && otherText == "" {
		return false, false
	}
	q.EditingOther = false
	if es.Step+1 < len(es.Questions) {
		es.Step++
		return false, false
	}
	return true, true
}

func (es *elicitationSession) skipCurrentStep(q *parsedQuestion) (done bool, accept bool) {
	q.Skipped = true
	q.Selected = nil
	q.OtherBuf.Reset()
	q.EditingOther = false
	if es.Step+1 < len(es.Questions) {
		es.Step++
		return false, false
	}
	return true, true
}

func (es *elicitationSession) toggleChoice(q *parsedQuestion, val string) {
	q.Skipped = false
	if !q.Multi {
		q.Selected = []string{val}
		return
	}
	if idx := slices.Index(q.Selected, val); idx >= 0 {
		q.Selected = slices.Delete(q.Selected, idx, idx+1)
	} else {
		q.Selected = append(q.Selected, val)
	}
}

// buildElicitationDockNodeLocked mounts native `ui.Questions` directly in the Dock
// above the seated composer WITHOUT wrapping it in extra `ui.Card` chrome, or a
// clean minimal prompt row for non-choice text/URL elicitations.
func (a *App) buildElicitationDockNodeLocked(es *elicitationSession) tern.Element {
	if es.HasQuestions() {
		return a.buildNativeQuestionsLocked(es)
	}

	label := strings.TrimSpace(firstNonEmptyStr(es.Req.Message, es.Req.Title, es.Req.URL, "Input requested"))
	cur := es.DraftBuf.CursorUTF16()
	draftText := es.DraftBuf.String()

	finish := func(accept bool) {
		var focusBack bool
		var steers []promptLaunch
		a.mu.Lock()
		if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
			a.resolveElicitationLocked(accept)
			focusBack = len(a.elicQueue) == 0
			if accept {
				steers = a.dispatchPendingSteersLocked()
			}
		}
		a.mu.Unlock()
		a.requestRedraw()
		if focusBack {
			a.focusComposer()
		}
		a.launchPrompts(steers)
	}

	var rows []tern.Element
	headKids := []tern.Element{
		ui.Icon{Common: ui.Common{Key: "ic", Tone: ui.ToneAccent}, Name: ui.IconHelp},
		ui.Text{
			Common: ui.Common{Key: "lbl", Grow: 1},
			Spans:  []ui.Span{{T: label, S: "strong"}},
			Wrap:   ui.WrapWord,
		},
	}
	if es.Req.URL != "" {
		urlStr := es.Req.URL
		headKids = append(headKids, ui.Button{
			Common: ui.Common{
				Key:     "open_url",
				OnClick: func(*tern.Action) { openExternalBrowserURL(urlStr) },
			},
			Text:    "Open Link",
			Icon:    ui.IconOpen,
			Keys:    []string{"ctrl", "o"},
			Variant: ui.ButtonDefault,
			Size:    ui.SizeSM,
		})
	}
	if es.Req.Mode == "url" {
		headKids = append(headKids,
			ui.Button{
				Common:  ui.Common{Key: "decline", OnClick: func(*tern.Action) { finish(false) }},
				Text:    "Cancel",
				Keys:    []string{"esc"},
				Variant: ui.ButtonQuiet,
				Size:    ui.SizeSM,
			},
			ui.Button{
				Common:  ui.Common{Key: "ok", OnClick: func(*tern.Action) { finish(true) }},
				Text:    "Continue",
				Keys:    []string{"enter"},
				Variant: ui.ButtonPrimary,
				Size:    ui.SizeSM,
			},
		)
	}
	rows = append(rows, ui.Row{
		Common:   ui.Common{Key: "head"},
		Align:    ui.AlignCenter,
		Gap:      ui.GapSM,
		Children: headKids,
	})

	if es.Req.Mode != "url" {
		rows = append(rows, ui.Input{
			Common: ui.Common{
				Key: "ans",
				OnFocus: func(ev *tern.Focus) {
					a.mu.Lock()
					sf := a.surface
					a.mu.Unlock()
					if sf != nil && !sf.Closed() {
						_ = sf.Focus(ev.ID)
					}
				},
				OnEdit: func(ev *tern.Edit) {
					a.mu.Lock()
					if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
						if es.DraftBuf.ApplyNativeEdit(ev.From, ev.To, ev.Text, ev.Cursor, ev.Len) {
							if ev.From != ev.To || ev.Text != "" {
								es.LastNativeEdit = time.Now()
							}
						}
					}
					a.mu.Unlock()
					a.requestRedraw()
				},
				OnUndo: func(*tern.Undo) {
					a.mu.Lock()
					if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
						es.DraftBuf.Undo()
					}
					a.mu.Unlock()
					a.requestRedraw()
				},
				OnSend: func(ev *tern.Send) {
					a.mu.Lock()
					if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
						if strings.TrimSpace(ev.Text) != "" {
							es.DraftBuf.Set(ev.Text)
						}
					}
					a.mu.Unlock()
					finish(true)
				},
				OnAction: map[string]func(*tern.Action){
					"clear": func(*tern.Action) {
						a.mu.Lock()
						if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
							es.DraftBuf.Reset()
						}
						a.mu.Unlock()
						a.requestRedraw()
					},
					"submit": func(*tern.Action) { finish(true) },
					"cancel": func(*tern.Action) { finish(false) },
				},
			},
			Field: ui.Field{
				Text:        draftText,
				Cursor:      &cur,
				Placeholder: ui.T("Type response…"),
				Sendable:    true,
				Variant:     ui.InputField,
				Buttons: []ui.FieldButton{
					{Act: "cancel", Text: "Cancel", Variant: ui.ButtonQuiet, Keys: []string{"esc"}},
					{Act: "submit", Text: "Submit", Variant: ui.ButtonPrimary, Keys: []string{"enter"}},
				},
			},
			Clear: draftText != "",
		})
	}

	return ui.Col{
		Common:   ui.Common{Key: "elic_prompt", Role: "tagy.elic.prompt"},
		Gap:      ui.GapXS,
		Children: rows,
	}
}

func (a *App) buildNativeQuestionsLocked(es *elicitationSession) tern.Element {
	stepIdx := max(0, min(es.Step, len(es.Questions)-1))

	qItems := make([]ui.Question, 0, len(es.Questions))
	answers := make(map[string]any, len(es.Questions))
	var otherChildren []tern.Element

	for qi := range es.Questions {
		pq := &es.Questions[qi]
		choices := make([]ui.Choice, 0, len(pq.Options))
		for _, opt := range pq.Options {
			choices = append(choices, ui.Choice{
				Value:  opt.Value,
				Label:  opt.Label,
				Detail: opt.Detail,
			})
		}

		var otherSpec *ui.Other
		if pq.AllowOther {
			otherSpec = &ui.Other{Placeholder: "Type custom answer…"}
			cur16 := pq.OtherBuf.CursorUTF16()
			rawOther := pq.OtherBuf.String()
			qKey := pq.Key
			var idleKeys []string
			if !pq.EditingOther && rawOther == "" {
				idleKeys = []string{"o"}
			}
			otherIcon := ui.IconPen
			if strings.TrimSpace(rawOther) != "" && (pq.Multi || len(pq.Selected) == 0) {
				otherIcon = ui.IconCheck
			}
			otherChildren = append(otherChildren, ui.Input{
				Common: ui.Common{
					Key: qKey + ".other",
					OnFocus: func(ev *tern.Focus) {
						a.mu.Lock()
						for idx := range es.Questions {
							if es.Questions[idx].Key == qKey {
								es.Step = idx
								es.Questions[idx].CursorIdx = len(es.Questions[idx].Options)
								es.Questions[idx].EditingOther = true
								break
							}
						}
						sf := a.surface
						a.mu.Unlock()
						if sf != nil && !sf.Closed() {
							_ = sf.Focus(ev.ID)
						}
						a.requestRedraw()
					},
					OnEdit: func(ev *tern.Edit) {
						a.mu.Lock()
						if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
							for idx := range es.Questions {
								if es.Questions[idx].Key == qKey {
									cq := &es.Questions[idx]
									es.Step = idx
									cq.EditingOther = true
									cq.CursorIdx = len(cq.Options)
									if cq.OtherBuf.ApplyNativeEdit(ev.From, ev.To, ev.Text, ev.Cursor, ev.Len) {
										if ev.From != ev.To || ev.Text != "" {
											es.LastNativeEdit = time.Now()
										}
										cq.Skipped = false
										if strings.TrimSpace(cq.OtherBuf.String()) != "" && !cq.Multi {
											cq.Selected = nil
										}
									}
									break
								}
							}
						}
						a.mu.Unlock()
						a.requestRedraw()
					},
					OnUndo: func(*tern.Undo) {
						a.mu.Lock()
						if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
							for idx := range es.Questions {
								if es.Questions[idx].Key == qKey {
									es.Questions[idx].OtherBuf.Undo()
									break
								}
							}
						}
						a.mu.Unlock()
						a.requestRedraw()
					},
					OnAction: map[string]func(*tern.Action){
						"clear": func(*tern.Action) {
							a.mu.Lock()
							if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
								for idx := range es.Questions {
									if es.Questions[idx].Key == qKey {
										es.Questions[idx].OtherBuf.Reset()
										break
									}
								}
							}
							a.mu.Unlock()
							a.requestRedraw()
						},
					},
				},
				Icon:  otherIcon,
				Keys:  idleKeys,
				Clear: rawOther != "",
				Field: ui.Field{
					Text:        rawOther,
					Cursor:      &cur16,
					Placeholder: ui.T("Type custom answer…"),
					Variant:     ui.InputField,
				},
			})
		}

		otherTrimmed := strings.TrimSpace(pq.OtherBuf.String())
		switch {
		case pq.Skipped:
			// Leave omitted from answers map.
		case pq.Multi:
			if len(pq.Selected) > 0 {
				answers[pq.Key] = slices.Clone(pq.Selected)
			} else if otherTrimmed != "" {
				answers[pq.Key] = []string{otherTrimmed}
			}
		default:
			if len(pq.Selected) > 0 {
				answers[pq.Key] = pq.Selected[0]
			} else if otherTrimmed != "" {
				answers[pq.Key] = otherTrimmed
			} else if qi == stepIdx && !pq.EditingOther && pq.CursorIdx >= 0 && pq.CursorIdx < len(pq.Options) {
				answers[pq.Key] = pq.Options[pq.CursorIdx].Value
			}
		}

		desc := pq.Description
		if qi == 0 && desc == "" {
			if intro := strings.TrimSpace(es.Req.Message); intro != "" && intro != pq.Prompt {
				desc = intro
			}
		}

		qItems = append(qItems, ui.Question{
			ID:          pq.Key,
			Prompt:      pq.Prompt,
			Description: desc,
			Choices:     choices,
			Multi:       pq.Multi,
			Other:       otherSpec,
			Required:    pq.Required,
		})
	}

	applyQuestionAnswer := func(qKey string, rawVal any) {
		for idx := range es.Questions {
			if es.Questions[idx].Key != qKey {
				continue
			}
			cq := &es.Questions[idx]
			cq.Skipped = false
			switch v := rawVal.(type) {
			case string:
				matchedOpt := -1
				for oi, opt := range cq.Options {
					if opt.Value == v {
						matchedOpt = oi
						break
					}
				}
				if matchedOpt >= 0 {
					cq.CursorIdx = matchedOpt
					cq.EditingOther = false
					cq.Selected = []string{v}
				} else if cq.AllowOther {
					cq.Selected = nil
					cq.OtherBuf.Set(v)
					cq.CursorIdx = len(cq.Options)
					cq.EditingOther = true
				}
			case []any:
				var nextSel []string
				for _, elem := range v {
					if s, ok := elem.(string); ok && s != "" {
						nextSel = append(nextSel, s)
					}
				}
				cq.Selected = nextSel
				cq.EditingOther = false
			case []string:
				cq.Selected = slices.Clone(v)
				cq.EditingOther = false
			}
			return
		}
	}

	return ui.Questions{
		Common: ui.Common{
			Key:  "questions",
			Role: "tagy.questions",
			OnChange: func(ev *tern.Change) {
				a.mu.Lock()
				if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
					targetKey := ev.Item
					if targetKey == "" && es.Step >= 0 && es.Step < len(es.Questions) {
						targetKey = es.Questions[es.Step].Key
					}
					applyQuestionAnswer(targetKey, ev.Value)
				}
				a.mu.Unlock()
				a.requestRedraw()
			},
			OnSelect: func(ev *tern.Select) {
				a.mu.Lock()
				if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
					for idx := range es.Questions {
						if es.Questions[idx].Key == ev.Item {
							es.Questions[es.Step].EditingOther = false
							es.Step = idx
							break
						}
					}
				}
				a.mu.Unlock()
				a.requestRedraw()
			},
			OnAction: map[string]func(*tern.Action){
				"next": func(*tern.Action) {
					var focusBack bool
					var steers []promptLaunch
					a.mu.Lock()
					if len(a.elicQueue) > 0 && a.elicQueue[0] == es && es.Step < len(es.Questions) {
						if done, accept := es.confirmCurrentStep(&es.Questions[es.Step]); done {
							a.resolveElicitationLocked(accept)
							focusBack = len(a.elicQueue) == 0
							if accept {
								steers = a.dispatchPendingSteersLocked()
							}
						}
					}
					a.mu.Unlock()
					a.requestRedraw()
					if focusBack {
						a.focusComposer()
					}
					a.launchPrompts(steers)
				},
				"back": func(*tern.Action) {
					a.mu.Lock()
					if len(a.elicQueue) > 0 && a.elicQueue[0] == es && es.Step > 0 {
						es.Questions[es.Step].EditingOther = false
						es.Step--
					}
					a.mu.Unlock()
					a.requestRedraw()
				},
				"skip": func(*tern.Action) {
					var focusBack bool
					var steers []promptLaunch
					a.mu.Lock()
					if len(a.elicQueue) > 0 && a.elicQueue[0] == es && es.Step < len(es.Questions) {
						if done, accept := es.skipCurrentStep(&es.Questions[es.Step]); done {
							a.resolveElicitationLocked(accept)
							focusBack = len(a.elicQueue) == 0
							if accept {
								steers = a.dispatchPendingSteersLocked()
							}
						}
					}
					a.mu.Unlock()
					a.requestRedraw()
					if focusBack {
						a.focusComposer()
					}
					a.launchPrompts(steers)
				},
				"submit": func(ev *tern.Action) {
					var focusBack bool
					var steers []promptLaunch
					a.mu.Lock()
					if len(a.elicQueue) > 0 && a.elicQueue[0] == es {
						if m, ok := ev.Value.(map[string]any); ok {
							for k, val := range m {
								applyQuestionAnswer(k, val)
							}
						}
						a.resolveElicitationLocked(true)
						focusBack = len(a.elicQueue) == 0
						steers = a.dispatchPendingSteersLocked()
					}
					a.mu.Unlock()
					a.requestRedraw()
					if focusBack {
						a.focusComposer()
					}
					a.launchPrompts(steers)
				},
			},
		},
		Variant:  ui.QuestionsSteps,
		Step:     stepIdx,
		Items:    qItems,
		Answers:  answers,
		Submit:   "Submit",
		Children: otherChildren,
	}
}

func openExternalBrowserURL(rawURL string) {
	u := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return
	}
	var name string
	var args []string
	switch runtime.GOOS {
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", u}
	case "darwin":
		name, args = "open", []string{u}
	default:
		name, args = "xdg-open", []string{u}
	}
	cmd := pathutil.BackgroundCommand(name, args...)
	if cmd.Start() == nil {
		_ = pathutil.BindKillOnClose(cmd.Process)
	}
}
