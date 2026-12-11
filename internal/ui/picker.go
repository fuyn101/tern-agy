package ui

import (
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

// PickerLevelStep is one discrete rung in a picker's native stepped `level` bar.
type PickerLevelStep struct {
	ID    string
	Label string
}

// PickerLevel describes Tern's native stepped shader slider (e.g. thinking
// effort inside the `omp`-style model picker).
type PickerLevel struct {
	Label    string
	Detail   string
	Icon     ui.IconName
	Value    string
	Steps    []PickerLevelStep
	Keys     []string
	Disabled any // bool or tooltip string
}

func (l *PickerLevel) toProp() map[string]any {
	if l == nil {
		return nil
	}
	steps := make([]map[string]string, 0, len(l.Steps))
	for _, s := range l.Steps {
		steps = append(steps, map[string]string{
			"id":    s.ID,
			"label": firstNonEmptyStr(s.Label, s.ID),
		})
	}
	m := map[string]any{
		"label": l.Label,
		"steps": steps,
		"value": l.Value,
	}
	if l.Detail != "" {
		m["detail"] = l.Detail
	}
	if l.Icon != "" {
		m["icon"] = string(l.Icon)
	}
	if len(l.Keys) > 0 {
		m["keys"] = l.Keys
	}
	if l.Disabled != nil {
		m["disabled"] = l.Disabled
	}
	return m
}

// PickerChoice is one selectable row inside a keyboard-navigable `ui.Picker`.
type PickerChoice struct {
	ID         string
	Group      string
	GroupLabel string
	Tab        string
	Label      string
	Detail     string
	Icon       ui.IconName
	Mark       *ui.Face
	Dot        ui.Tone
	Mono       bool
	Facts      map[string]any
	Badges     []string
	BadgeChips []ui.Chip
	Chips      []ui.RoleChip
	Tone       ui.Tone
	Title      string
	SearchText string
	Current    bool
	Preview    string
	OnPick     func()
}

// PickerMenu manages state, fuzzy search query editing, UTF-16 match highlights,
// grouping, tabs, an optional stepped `level` control, and keyboard navigation
// for `/model`, `/effort`, `/mode`, and `/resume` pickers rendered directly at
// the `Layer` root via native `ui.Picker`.
type PickerMenu struct {
	ConfigID       string
	Title          string
	Subtitle       string
	Noun           string
	Icon           ui.IconName
	Size           ui.Size
	Layout         ui.PickerLayout
	Anchor         string // e.g. "composer" for an omp-style drop-up anchored to composer
	Density        string // "regular" or "snug"
	Search         string // "head", "list", or "bar"
	HideQuery      bool
	Placeholder    string
	PrimaryLabel   string
	EmptyText      string
	Columns        []ui.PickerColumn
	Tabs           []ui.Tab
	ActiveTab      string
	Loading        bool
	Error          string
	Items          []PickerChoice
	FilterBuf      Composer
	LastNativeEdit time.Time
	Sel            int // index into VisibleIndices()
	// LevelFn builds the optional stepped `level` bar while `a.mu` is held.
	LevelFn func(selectedID string) *PickerLevel
	// OnLevel runs off-lock when the user clicks, drags, or steps `level`.
	OnLevel func(value string)
}

func (m *PickerMenu) matchesTab(it PickerChoice) bool {
	if len(m.Tabs) == 0 || m.ActiveTab == "" || m.ActiveTab == "all" || it.Tab == "" {
		return true
	}
	return it.Tab == m.ActiveTab
}

func (m *PickerMenu) tabItemCount() int {
	n := 0
	for _, it := range m.Items {
		if m.matchesTab(it) {
			n++
		}
	}
	return n
}

// VisibleIndices returns indices into m.Items matching the active tab and
// FilterBuf fuzzy subsequence query. Original grouping order is preserved when
// the query is empty; filtered results are ranked by match score.
func (m *PickerMenu) VisibleIndices() []int {
	q := strings.TrimSpace(m.FilterBuf.String())
	if q == "" {
		out := make([]int, 0, len(m.Items))
		for i, it := range m.Items {
			if m.matchesTab(it) {
				out = append(out, i)
			}
		}
		return out
	}

	type scored struct {
		idx   int
		score int
	}
	matches := make([]scored, 0, len(m.Items))
	for i, it := range m.Items {
		if !m.matchesTab(it) {
			continue
		}
		best, ok := scorePickerChoice(it, q)
		if ok {
			matches = append(matches, scored{idx: i, score: best})
		}
	}
	slices.SortStableFunc(matches, func(a, b scored) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return a.idx - b.idx
	})
	out := make([]int, len(matches))
	for i, s := range matches {
		out[i] = s.idx
	}
	return out
}

