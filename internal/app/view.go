// Copyright 2026 Simone Vellei
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package app

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/henomis/cicoria/internal/agent"
	"github.com/henomis/cicoria/internal/session"
	"github.com/henomis/cicoria/internal/ui"
)

// rect is an area of the screen.
type rect struct{ x, y, w, h int }

func (r rect) contains(x, y int) bool {
	return x >= r.x && x < r.x+r.w && y >= r.y && y < r.y+r.h
}

// layout is where everything goes for the current window size.
type layout struct {
	// left and right say whether the panels on that side are shown; panels
	// whether any are.
	left, right, panels bool
	// body is everything above the status bar.
	body rect
	// sessions, files, changes and queue are the side panels, borders
	// included. queue is empty unless the session on screen has messages
	// waiting.
	sessions, files, changes, log, queue rect
	// meter is the brain fry meter, under the files; empty when hidden.
	// usage are the plans' rate limits, one box per service under it, as
	// many as fit; none until an agent tells.
	meter rect
	usage []rect
	// agentBox is the agent pane with its border; agent is the terminal
	// inside it. Without side panels there is no border and they are equal,
	// unless the pane is split.
	agentBox, agent rect
	// otherBox and other are the same for the second session, when the agent
	// pane is split in two. They are empty when it is not.
	otherBox, other rect
}

// meterH is the height of the brain fry meter, usageH of the usage box.
const (
	meterH = 3
	usageH = 4
)

// splitMin is the height below which the agent pane is not split.
const splitMin = 12

// inside returns the area within the border of a box.
func (r rect) inside() rect {
	return rect{r.x + 1, r.y + 1, r.w - 2, r.h - 2}
}

// divide gives half of the agent pane to the second session, when there is
// one and the room for both.
func (m *Model) divide(l layout) layout {
	if m.splitWith() == nil || l.agentBox.h < splitMin {
		return l
	}
	box := l.agentBox
	upper := rect{box.x, box.y, box.w, (box.h + 1) / 2}
	lower := rect{box.x, box.y + upper.h, box.w, box.h - upper.h}
	l.agentBox, l.otherBox = upper, lower
	if m.below {
		l.agentBox, l.otherBox = lower, upper
	}
	l.agent, l.other = l.agentBox.inside(), l.otherBox.inside()
	return l
}

func (m *Model) layout() layout {
	l := layout{body: rect{0, 0, m.width, max(m.height-1, 1)}}
	l.agentBox, l.agent = l.body, l.body

	left, right := 32, 32
	if m.width < 120 {
		left, right = 26, 26
	}
	if m.hideLeft {
		left = 0
	}
	if m.hideRight {
		right = 0
	}
	if left+right == 0 || m.width < left+right+30 || l.body.h < 8 {
		return m.divide(l)
	}
	l.left, l.right, l.panels = left > 0, right > 0, true

	if l.left {
		sessionsH := max(min(len(m.sessions)+2, l.body.h/2), 3)
		l.sessions = rect{0, 0, left, sessionsH}
		l.files = rect{0, sessionsH, left, l.body.h - sessionsH}
		for range m.limits {
			if l.files.h < usageH+3 {
				break
			}
			l.files.h -= usageH
			l.usage = append(l.usage, rect{0, l.body.h - usageH*(len(l.usage)+1), left, usageH})
		}
		// The first box, by service, goes on top.
		slices.Reverse(l.usage)
		if m.cfg.Health.Meter && l.files.h >= meterH+3 {
			l.files.h -= meterH
			l.meter = rect{0, l.files.y + l.files.h, left, meterH}
		}
	}
	if l.right {
		l.changes = rect{m.width - right, 0, right, l.body.h}
		queueH := 0
		if s := m.current(); s != nil && len(s.Queue) > 0 {
			queueH = max(min(len(s.Queue)+2, l.body.h/3), 3)
			l.changes.h -= queueH
		}
		if m.showsLog() {
			logH := max(min(len(m.log)+2, l.body.h/4), 3)
			l.changes.h -= logH
			l.log = rect{l.changes.x, l.changes.h, right, logH}
		}
		if queueH > 0 {
			l.queue = rect{l.changes.x, l.body.h - queueH, right, queueH}
		}
	}
	l.agentBox = rect{left, 0, m.width - left - right, l.body.h}
	l.agent = l.agentBox.inside()
	return m.divide(l)
}

