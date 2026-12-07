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
	"time"

	"github.com/henomis/cicoria/internal/ipc"
)

// DSH runs dsh-tui, the terminal UI of DeepSeek Harness. It reports its
// status as OSC 7501 on its own terminal, which cicoria turns into events.
type DSH struct {
	argv []string
	// last is the state last reported by each session. MapEvent runs on the
	// update loop, so it needs no lock.
	last map[string]string
	// conv is the dsh-tui conversation of each session, when known: from
	// resume or from the hooks bridge.
	conv map[string]string
}

// NewDSH returns the dsh-tui adapter. argv is the command line to start it
// with; nil means plain "dsh-tui". It must not end with "--": what follows
// is read as the prompt.
func NewDSH(argv []string) *DSH {
	if len(argv) == 0 {
		argv = []string{"dsh-tui"}
	}
	return &DSH{argv: argv, last: map[string]string{}, conv: map[string]string{}}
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

// dshHome is where DSH keeps its profiles and sessions.
func dshHome() string {
	if h := os.Getenv("DSH_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dsh")
}

// dshHooksPackage is the bridge that runs Claude Code hooks in dsh-tui. It is
// experimental and installed by the user, in the dsh-tui profile.
const dshHooksPackage = "@deepseek-ai/dsh-hooks-claude-code"

// dshHooksInstalled reports whether the bridge is in the dsh-tui profile.
func dshHooksInstalled() bool {
	_, err := os.Stat(filepath.Join(dshHome(), "profiles", "dsh-tui", "node_modules", dshHooksPackage, "package.json"))
	return err == nil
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
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", false
	}
	dir := filepath.Join(cache, "cicoria", "dsh")
	// Without the bridge, status still comes from OSC 7501.
	if o.Self != "" && o.Socket != "" && dshHooksInstalled() {
		// The command is the same for every session: it finds cicoria and the
		// session through the environment.
		hooks := filepath.Join(dir, "hooks.json")
		if os.MkdirAll(dir, 0o700) == nil && os.WriteFile(hooks, []byte(hookSettings(`"$`+ipc.EnvSelf+`" hook`)), 0o600) == nil {
			rows = append(rows, map[string]any{"id": "cicoria-hooks", "name": dshHooksPackage, "config": map[string]any{"configPath": hooks}})
		}
	}
	if len(rows) == 0 {
		return "", false
	}
	b, _ := json.Marshal([]any{map[string]any{"insert": rows}})
	path := filepath.Join(dir, o.SessionID+".yml")
	if os.MkdirAll(dir, 0o700) != nil || os.WriteFile(path, b, 0o600) != nil {
		return "", false
	}
	return path, true
}

// Command implements Adapter.
func (d *DSH) Command(o LaunchOpts) *exec.Cmd {
	delete(d.last, o.SessionID)
	delete(d.conv, o.SessionID)
	argv := append([]string{}, d.argv...)
	// A launcher option: it has to come before anything dsh-tui reads.
	if patch, ok := dshPatch(o); ok {
		argv = append(argv, "--patch", patch)
	}
	// A conversation is continued when dsh-tui still has it.
	if o.Resume != "" {
		if found, _ := filepath.Glob(filepath.Join(dshHome(), "sessions", "*", o.Resume)); len(found) > 0 {
			argv = append(argv, "--resume", o.Resume)
			d.conv[o.SessionID] = o.Resume
		}
	}
	cmd := baseCommand(o, argv)
	cmd.Env = append(cmd.Env, "DSH_TUI_PROGRAM_STATUS=1")
	return cmd
}

// MapEvent implements Adapter.
func (d *DSH) MapEvent(ev ipc.Event) (Update, bool) {
	if ev.Name == "" {
		u, ok := mapDSHHook(ev)
		if ok {
			d.conv[ev.Session] = u.Conversation
		}
		return u, ok
	}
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
		if t := dshTokens(dshSessionFile(d.conv[ev.Session])); t != nil {
			u.Limits = &Limits{Service: "DeepSeek", Tokens: t}
		}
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

// mapDSHHook reads a hook of the bridge. Status and turns come from OSC 7501
// alone: the bridge has no hook for a question to the user or a failed turn.
func mapDSHHook(ev ipc.Event) (Update, bool) {
	var h codexHook
	if json.Unmarshal(ev.Payload, &h) != nil || h.SessionID == "" {
		return Update{}, false
	}
	u := Update{Conversation: h.SessionID}
	switch h.Event {
	case "PreToolUse":
		u.Tool = toolOf(h.ToolName, h.ToolInput)
	case "PostToolUse":
		if h.ToolName == "edit" || h.ToolName == "write" {
			var in struct {
				FilePath string `json:"file_path"`
			}
			_ = json.Unmarshal(h.ToolInput, &in)
			if in.FilePath != "" && !filepath.IsAbs(in.FilePath) {
				in.FilePath = filepath.Join(h.Cwd, in.FilePath)
			}
			u.File = in.FilePath
		}
	}
	return u, true
}

// dshSessionFile is where dsh-tui keeps a conversation; with no id, the
// conversation written last. Empty if there is none.
// shortcut: without the id, two dsh-tui sessions at once can show each
// other's tokens; get the id from OSC 7501 if dsh-tui ever reports it.
func dshSessionFile(conv string) string {
	if conv == "" {
		conv = "*"
	}
	found, _ := filepath.Glob(filepath.Join(dshHome(), "sessions", "*", conv, "session.v4.jsonl.zstd"))
	var newest string
	var at time.Time
	for _, f := range found {
		if fi, err := os.Stat(f); err == nil && fi.ModTime().After(at) {
			newest, at = f, fi.ModTime()
		}
	}
	return newest
}

// dshTokensScript sums the usage of the replies in a session file. Node
// reads zstd and is there wherever dsh-tui is.
const dshTokensScript = `const d = require("zlib").zstdDecompressSync(require("fs").readFileSync(process.argv[1])).toString();
const t = {Input: 0, Output: 0, CacheRead: 0};
for (const l of d.split("\n")) {
  if (!l.includes('"usage"')) continue;
  try {
    const e = JSON.parse(l), u = e.data && e.data.usage;
    if (e.type !== "assistant/message" || !u) continue;
    t.Input += u.inputTokens || 0; t.Output += u.outputTokens || 0; t.CacheRead += u.cacheReadTokens || 0;
  } catch {}
}
console.log(JSON.stringify(t));`

// dshTokens returns the tokens spent in a session file, nil if it cannot
// be read.
// shortcut: runs node on the update loop and decompresses the whole file at
// every turn; use a Go zstd reader off the loop if it ever lags.
func dshTokens(path string) *Tokens {
	if path == "" {
		return nil
	}
	out, err := exec.Command("node", "-e", dshTokensScript, path).Output()
	var t Tokens
	if err != nil || json.Unmarshal(out, &t) != nil || t == (Tokens{}) {
		return nil
	}
	return &t
}