func scorePickerChoice(it PickerChoice, query string) (int, bool) {
	best := 0
	matched := false
	consider := func(field string, bonus int) {
		if field == "" {
			return
		}
		if s, _, ok := fuzzyMatchUTF16(field, query); ok {
			total := s + bonus
			if !matched || total > best {
				best = total
				matched = true
			}
		}
	}
	consider(it.Label, 40)
	consider(it.ID, 24)
	consider(it.GroupLabel, 14)
	consider(it.Detail, 8)
	consider(it.SearchText, 6)
	return best, matched
}

func (m *PickerMenu) selectedIDLocked(vis []int) string {
	if len(vis) == 0 {
		return ""
	}
	idx := max(0, min(m.Sel, len(vis)-1))
	return m.Items[vis[idx]].ID
}

// SelectCurrent positions the highlight on the first Current item.
func (m *PickerMenu) SelectCurrent() {
	for vi, idx := range m.VisibleIndices() {
		if m.Items[idx].Current {
			m.Sel = vi
			return
		}
	}
	m.Sel = 0
}

// HandleKey processes a keyboard event while the picker is open (caller holds a.mu).
func (m *PickerMenu) HandleKey(k tern.Key) (closeMenu bool, onPick func()) {
	vis := m.VisibleIndices()
	if m.LevelFn != nil && m.OnLevel != nil {
		stepLeft := k.Is("alt+left") || ((m.HideQuery || m.FilterBuf.Empty()) && k.Is("left"))
		stepRight := k.Is("alt+right") || ((m.HideQuery || m.FilterBuf.Empty()) && k.Is("right"))
		if stepLeft || stepRight {
			lvl := m.LevelFn(m.selectedIDLocked(vis))
			if lvl != nil && len(lvl.Steps) > 0 && lvl.Disabled == nil {
				curIdx := slices.IndexFunc(lvl.Steps, func(s PickerLevelStep) bool {
					return strings.EqualFold(s.ID, lvl.Value)
				})
				if curIdx < 0 {
					curIdx = 0
				}
				delta := 1
				if stepLeft {
					delta = -1
				}
				nextID := lvl.Steps[(curIdx+delta+len(lvl.Steps))%len(lvl.Steps)].ID
				cb := m.OnLevel
				return false, func() { cb(nextID) }
			}
			return false, nil
		}
	}

	switch {
	case k.Is("escape"), k.Is("ctrl+c"):
		return true, nil
	case len(m.Tabs) > 1 && (k.Is("tab") || k.Is("shift+tab")):
		cur := slices.IndexFunc(m.Tabs, func(tb ui.Tab) bool { return tb.ID == m.ActiveTab })
		if cur < 0 {
			cur = 0
		}
		delta := 1
		if k.Is("shift+tab") {
			delta = -1
		}
		m.ActiveTab = m.Tabs[(cur+delta+len(m.Tabs))%len(m.Tabs)].ID
		m.SelectCurrent()
	case k.Is("up"), k.Is("ctrl+p"):
		m.Sel = max(0, m.Sel-1)
	case k.Is("down"), k.Is("ctrl+n"):
		m.Sel = min(max(0, len(vis)-1), m.Sel+1)
	case k.Is("page_up"):
		m.Sel = max(0, m.Sel-8)
	case k.Is("page_down"):
		m.Sel = min(max(0, len(vis)-1), m.Sel+8)
	case k.Is("enter"):
		if !m.Loading && m.Sel >= 0 && m.Sel < len(vis) {
			chosen := m.Items[vis[m.Sel]]
			return true, chosen.OnPick
		}
	default:
		if m.HideQuery {
			return false, nil
		}
		prev := m.FilterBuf.String()
		if edited, _ := applySingleLineKeyEdit(&m.FilterBuf, k, m.LastNativeEdit); edited && m.FilterBuf.String() != prev {
			m.Sel = 0
		}
	}
	return false, nil
}