// windowTitle names the session on screen and its status in the terminal's
// title, after the sessions that wait for input elsewhere, so that a tab in
// the background tells when one needs you.
func (m *Model) windowTitle() string {
	var parts []string
	for i, s := range m.sessions {
		if s.Status == agent.NeedsInput && i != m.active {
			parts = append(parts, "▲ "+s.Name)
		}
	}
	if s := m.current(); s != nil {
		status := s.Status.String()
		if s.Stalled(time.Now()) {
			status += "?"
		}
		parts = append(parts, s.Name, status)
	}
	return strings.Join(append(parts, "cicoria"), " · ")
}

// View implements tea.Model.
func (m *Model) View() tea.View {
	var v tea.View
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.ReportFocus = true
	v.WindowTitle = m.windowTitle()
	if m.width == 0 || m.height == 0 {
		return v
	}

	var rows []string
	switch m.mode {
	case modeView:
		rows = m.renderView()
	case modeHelp:
		rows = m.renderHelp()
	case modeBoard:
		rows = m.renderBoard()
	case modeTimeline:
		rows = m.renderTimeline()
	case modeStats:
		rows = m.renderStats()
	case modeHealth:
		rows = m.renderHealth()
	default:
		l := m.layout()
		if m.hold != nil {
			// The agents are out of sight while the user takes a break.
			rows = m.renderHold()
		} else if m.mode == modePalette && m.paletteFrom == modeView {
			rows = m.renderView()
		} else if m.mode == modePalette && m.paletteFrom == modeBoard {
			rows = m.renderBoard()
		} else if m.mode == modePalette && m.paletteFrom == modeTimeline {
			rows = m.renderTimeline()
		} else if m.mode == modePalette && m.paletteFrom == modeStats {
			rows = m.renderStats()
		} else if m.mode == modePalette && m.paletteFrom == modeHealth {
			rows = m.renderHealth()
		} else {
			rows = m.renderWorkspace(l)
		}
		if m.mode == modeWeb {
			box := m.renderWeb(m.width-2, l.body.h)
			w, h := ansi.StringWidth(box[0]), len(box)
			rows = ui.Overlay(rows, box, (m.width-w)/2, max((l.body.h-h)/2, 0))
		} else if m.mode == modePalette {
			w := min(m.width-4, 72)
			h := min(l.body.h-2, 18)
			box := m.palette.View("", w, h)
			rows = ui.Overlay(rows, box, (m.width-w)/2, max((l.body.h-h)/3, 0))
		} else if s := m.current(); s != nil && s.Term != nil && m.mode == modeWorkspace && m.focus == focusAgent && m.typing() && m.anim == nil && m.hold == nil {
			if x, y, visible := s.Term.Cursor(); visible && s.Status != agent.Exited {
				v.Cursor = tea.NewCursor(l.agent.x+x, l.agent.y+y)
			}
		}
	}

	rows = append(rows[:min(len(rows), m.height-1)], m.renderStatus())
	v.SetContent(strings.Join(rows, "\n"))
	return v
}

// typing reports whether keys go straight to the agent.
func (m *Model) typing() bool {
	return m.confirm == nil && m.prompt == nil && !m.prefix
}

func (m *Model) renderWorkspace(l layout) []string {
	agentRows := m.renderAgent(l)
	if l.other.h > 0 {
		otherRows := m.renderPane(m.splitWith(), l.otherBox, l.other, false)
		if m.below {
			agentRows = append(otherRows, agentRows...)
		} else {
			agentRows = append(agentRows, otherRows...)
		}
	}
	if !l.panels {
		return agentRows
	}
	rows := agentRows
	if l.left {
		left := append(m.renderSessions(l.sessions), m.renderFiles(l.files)...)
		if l.meter.h > 0 {
			left = append(left, m.renderMeter(l.meter)...)
		}
		now := time.Now()
		for i, service := range slices.Sorted(maps.Keys(m.limits))[:len(l.usage)] {
			left = append(left, m.renderUsage(l.usage[i], m.limits[service], now)...)
		}
		rows = ui.JoinColumns(left, rows)
	}
	if l.right {
		right := m.renderChanges(l.changes)
		if l.log.h > 0 {
			right = append(right, m.renderLog(l.log)...)
		}
		if l.queue.h > 0 {
			right = append(right, m.renderQueue(l.queue)...)
		}
		rows = ui.JoinColumns(rows, right)
	}
	return rows
}

