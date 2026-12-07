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
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/henomis/cicoria/internal/ipc"
)

// DSH runs dsh-tui, the terminal UI of DeepSeek Harness. It reports its
// status as OSC 7501 on its own terminal, which cicoria turns into events.
type DSH struct {
	argv []string
	// last is the state last reported by each session. MapEvent runs on the
	// update loop, so it needs no lock.
	last map[string]string
}

// NewDSH returns the dsh-tui adapter. argv is the command line to start it
// with; nil means plain "dsh-tui". It must not end with "--": what follows
// is read as the prompt.
func NewDSH(argv []string) *DSH {
	if len(argv) == 0 {
		argv = []string{"dsh-tui"}
	}
	return &DSH{argv: argv, last: map[string]string{}}
}

// Name implements Adapter.
func (d *DSH) Name() string { return "dsh-tui" }

// ReportsStatus implements Adapter.
func (d *DSH) ReportsStatus() bool { return true }

// ReportsReady implements Adapter.
func (d *DSH) ReportsReady() bool { return false }

// ReportsAnswer implements Adapter.
func (d *DSH) ReportsAnswer() bool { return false }

// Mention implements Adapter.
func (d *DSH) Mention(path string) string { return "@" + path + " " }

// EventProgramStatus names the event that carries the body of an OSC 7501
// report, which is not a hook: the terminal of the session has it.
const EventProgramStatus = "program-status"

// StatusEvent returns the event for an OSC 7501 report made by a session.
func StatusEvent(session, body string) ipc.Event {
	b, _ := json.Marshal(body)
	return ipc.Event{Session: session, Name: EventProgramStatus, Payload: b}
}

// dshPatch writes the patch that mounts what cicoria gives the session into
// dsh-tui, and returns where. JSON is YAML, so json.Marshal makes it safe.
// shortcut: per-session patch files are never removed; delete them with the
// session if the cache grows.
func dshPatch(o LaunchOpts) (string, bool) {
	var rows []map[string]any
	if command, args, ok := mcpServer(o); ok {
		rows = append(rows, map[string]any{
			"id": "cicoria-mcp", "name": "@deepseek-ai/dsh-mcp-client",
			"config": map[string]any{"serverName": mcpName, "transport": "stdio", "command": command, "args": args},
		})
	}
	if len(rows) == 0 {
		return "", false
	}
	b, _ := json.Marshal([]any{map[string]any{"insert": rows}})
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", false
	}
	dir := filepath.Join(cache, "cicoria", "dsh")
	path := filepath.Join(dir, o.SessionID+".yml")
	if os.MkdirAll(dir, 0o700) != nil || os.WriteFile(path, b, 0o600) != nil {
		return "", false
	}
	return path, true
}

// Command implements Adapter.
func (d *DSH) Command(o LaunchOpts) *exec.Cmd {
	delete(d.last, o.SessionID)
	argv := append([]string{}, d.argv...)
	// A launcher option: it has to come before anything dsh-tui reads.
	if patch, ok := dshPatch(o); ok {
		argv = append(argv, "--patch", patch)
	}
	cmd := baseCommand(o, argv)
	cmd.Env = append(cmd.Env, "DSH_TUI_PROGRAM_STATUS=1")
	return cmd
}

// MapEvent implements Adapter.
func (d *DSH) MapEvent(ev ipc.Event) (Update, bool) {
	var body string
	if ev.Name != EventProgramStatus || json.Unmarshal(ev.Payload, &body) != nil {
		return Update{}, false
	}
	fields := map[string]string{}
	for part := range strings.SplitSeq(body, ":") {
		if k, v, ok := strings.Cut(part, "="); ok {
			fields[k] = v
		}
	}
	state := fields["state"]
	prev := d.last[ev.Session]
	busy := prev == "working" || prev == "blocked"
	var u Update
	switch state {
	case "working":
		u = Update{Status: Working, HasStatus: true, TurnStarted: !busy}
	case "blocked":
		// msg is base64 of the text the user is asked.
		q, _ := base64.StdEncoding.DecodeString(fields["msg"])
		u = Update{Status: NeedsInput, HasStatus: true, Question: string(q)}
	case "done":
		u = Update{Status: Idle, HasStatus: true, TurnEnded: true}
	case "error":
		u = Update{Status: Idle, HasStatus: true, Failed: true}
	case "idle":
		u = Update{Status: Idle, HasStatus: true, Interrupted: busy}
	default:
		return Update{}, false
	}
	d.last[ev.Session] = state
	return u, true
}