// buildPickerNodeLocked renders Tern's native `ui.Picker` directly at the `Layer`
// root (never wrapped inside `ui.Overlay`), returning focus to the main composer
// editor immediately when closed or confirmed.
func (a *App) buildPickerNodeLocked(m *PickerMenu) tern.Element {
	vis := m.VisibleIndices()
	if len(vis) == 0 {
		m.Sel = 0
	} else {
		m.Sel = max(0, min(m.Sel, len(vis)-1))
	}

	hasPreview := false
	for _, it := range m.Items {
		if it.Preview != "" {
			hasPreview = true
			break
		}
	}

	pickerSize := m.Size
	if pickerSize == "" {
		pickerSize = ui.SizeMD
		if hasPreview {
			pickerSize = ui.SizeLG
		}
	}
	showRowDetail := m.Layout == ui.LayoutCards || !hasPreview

	query := m.FilterBuf.String()
	trimmedQuery := strings.TrimSpace(query)
	cur16 := m.FilterBuf.CursorUTF16()
	var queryPtr *string
	var cursorPtr *int
	if !m.HideQuery {
		queryPtr = &query
		cursorPtr = &cur16
	}

	state := ui.StateReady
	switch {
	case m.Loading:
		state = ui.StateLoading
	case m.Error != "":
		state = ui.StateError
	}

	catalogItems := make([]ui.PickerItem, 0, len(m.Items))
	var currentIDs []string
	for _, ch := range m.Items {
		chips := slices.Clone(ch.BadgeChips)
		for _, b := range ch.Badges {
			if strings.TrimSpace(b) != "" {
				chips = append(chips, ui.Chip{Text: b})
			}
		}
		var detailRich ui.Rich
		if showRowDetail && ch.Detail != "" {
			detailRich = ui.Spans(ui.Span{T: ch.Detail, S: "muted"})
		}
		var hits [][2]int
		if trimmedQuery != "" {
			hits = computeUTF16MatchRanges(ch.Label, trimmedQuery)
		}
		catalogItems = append(catalogItems, ui.PickerItem{
			ID:     ch.ID,
			Label:  ui.T(ch.Label),
			Detail: detailRich,
			Icon:   ch.Icon,
			Mark:   ch.Mark,
			Dot:    ch.Dot,
			Mono:   ch.Mono,
			Facts:  ch.Facts,
			Badges: chips,
			Chips:  ch.Chips,
			Tone:   ch.Tone,
			Title:  ch.Title,
			Hits:   hits,
		})
		if ch.Current {
			currentIDs = append(currentIDs, ch.ID)
		}
	}

	order := make([]ui.OrderEntry, 0, len(vis)+4)
	hitsMap := make(map[string][][2]int)
	if trimmedQuery == "" {
		for i := 0; i < len(vis); {
			ch := m.Items[vis[i]]
			if ch.Group != "" {
				j := i + 1
				for j < len(vis) && m.Items[vis[j]].Group == ch.Group {
					j++
				}
				cnt := j - i
				order = append(order, ui.OrderEntry{
					Group: ch.Group,
					Label: ui.T(firstNonEmptyStr(ch.GroupLabel, ch.Group)),
					Count: &cnt,
				})
				for k := i; k < j; k++ {
					order = append(order, ui.OrderEntry{ID: m.Items[vis[k]].ID})
				}
				i = j
				continue
			}
			order = append(order, ui.OrderEntry{ID: ch.ID})
			i++
		}
	} else {
		for _, idx := range vis {
			ch := m.Items[idx]
			order = append(order, ui.OrderEntry{ID: ch.ID})
			if h := computeUTF16MatchRanges(ch.Label, trimmedQuery); len(h) > 0 {
				hitsMap[ch.ID] = h
			}
		}
	}
	if len(hitsMap) == 0 {
		hitsMap = nil
	}

	selectedID := ""
	var previewNodes []tern.Element
	previewSide := ui.PaneNone
	if len(vis) > 0 {
		selItem := m.Items[vis[m.Sel]]
		selectedID = selItem.ID
		if !m.Loading && m.Error == "" && hasPreview && selItem.Preview != "" {
			previewSide = ui.PaneSide
			previewNodes = ui.Nodes(ui.Md{
				Common: ui.Common{
					Key:     "preview_md",
					Actions: &ui.Actions{Menu: []ui.MenuEntry{ui.MenuAct("copy")}},
				},
				Cwd:  a.cwd,
				Text: selItem.Preview,
			})
		}
	}

	closeAndFocusEditor := func(cb func()) {
		a.requestRedraw()
		a.focusComposer()
		if cb != nil {
			go cb()
		}
	}

	activateByID := func(itemID string) {
		var cb func()
		closed := false
		a.mu.Lock()
		if a.picker == m && !m.Loading {
			for _, it := range m.Items {
				if it.ID == itemID {
					cb = it.OnPick
					a.picker = nil
					a.forceFocus = true
					closed = true
					break
				}
			}
		}
		a.mu.Unlock()
		if closed {
			closeAndFocusEditor(cb)
		}
	}

	totalCount := m.tabItemCount()
	headIcon := normalizeKnownIcon(m.Icon, ui.IconSearch)
	noun := firstNonEmptyStr(m.Noun, "options")
	emptyMsg := firstNonEmptyStr(m.EmptyText, "No "+noun+" found")
	var titleRich, subRich ui.Rich
	if m.Title != "" {
		titleRich = ui.T(m.Title)
	}
	if m.Subtitle != "" {
		subRich = ui.T(m.Subtitle)
	}

	pk := ui.Picker{
		PickerCommon: ui.PickerCommon{
			Key:  "picker",
			Role: "tagy.picker",
			OnFocus: func(ev *tern.Focus) {
				a.mu.Lock()
				sf := a.surface
				a.mu.Unlock()
				if sf != nil && !sf.Closed() {
					_ = sf.Focus(ev.ID)
				}
			},
			OnEdit: func(ev *tern.Edit) {
				if m.HideQuery {
					return
				}
				a.mu.Lock()
				if a.picker == m {
					prev := m.FilterBuf.String()
					if m.FilterBuf.ApplyNativeEdit(ev.From, ev.To, ev.Text, ev.Cursor, ev.Len) {
						if ev.From != ev.To || ev.Text != "" {
							m.LastNativeEdit = time.Now()
						}
						if m.FilterBuf.String() != prev {
							m.Sel = 0
						}
					}
				}
				a.mu.Unlock()
				a.requestRedraw()
			},
			OnUndo: func(*tern.Undo) {
				if m.HideQuery {
					return
				}
				a.mu.Lock()
				if a.picker == m {
					m.FilterBuf.Undo()
					m.Sel = 0
				}
				a.mu.Unlock()
				a.requestRedraw()
			},
			OnSelect: func(ev *tern.Select) {
				a.mu.Lock()
				if a.picker == m {
					for vi, idx := range m.VisibleIndices() {
						if m.Items[idx].ID == ev.Item {
							m.Sel = vi
							break
						}
					}
				}
				a.mu.Unlock()
				a.requestRedraw()
			},
			OnActivate: func(ev *tern.Activate) {
				a.mu.Lock()
				var targetID string
				if a.picker == m && !m.Loading {
					targetID = ev.Item
					if targetID == "" {
						targetID = m.selectedIDLocked(m.VisibleIndices())
					}
				}
				a.mu.Unlock()
				if targetID != "" {
					activateByID(targetID)
				}
			},
			OnAction: map[string]func(*tern.Action){
				"select": func(*tern.Action) {
					a.mu.Lock()
					var targetID string
					if a.picker == m && !m.Loading {
						targetID = m.selectedIDLocked(m.VisibleIndices())
					}
					a.mu.Unlock()
					if targetID != "" {
						activateByID(targetID)
					}
				},
				"tab": func(ev *tern.Action) {
					tabID, _ := ev.Value.(string)
					if tabID == "" {
						return
					}
					a.mu.Lock()
					if a.picker == m && m.ActiveTab != tabID {
						m.ActiveTab = tabID
						m.SelectCurrent()
					}
					a.mu.Unlock()
					a.requestRedraw()
				},
				"level": func(ev *tern.Action) {
					val, _ := ev.Value.(string)
					if val != "" && m.OnLevel != nil {
						cb := m.OnLevel
						go cb(val)
					}
				},
				"close": func(*tern.Action) {
					closed := false
					a.mu.Lock()
					if a.picker == m {
						a.picker = nil
						a.forceFocus = true
						closed = true
					}
					a.mu.Unlock()
					if closed {
						closeAndFocusEditor(nil)
					}
				},
				"clear": func(*tern.Action) {
					a.mu.Lock()
					if a.picker == m {
						m.FilterBuf.Reset()
						m.Sel = 0
					}
					a.mu.Unlock()
					a.requestRedraw()
				},
			},
		},
		Size:        pickerSize,
		Layout:      m.Layout,
		Preview:     previewSide,
		Title:       titleRich,
		Subtitle:    subRich,
		Icon:        headIcon,
		Query:       queryPtr,
		Cursor:      cursorPtr,
		Placeholder: firstNonEmptyStr(m.Placeholder, "Search…"),
		Noun:        noun,
		Focus:       ui.FocusList,
		State:       state,
		Message:     ui.T(m.Error),
		Empty:       ui.T(emptyMsg),
		Total:       &totalCount,
		Items:       catalogItems,
		Order:       order,
		Selected:    selectedID,
		Current:     currentIDs,
		Hits:        hitsMap,
		Columns:     m.Columns,
		Tabs:        m.Tabs,
		Tab:         m.ActiveTab,
		Actions: []ui.PickerAction{
			{ID: "select", Label: firstNonEmptyStr(m.PrimaryLabel, "Select"), Keys: []string{"enter"}, Primary: true, Disabled: m.Loading || len(vis) == 0},
			{ID: "close", Label: "Close", Keys: []string{"esc"}, End: true},
		},
		Children: previewNodes,
	}

	node := pk.Node()
	if node.Props == nil {
		node.Props = make(map[string]any)
	}
	if m.Anchor != "" {
		node.Props["anchor"] = m.Anchor
	}
	if m.Density != "" {
		node.Props["density"] = m.Density
	}
	if m.Search != "" {
		node.Props["search"] = m.Search
	}
	if m.LevelFn != nil && !m.Loading && m.Error == "" {
		if lvl := m.LevelFn(selectedID); lvl != nil {
			node.Props["level"] = lvl.toProp()
		}
	}
	return node
}