func (m *Model) renderAgent(l layout) []string {
	s := m.current()

	var lines []string
	title := ""
	switch {
	case m.anim != nil:
		title = m.anim.title
		p := float64(time.Since(m.anim.start)) / float64(animFor)
		lines = m.anim.scene(min(p, 1), l.agent.w, l.agent.h)
	case s == nil:
		lines = []string{"", ui.Dim.Render(fmt.Sprintf("  no sessions — %s c starts one", m.cfg.Prefix))}
	default:
		return m.renderPane(s, l.agentBox, l.agent, m.focus == focusAgent)
	}

	if l.agent == l.agentBox {
		return ui.Block(lines, l.agent.w, l.agent.h)
	}
	return ui.Box(title, lines, l.agentBox.w, l.agentBox.h, m.focus == focusAgent)
}

// renderPane draws the screen of a session's agent in a pane, under a title
// that says what it is and how it is doing.
func (m *Model) renderPane(s *session.Session, box, inner rect, focused bool) []string {
	if s.Term == nil {
		lines := []string{""}
		if s.Err != nil {
			lines = append(lines, ui.Bad.Render("  could not start: "+s.Err.Error()))
		}
		if inner == box {
			return ui.Block(lines, inner.w, inner.h)
		}
		return ui.Box(s.Name, lines, box.w, box.h, focused)
	}
	lines := strings.Split(s.Term.Render(), "\n")
	if inner == box {
		return ui.Block(lines, inner.w, inner.h)
	}
	status := s.Status.String()
	if s.Stalled(time.Now()) {
		status += "?"
	}
	// Before the directory, which is what a narrow pane cuts off.
	if back := s.Term.Scrolled(); back > 0 {
		status = fmt.Sprintf("%s · %d lines back", status, back)
	}
	head := fmt.Sprintf("%s · %s · %s", s.Name, s.Adapter.Name(), status)
	// The branch that is known is that of the project in the side panels.
	branch := ""
	if s.Dir == m.shown {
		branch = m.branch
	}
	return ui.Box(paneTitle(head, tilde(s.Dir), branch, box.w-6), lines, box.w, box.h, focused)
}

// paneTitle heads the agent pane with the session, its directory and the
// branch that directory is on, in the room there is. The directory gives way
// first, keeping its end, then the branch, and what is left of the directory
// last.
func paneTitle(head, dir, branch string, room int) string {
	if branch == "" {
		return head + " · " + dir
	}
	free := room - ansi.StringWidth(head+" ·  · ")
	if w := ansi.StringWidth(dir); w+ansi.StringWidth(branch) > free {
		// The end of a path says more than its start.
		if keep := max(free-ansi.StringWidth(branch), min(w, minPart)); keep < w {
			dir = "…" + ansi.TruncateLeft(dir, w-keep+1, "")
		}
		branch = middle(branch, max(free-ansi.StringWidth(dir), minPart))
	}
	if ansi.StringWidth(dir)+ansi.StringWidth(branch) > free {
		return head + " · " + branch
	}
	return head + " · " + dir + " · " + branch
}

// minPart is how much of a directory and of a branch's name is shown before
// the other gives way.
const minPart = 12

// middle cuts a text that is wider than width in the middle, so that both
// its start and its end can be read.
func middle(s string, width int) string {
	w := ansi.StringWidth(s)
	if w <= width {
		return s
	}
	tail := (width - 1) / 2
	return ansi.Truncate(s, width-tail, "…") + ansi.TruncateLeft(s, w-tail, "")
}

// badge is the status mark shown next to a session.
func badge(s *session.Session) string {
	switch s.Status {
	case agent.Working:
		if s.Stalled(time.Now()) {
			return ui.Dim.Render("●")
		}
		return ui.Good.Render("●")
	case agent.NeedsInput:
		return ui.Warn.Render("▲")
	case agent.Exited:
		return ui.Bad.Render("✕")
	case agent.Idle:
		if s.Unseen {
			return ui.Good.Render("✓")
		}
		return ui.Dim.Render("○")
	}
	return ui.Dim.Render("◌")
}

// lasting tells for how long a session has been in its status, once that is
// a minute or more.
func lasting(s *session.Session) string { return ago(s.Since) }

// ago tells how long ago a time was, in its largest unit, once that is a
// minute or more.
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case t.IsZero() || d < time.Minute:
		return ""
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 100*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours())/24)
}

