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

package agent

import (
	"encoding/base64"
	"slices"
	"testing"
)

func TestDSHMapEvent(t *testing.T) {
	ask := base64.StdEncoding.EncodeToString([]byte("Run rm a?"))
	d := NewDSH(nil)
	steps := []struct {
		session, body string
		want          Update
		ok            bool
	}{
		{"a", "state=idle:app=dsh-tui", Update{Status: Idle, HasStatus: true}, true},
		{"a", "state=working:app=dsh-tui", Update{Status: Working, HasStatus: true, TurnStarted: true}, true},
		// The same turn goes on while it works again after a question.
		{"a", "state=blocked:kind=approval:msg=" + ask, Update{Status: NeedsInput, HasStatus: true, Question: "Run rm a?"}, true},
		{"a", "state=working", Update{Status: Working, HasStatus: true}, true},
		// One session's state does not leak into another's.
		{"b", "state=working", Update{Status: Working, HasStatus: true, TurnStarted: true}, true},
		{"a", "state=done:title=eA==", Update{Status: Idle, HasStatus: true, TurnEnded: true}, true},
		{"a", "state=working", Update{Status: Working, HasStatus: true, TurnStarted: true}, true},
		{"a", "state=error", Update{Status: Idle, HasStatus: true, Failed: true}, true},
		{"a", "state=working", Update{Status: Working, HasStatus: true, TurnStarted: true}, true},
		{"a", "state=idle", Update{Status: Idle, HasStatus: true, Interrupted: true}, true},
		{"a", "state=idle", Update{Status: Idle, HasStatus: true}, true},
		{"a", "state=clear", Update{}, false},
		{"a", "?", Update{}, false},
	}
	for _, s := range steps {
		got, ok := d.MapEvent(StatusEvent(s.session, s.body))
		if got != s.want || ok != s.ok {
			t.Errorf("MapEvent(%s, %q) = %+v, %v; want %+v, %v", s.session, s.body, got, ok, s.want, s.ok)
		}
	}
}

func TestDSHCommand(t *testing.T) {
	d := NewDSH([]string{"dsh-tui", "--x"})
	o := LaunchOpts{SessionID: "a", Dir: "/p", Socket: "/s", Self: "/bin/cicoria"}
	cmd := d.Command(o)
	if !slices.Equal(cmd.Args, []string{"dsh-tui", "--x"}) {
		t.Errorf("args = %v", cmd.Args)
	}
	if !slices.Contains(cmd.Env, "DSH_TUI_PROGRAM_STATUS=1") || !slices.Contains(cmd.Env, "CICORIA_SESSION=a") {
		t.Errorf("env lacks the status switch or the session")
	}

	// A restarted session starts from rest, so its first report of work is
	// a new turn again.
	d.MapEvent(StatusEvent("a", "state=working"))
	d.Command(o)
	if u, _ := d.MapEvent(StatusEvent("a", "state=working")); !u.TurnStarted {
		t.Error("state survived a restart")
	}
}