func computeUTF16MatchRanges(label, query string) [][2]int {
	if label == "" || query == "" {
		return nil
	}
	_, ranges, ok := fuzzyMatchUTF16(label, query)
	if !ok {
		return nil
	}
	return ranges
}

func fuzzyMatchUTF16(text, query string) (int, [][2]int, bool) {
	tRunes := []rune(text)
	qRunes := []rune(strings.TrimSpace(query))
	if len(qRunes) == 0 || len(tRunes) == 0 || len(qRunes) > len(tRunes) {
		return 0, nil, false
	}

	lowerT := make([]rune, len(tRunes))
	utf16Off := make([]int, len(tRunes)+1)
	for i, r := range tRunes {
		lowerT[i] = unicode.ToLower(r)
		utf16Off[i+1] = utf16Off[i] + utf16.RuneLen(r)
	}
	lowerQ := make([]rune, len(qRunes))
	for i, r := range qRunes {
		lowerQ[i] = unicode.ToLower(r)
	}

	// Prefer contiguous substring matches first so highlights remain cohesive.
	if pos := indexRunes(lowerT, lowerQ); pos >= 0 {
		score := 120 + len(lowerQ)*10 - pos
		if pos == 0 {
			score += 35
		} else if isMatchBoundary(tRunes[pos-1], tRunes[pos]) {
			score += 20
		}
		if len(lowerQ) == len(lowerT) {
			score += 25
		}
		return score, [][2]int{{utf16Off[pos], utf16Off[pos+len(lowerQ)]}}, true
	}

	// Fall back to ordered subsequence scoring (e.g. "g4n" -> "Gemini 4 Neon").
	var ranges [][2]int
	score := 0
	qi := 0
	prev := -2
	for ti, r := range lowerT {
		if r != lowerQ[qi] {
			continue
		}
		score += 8
		if ti == 0 {
			score += 18
		} else if isMatchBoundary(tRunes[ti-1], tRunes[ti]) {
			score += 14
		}
		if ti == prev+1 {
			score += 12
		} else if prev >= 0 {
			score -= min(6, ti-prev-1)
		}
		start16, end16 := utf16Off[ti], utf16Off[ti+1]
		if len(ranges) > 0 && ranges[len(ranges)-1][1] == start16 {
			ranges[len(ranges)-1][1] = end16
		} else {
			ranges = append(ranges, [2]int{start16, end16})
		}
		prev = ti
		qi++
		if qi == len(lowerQ) {
			score -= (len(tRunes) - len(qRunes)) / 4
			return score, ranges, true
		}
	}
	return 0, nil, false
}

func indexRunes(haystack, needle []rune) int {
	n := len(needle)
	if n == 0 || n > len(haystack) {
		return -1
	}
	for i := 0; i <= len(haystack)-n; i++ {
		if slices.Equal(haystack[i:i+n], needle) {
			return i
		}
	}
	return -1
}

func isMatchBoundary(prev, cur rune) bool {
	if unicode.IsUpper(cur) && unicode.IsLower(prev) {
		return true
	}
	switch prev {
	case ' ', '-', '_', '/', '.', ':', '(', '[', '·':
		return true
	}
	return false
}

func normalizeKnownIcon(ic, fallback ui.IconName) ui.IconName {
	switch ic {
	case "":
		return fallback
	case "model":
		return ui.IconSparkle
	default:
		return ic
	}
}