func (m *Model) renderSessions(r rect) []string {
	focused := m.focus == focusSessions
	// The list scrolls to keep the cursor in sight, or the session on screen
	// while the panel does not have the keys.
	cursor := m.active
	if focused {
		cursor = m.sessionCursor
	}
	m.sessionTop = ui.Window(cursor, m.sessionTop, r.h-2, len(m.sessions))
	var lines []string
	for i := m.sessionTop; i < len(m.sessions); i++ {
		s := m.sessions[i]
		num := " "
		if i < 9 {
			num = fmt.Sprint(i + 1)
		}
		// The sessions on screen are marked and coloured, to stand out.
		lead, name := " ", s.Name
		if i == m.active || s == m.other() {
			lead, name = ui.Accent.Render("▸"), ui.Accent.Bold(true).Render(name)
		}
		row := fmt.Sprintf("%s%s %s %s", lead, ui.Dim.Render(num), badge(s), name)
		if n := len(s.Queue); n > 0 {
			row += ui.Dim.Render(fmt.Sprintf(" ⋯%d", n))
		}
		if s.Web {
			row += ui.Info.Render(" ↗")
		}
		// How long it has been so and its project go at the right edge, as
		// far as there is room: the time first.
		for _, tail := range []string{strings.TrimSpace(lasting(s) + " " + filepath.Base(s.Dir)), lasting(s)} {
			if tail != "" && ansi.StringWidth(row)+ansi.StringWidth(tail)+1 < r.w-2 {
				row = ui.Fit(row, r.w-2-ansi.StringWidth(tail)) + ui.Dim.Render(tail)
				break
			}
		}
		lines = append(lines, ui.Selected(row, r.w-2, focused && i == m.sessionCursor, true))
	}
	return ui.Box("Sessions", lines, r.w, r.h, focused)
}

// mark renders the letter of a git status in its colour.
func mark(letter string) string {
	switch letter {
	case "M", "R":
		return ui.Warn.Render(letter)
	case "A", "?":
		return ui.Good.Render(letter)
	case "D", "U":
		return ui.Bad.Render(letter)
	}
	return letter
}

func (m *Model) renderFiles(r rect) []string {
	focused := m.focus == focusFiles
	inner, height := r.w-2, r.h-2
	tree := m.tree()
	rows := tree.Rows()
	total, cursor := len(rows), tree.Cursor
	if m.filesMore {
		// Room for the "… more" row, in view when the cursor is on the last row.
		total++
		if cursor == len(rows)-1 && height > 1 {
			cursor++
		}
	}
	tree.Top = ui.Window(cursor, tree.Top, height, total)

	marks := map[string]string{}
	dirty := map[string]bool{}
	for _, c := range m.changes {
		marks[c.Path] = c.Mark()
		for dir := c.Path; strings.Contains(dir, "/"); {
			dir = dir[:strings.LastIndex(dir, "/")]
			dirty[dir] = true
		}
	}
	var touched map[string]bool
	if s := m.current(); s != nil {
		touched = map[string]bool{}
		for p := range s.Touched {
			touched[p] = true
		}
	}

	var lines []string
	for i := tree.Top; i < min(tree.Top+height, len(rows)); i++ {
		row := rows[i]
		name := row.Name
		tail := ""
		switch {
		case row.Dir && row.Open:
			name = "▾ " + name + "/"
		case row.Dir:
			name = "▸ " + name + "/"
		default:
			name = "  " + name
		}
		switch {
		case row.Ignored:
			name = ui.Dim.Render(name)
		case row.Dir:
			name = ui.Info.Render(name)
		}
		if row.Dir && dirty[row.Path] {
			tail = ui.Dim.Render("•")
		} else if mk, ok := marks[row.Path]; ok {
			tail = mark(mk)
		}
		if touched[row.Path] {
			name = ui.Accent.Render(name)
		}

		text := strings.Repeat(" ", row.Depth) + name
		if tail != "" {
			text = ui.Fit(text, inner-2) + " " + tail
		}
		lines = append(lines, ui.Selected(text, inner, i == tree.Cursor, focused))
	}
	if m.filesMore && len(lines) < height {
		lines = append(lines, ui.Dim.Render("  … more"))
	}
	if len(rows) == 0 && !m.loading {
		lines = []string{ui.Dim.Render(" no files")}
	}
	return ui.Box("Files · "+filepath.Base(m.project()), lines, r.w, r.h, focused)
}

