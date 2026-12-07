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
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/henomis/cicoria/internal/ipc"
)

func TestDSHMapEvent(t *testing.T) {
	ask := base64.StdEncoding.EncodeToString([]byte("Run rm a?"))
	// No session files: a done turn reports no tokens.
	t.Setenv("DSH_HOME", t.TempDir())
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
	t.Setenv("DSH_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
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

func TestDSHHooks(t *testing.T) {
	d := NewDSH(nil)
	tests := []struct {
		payload string
		want    Update
		ok      bool
	}{
		// The bridge names the conversation and nothing else of a start.
		{`{"hook_event_name":"SessionStart","session_id":"c1"}`, Update{Conversation: "c1"}, true},
		{`{"hook_event_name":"PreToolUse","session_id":"c1","tool_name":"bash","tool_input":{"command":"ls"}}`, Update{Conversation: "c1", Tool: Tool{Name: "bash", Detail: "ls"}}, true},
		{`{"hook_event_name":"PostToolUse","session_id":"c1","cwd":"/p","tool_name":"write","tool_input":{"file_path":"a/b.go"}}`, Update{Conversation: "c1", File: "/p/a/b.go"}, true},
		{`{"hook_event_name":"PostToolUse","session_id":"c1","cwd":"/p","tool_name":"edit","tool_input":{"file_path":"/q/c.go"}}`, Update{Conversation: "c1", File: "/q/c.go"}, true},
		{`{"hook_event_name":"PostToolUse","session_id":"c1","cwd":"/p","tool_name":"read","tool_input":{"file_path":"a.go"}}`, Update{Conversation: "c1"}, true},
		// Stop and the rest never touch status or turns.
		{`{"hook_event_name":"Stop","session_id":"c1"}`, Update{Conversation: "c1"}, true},
		{`{"hook_event_name":"Stop"}`, Update{}, false},
		{`garbage`, Update{}, false},
	}
	for _, tt := range tests {
		got, ok := d.MapEvent(ipc.Event{Payload: json.RawMessage(tt.payload)})
		if got != tt.want || ok != tt.ok {
			t.Errorf("MapEvent(%s) = %+v, %v; want %+v, %v", tt.payload, got, ok, tt.want, tt.ok)
		}
	}
}

func TestDSHBridgeAndResume(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DSH_HOME", home)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	o := LaunchOpts{SessionID: "abc", Dir: "/p", Self: "/bin/cicoria", Socket: "/s", Resume: "conv"}
	d := NewDSH(nil)

	// Neither the bridge nor the conversation is there: nothing is added.
	if args := d.Command(o).Args; !slices.Equal(args, []string{"dsh-tui"}) {
		t.Errorf("args = %v", args)
	}

	pkg := filepath.Join(home, "profiles", "dsh-tui", "node_modules", "@deepseek-ai", "dsh-hooks-claude-code")
	for _, path := range []string{pkg, filepath.Join(home, "sessions", "-p-", "conv")} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(pkg, "package.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := d.Command(o).Args
	if len(args) != 5 || args[1] != "--patch" || args[3] != "--resume" || args[4] != "conv" {
		t.Fatalf("args = %v", args)
	}
	b, err := os.ReadFile(args[2])
	if err != nil {
		t.Fatal(err)
	}
	var patch []struct {
		Insert []struct {
			ID     string
			Config struct{ ConfigPath string }
		}
	}
	if err := json.Unmarshal(b, &patch); err != nil || len(patch) != 1 || len(patch[0].Insert) != 1 || patch[0].Insert[0].ID != "cicoria-hooks" {
		t.Fatalf("patch = %s, %v", b, err)
	}
	hooks, err := os.ReadFile(patch[0].Insert[0].Config.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Hooks map[string][]struct{ Hooks []struct{ Command string } }
	}
	if err := json.Unmarshal(hooks, &settings); err != nil || settings.Hooks["Stop"][0].Hooks[0].Command != `"$CICORIA_BIN" hook` {
		t.Errorf("hooks = %s, %v", hooks, err)
	}

	// A conversation dsh-tui does not have is not resumed.
	o.Resume = "gone"
	if args := d.Command(o).Args; slices.Contains(args, "--resume") {
		t.Errorf("args = %v", args)
	}
}
