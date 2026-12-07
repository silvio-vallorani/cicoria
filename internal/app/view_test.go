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
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/henomis/cicoria/internal/agent"
	"github.com/henomis/cicoria/internal/ui"
)

// A service's usage box goes when the last session that told its limits
// is closed.
func TestDropLimits(t *testing.T) {
	m := &Model{
		limits:   map[string]*agent.Limits{"Claude": {Service: "Claude"}, "ChatGPT": {Service: "ChatGPT"}},
		limitsBy: map[string]string{"a": "Claude", "b": "Claude", "c": "ChatGPT"},
	}
	m.dropLimits("a")
	m.dropLimits("none")
	if len(m.limits) != 2 {
		t.Fatalf("after one Claude closed: %v", m.limits)
	}
	m.dropLimits("b")
	if _, ok := m.limits["Claude"]; ok || m.limits["ChatGPT"] == nil {
		t.Fatalf("after both Claude closed: %v", m.limits)
	}
}

// Each service gets a usage box at the bottom of the left column, as many
// as leave the files room.
func TestUsageBoxes(t *testing.T) {
	m := &Model{width: 120, height: 30, limits: map[string]*agent.Limits{
		"Claude":  {Service: "Claude"},
		"ChatGPT": {Service: "ChatGPT", Plan: "Plus"},
	}}
	l := m.layout()
	if len(l.usage) != 2 || l.usage[1].y != l.body.h-usageH || l.usage[0].y != l.body.h-2*usageH {
		t.Fatalf("usage = %v, body %v", l.usage, l.body)
	}
	if got := ansi.Strip(m.renderUsage(l.usage[0], m.limits["ChatGPT"], time.Now())[0]); !strings.Contains(got, "Usage · ChatGPT Plus") {
		t.Errorf("title = %q", got)
	}
	// 13 rows of body leave the files 10 after the sessions: room for one
	// box, as the files keep at least 3.
	m.height = 14
	if l := m.layout(); len(l.usage) != 1 || l.usage[0].y != l.body.h-usageH || l.files.h < 3 {
		t.Errorf("on a short window usage = %v", l.usage)
	}
}

// When the file list stopped at the cap, the panel says so below the last
// row, without hiding the row under the cursor.
func TestFilesMore(t *testing.T) {
	m := &Model{trees: map[string]*ui.Tree{}, filesMore: true}
	m.tree().SetFiles([]string{"a.go", "b.go", "c.go"}, nil)
	m.tree().Move(2)

	if got := ansi.Strip(strings.Join(m.renderFiles(rect{w: 30, h: 10}), "\n")); !strings.Contains(got, "… more") || !strings.Contains(got, "c.go") {
		t.Errorf("tall panel:\n%s", got)
	}
	if got := ansi.Strip(strings.Join(m.renderFiles(rect{w: 30, h: 3}), "\n")); !strings.Contains(got, "c.go") {
		t.Errorf("one-row panel hides the cursor row:\n%s", got)
	}
}