func (m *Model) renderChanges(r rect) []string {
	focused := m.focus == focusChanges
	inner, height := r.w-2, r.h-2
	m.changeTop = ui.Window(m.changeCursor, m.changeTop, height, len(m.changes))

	var lines []string
	for i := m.changeTop; i < min(m.changeTop+height, len(m.changes)); i++ {
		c := m.changes[i]
		stat := ""
		if c.Added > 0 {
			stat += ui.Good.Render(fmt.Sprintf(" +%d", c.Added))
		}
		if c.Deleted > 0 {
			stat += ui.Bad.Render(fmt.Sprintf(" -%d", c.Deleted))
		}
		// A file the agent changed since its diff was last opened has a dot
		// between its mark and its name.
		gap := " "
		if s := m.current(); s != nil && m.commit == "" && s.Unread(c.Path) {
			gap = ui.Accent.Render("•")
		}
		// Long paths lose their start, not the file name.
		path := c.Path
		if room := inner - 2 - ansi.StringWidth(stat); ansi.StringWidth(path) > room && room > 1 {
			path = ansi.TruncateLeft(path, ansi.StringWidth(path)-room+1, "…")
		}
		text := mark(c.Mark()) + gap + ui.Fit(path, max(inner-2-ansi.StringWidth(stat), 1)) + stat
		lines = append(lines, ui.Selected(text, inner, i == m.changeCursor, focused))
	}

	title := "Changes"
	switch {
	case m.loading:
		lines = nil
	case !m.repo:
		lines = []string{ui.Dim.Render(" not a git repository")}
	case len(m.changes) == 0:
		lines = []string{ui.Dim.Render(" working tree clean")}
	default:
		title = fmt.Sprintf("Changes (%d)", len(m.changes))
	}
	// How many commits the changes span, when they are counted from where
	// the session started, or the one commit they are narrowed to.
	if s := m.current(); !m.loading && m.repo && s != nil && s.Base != "" && !s.Uncommitted {
		switch {
		case m.commit != "":
			title += " · " + m.shortCommit()
		case m.commits == 1:
			title += " · 1 commit"
		case m.commits > 1:
			title += fmt.Sprintf(" · %d commits", m.commits)
		}
	}
	unread := 0
	for _, c := range m.changes {
		// Narrowed to a commit, a diff marks nothing read: no file is unread.
		if s := m.current(); s != nil && !m.loading && m.commit == "" && s.Unread(c.Path) {
			unread++
		}
	}
	if unread > 0 {
		title += fmt.Sprintf(" · %d unread", unread)
	}
	return ui.Box(title, lines, r.w, r.h, focused)
}

// showsLog reports whether the commits panel is on screen: commits were made
// since the session started.
func (m *Model) showsLog() bool {
	s := m.current()
	return s != nil && s.Base != "" && m.repo && !m.loading && len(m.log) > 0
}

// shortCommit names the commit the changes are narrowed to.
func (m *Model) shortCommit() string {
	for _, c := range m.log {
		if c.Hash == m.commit {
			return c.Short
		}
	}
	return m.commit[:min(len(m.commit), 7)]
}

func (m *Model) renderLog(r rect) []string {
	focused := m.focus == focusCommits
	inner, height := r.w-2, r.h-2
	m.logTop = ui.Window(m.logCursor, m.logTop, height, len(m.log))

	var lines []string
	for i := m.logTop; i < min(m.logTop+height, len(m.log)); i++ {
		c := m.log[i]
		age := ""
		if a := ago(c.When); a != "" {
			age = " " + a
		}
		mark := " "
		if c.Hash == m.commit {
			mark = "▸"
		}
		head := mark + ui.Dim.Render(c.Short) + " "
		room := max(inner-ansi.StringWidth(head)-ansi.StringWidth(age), 1)
		text := head + ui.Fit(c.Subject, room) + ui.Dim.Render(age)
		lines = append(lines, ui.Selected(text, inner, i == m.logCursor, focused))
	}
	return ui.Box(fmt.Sprintf("Commits (%d)", len(m.log)), lines, r.w, r.h, focused)
}

func (m *Model) renderView() []string {
	kind := "file"
	switch {
	case m.view.diff:
		kind = "diff"
	case m.view.rendered:
		kind = "rendered"
	}
	header := fmt.Sprintf(" %s  %s", kind, m.view.path)
	if c := m.view.commit; c != nil {
		header = fmt.Sprintf(" commit  %s %s", c.Short, c.Subject)
	}
	if where := ui.Dim.Render(tilde(m.view.dir)) + " "; ansi.StringWidth(header)+ansi.StringWidth(where) < m.width {
		header = ui.Fit(header, m.width-ansi.StringWidth(where)) + where
	}
	header = ui.Reverse.Render(ansi.Strip(ui.Fit(header, m.width)))
	return append([]string{header}, m.view.pager.View(m.width, m.viewHeight())...)
}

func (m *Model) renderHelp() []string {
	p := m.cfg.Prefix
	lines := []string{
		"",
		ui.Bold.Render("  Everything you type goes to the agent. " + p + " starts a command:"),
		"",
	}
	for _, c := range commands {
		lines = append(lines, fmt.Sprintf("    %s %s %s", ui.Accent.Render(p), ui.Accent.Render(fmt.Sprintf("%-6s", c.key)), c.name))
	}
	lines = append(lines,
		fmt.Sprintf("    %s %s %s", ui.Accent.Render(p), ui.Accent.Render(fmt.Sprintf("%-6s", "1-9")), "Go to session by number"),
		fmt.Sprintf("    %s %s %s", ui.Accent.Render(p), ui.Accent.Render(fmt.Sprintf("%-6s", p)), "Send "+p+" to the agent"),
		"    These work in a full-screen file or diff too. t, /, space and ? open",
		"    over the file; a, r, x, q, , and m leave it on screen and d shows a",
		"    diff in its place, unless they go to another session, close this one",
		"    or quit.",
		"",
		ui.Bold.Render("  New session"),
		"    pick the agent, the directory it works in and a name: tab completes the",
		"    directory, ctrl+w deletes a path component, ctrl+u clears. The side panels",
		"    follow the session on screen.",
		"    Where another session already works, the new one is offered a git worktree",
		"    of its own, <repository>.worktrees/<name>, on no branch until one is made:",
		"    y takes it, n or enter does not. A shell does not count: it is not offered",
		"    one, and is no reason to offer one.",
		"    Closing the session offers to remove it, once its agent has ended.",
		"    Changes not committed, commits on no branch or files you cannot delete",
		"    keep it: once its agent has ended, y removes it anyway when that loses",
		"    changes or commits, and opens a shell there otherwise, to fix it.",
		"",
		ui.Bold.Render("  Timeline"),
		"    "+p+" e shows a bar for each session, what its agent did over time; under",
		"    it what needs you now, then what you did, newest first, and what came of",
		"    it. j/k move, a the next session that waits, d the turn of the line,",
		"    enter goes to its session, +/- a shorter or longer time.",
		"",
		ui.Bold.Render("  Health"),
		"    the brain fry meter under the files says how high the risk is now:",
		"    low, raised or high. Each rule raises it: a long stretch without a",
		"    15-minute pause, 4 or more agents at once, many changes of session,",
		"    changed files you have not opened, many hours active in a day. "+p+" y",
		"    shows the rules that fire and the numbers behind them: h/l time · z hold.",
		"    Under it, Usage shows how much of the Claude.ai and ChatGPT (Codex)",
		"    plans' 5-hour and weekly limits is used, and when each resets, one",
		"    box per plan, once Claude Code or Codex CLI tells.",
		"    "+p+" z holds everything for a break of 15 minutes: queues pause, no",
		"    notification, the web cockpit stops, the agents go out of sight, and",
		"    what is in your head is written down on the hold screen. Agents mid-turn",
		"    finish. enter ends it and puts everything back as it was: the queues",
		"    resume and the cockpit starts again, the same sessions shared. "+p+" e",
		"    shows what happened meanwhile.",
		"    A 4th agent at once is warned of before it starts.",
		"    In the changes panel a • after the mark, as M•api.go, marks a file the",
		"    agent changed since you last opened its diff; the diff starts with the",
		"    turn that changed it.",
		"    [health]: meter = true · warn_agents = 4 (0 = never)",
		"",
		ui.Bold.Render("  Workspaces"),
		"    sessions are saved for the directory cicoria was opened on, wherever they",
		"    work, and only come back when it is opened on that directory again.",
		"    "+p+" w opens another saved workspace in place of this one.",
		"",
		ui.Bold.Render("  Scrolling back"),
		"    the mouse wheel and pgup/pgdn scroll through what has left the agent's",
		"    screen; typing goes back to the end. An agent that reads the mouse or",
		"    takes the whole screen, like an editor, scrolls by itself.",
		"",
		ui.Bold.Render("  Two sessions on screen"),
		"    "+p+" - shows another session below the one on screen; again, and",
		"    there is one pane. "+p+" tab or a click moves the keys between the",
		"    panes. Going to a session puts it in the pane that has the keys.",
		"",
		ui.Bold.Render("  Queue"),
		"    messages wait in the queue and go to the agent one by one, each when it",
		"    ends its turn; to an idle agent the first goes at once. Agents that do not",
		"    report their status only get a message when you press enter in the queue.",
		"    queue panel: enter send the next · p pause · e edit · x delete · m add",
		"                 J/K move a message down/up",
		"    "+p+" k queues a message for another session, or asks it: what its",
		"    agent says at the end of that turn comes back to this session with your",
		"    question, and with what you want done with the answer, if you say so.",
		"    Claude Code and Codex CLI can be asked.",
		"",
		ui.Bold.Render("  Board"),
		"    "+p+" 0 shows the backlog, and every session in the column of what it",
		"    needs: needs you, working, to review, settled. A session moves when its",
		"    state does; nothing on the board starts by itself.",
		"    h/l column · j/k card · a next that needs you · q back",
		"    session: enter go · space peek · m queue · d changes · r restart · x close",
		"    backlog: c new card · e edit · x delete · J/K move · enter start",
		"    A card is written in the editor: its title, then the first message its",
		"    agent gets. Started, it asks for the agent, the directory and a name, as",
		"    a new session does, and becomes that session; the board stays. In a git",
		"    repository it is always offered a worktree of its own: enter takes it.",
		"",
		ui.Bold.Render("  Web cockpit"),
		"    "+p+" v starts a web server and shows its link as a QR code, to open on a",
		"    phone. The page shows the shared sessions: their status, last answer,",
		"    screen, changes and queue, and sends or queues messages and answer keys.",
		"    In its box: space share ⇄ stop sharing · x stop the cockpit · esc close.",
		"    Shared sessions are marked ↗. web_address says where it listens.",
		"",
		ui.Bold.Render("  In a side panel"),
		"    j/k move · enter open · tab next panel · esc back to the agent",
		"    the status bar shows the other keys of the panel that has the focus",
		"    sessions: enter go to it · , rename · r restart · x close · c new",
		"    files: h/l close/open folder · d diff · e editor · @ mention to the agent",
		"           o open with the system, as an image or a web page wants",
		"           i show ⇄ hide what git ignores, which is grey",
		"    changes: enter/d diff · v file · e editor · o open · @ mention",
		"             s what is not committed ⇄ everything since the session started",
		"    commits: the ones made since the session started",
		"             enter narrow the changes to the commit ⇄ show them all again",
		"             d the whole commit as one diff · @ mention the commit to the agent",
		"",
		ui.Bold.Render("  In a full-screen file or diff"),
		"    j/k space b g G scroll · / search · n N matches · [ ] hunks",
		"    tab/shift+tab next/previous changed file · d file ⇄ diff · q back",
		"    e editor · o open with the system · @ mention to the agent",
		"    w wrap long lines ⇄ cut them · h l scroll the lines that are cut sideways",
		"    m a Markdown file as a document ⇄ its text · [ ] headings of a document",
		"    v select lines · c write a note on them · x delete it · t send the notes",
		"",
		ui.Bold.Render("  Notes"),
		"    a note is a remark on one or more lines of a file or diff. They wait,",
		"    marked with * in the margin, until you send them: together, as one",
		"    message with the file, the lines and their text, at once or through the",
		"    queue.",
	)
	// The text scrolls when it is longer than the screen.
	height := max(m.height-1, 2)
	m.helpTop = max(min(m.helpTop, len(lines)-(height-2)), 0)
	return ui.Box("Help", lines[m.helpTop:], m.width, height, true)
}

// renderStatus draws the bottom line.
// panelHint names the keys of the side panel that has the focus, or how to
// get help when the agent has it.
func (m *Model) panelHint() string {
	switch m.focus {
	case focusSessions:
		return "enter go · , rename · r restart · x close · c new · esc back"
	case focusFiles:
		return "enter open · d diff · e edit · o open · @ mention · i ignored · esc back"
	case focusChanges:
		return "enter diff · v view · s all ⇄ uncommitted · e edit · @ mention · esc back"
	case focusCommits:
		return "enter narrow · d diff · @ mention · esc back"
	case focusQueue:
		return "enter send · p pause · e edit · x delete · J/K move · m add"
	}
	return m.cfg.Prefix + " ? help"
}

func (m *Model) renderStatus() string {
	switch {
	case m.confirm != nil:
		answers := " [y/N]"
		if m.confirm.yesFirst {
			answers = " [Y/n]"
		}
		return ui.Fit(ui.Warn.Render(" "+m.confirm.question)+answers, m.width)
	case m.prompt != nil:
		// When the text outgrows the line, keep its end, where the typing is.
		text := " " + m.prompt.input.View()
		if over := ansi.StringWidth(text) - m.width; over > 0 {
			text = ansi.TruncateLeft(text, over+1, "…")
		}
		return ui.Fit(text, m.width)
	case m.mode == modeView && m.view.search != nil:
		return ui.Fit(" "+m.view.search.View(), m.width)
	case m.hold != nil:
		text, right := ui.Warn.Render(" on hold"), ui.Dim.Render("enter back to work ")
		return text + strings.Repeat(" ", max(m.width-ansi.StringWidth(text)-ansi.StringWidth(right), 1)) + right
	}

	// A palette over the full-screen view leaves its status on screen.
	under := m.mode
	if under == modePalette {
		under = m.paletteFrom
	}

	var left []string
	if m.web != nil {
		left = append(left, ui.Info.Render("web"))
	}
	if m.prefix {
		left = append(left, ui.Reverse.Render(" "+m.cfg.Prefix+" "))
	}
	if r := m.runningStatus(); r != "" {
		left = append(left, r)
	}
	if m.message != "" {
		left = append(left, m.message)
	}
	for i, s := range m.sessions {
		// The timeline says it under its bars.
		if s.Status == agent.NeedsInput && (i != m.active || under != modeWorkspace) && under != modeTimeline {
			left = append(left, ui.Warn.Render("▲ "+s.Name+" needs input"))
		}
	}

	var right string
	switch under {
	case modeView:
		left = append(left, m.view.pager.Status(m.viewHeight()))
		if s := m.current(); s != nil && len(s.Notes) > 0 {
			left = append(left, ui.Warn.Render(fmt.Sprintf("%d note(s)", len(s.Notes))))
		}
		right = "q back · / search · [ ] hunks · tab file · d diff · v select · c note · t send"
		if m.view.commit != nil {
			right = "q back · / search · [ ] hunks · tab next file · @ mention"
		}
		if m.view.output != nil {
			right = "q back · / search · w wrap · " + m.cfg.Prefix + " ! run again"
		}
		if m.mode == modePalette {
			right = "esc back"
		}
	case modeHelp:
		right = "j/k space b g G scroll · any other key closes"
	case modeWeb:
		right = "j/k move · space share ⇄ stop sharing · x stop · esc back"
	case modeTimeline:
		right = m.timelineHint()
		if m.mode == modePalette {
			right = "esc back"
		}
	case modeStats:
		right = m.statsHint()
		if m.mode == modePalette {
			right = "esc back"
		}
	case modeHealth:
		right = m.healthHint()
		if m.mode == modePalette {
			right = "esc back"
		}
	case modeBoard:
		right = m.boardHint()
		if m.board.peek {
			right = "any key closes"
		}
		if m.mode == modePalette {
			right = "esc back"
		}
	default:
		if s := m.current(); s != nil {
			if s.Status == agent.Exited {
				left = append(left, fmt.Sprintf("%s exited — %s r restarts it, %s x closes it", s.Name, m.cfg.Prefix, m.cfg.Prefix))
			}
			if n := len(s.Queue); n > 0 {
				right = fmt.Sprintf("queue %d%s · ", n, map[bool]string{true: " paused"}[s.Paused])
			}
		}
		right += m.panelHint()
	}

	text := " " + strings.Join(left, ui.Dim.Render(" · "))
	right = ui.Dim.Render(right) + " "
	gap := m.width - ansi.StringWidth(text) - ansi.StringWidth(right)
	if gap < 1 && m.mode == modeHelp {
		// The keys of help stay in sight.
		return ui.Fit(text, m.width-ansi.StringWidth(right)) + right
	}
	if gap < 1 {
		return ui.Fit(text, m.width)
	}
	return text + strings.Repeat(" ", gap) + right
}
