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
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/henomis/cicoria/internal/ipc"
)

// Codex runs OpenAI's Codex CLI. It registers hooks, for the launched
// process only, that report what the agent is doing.
type Codex struct {
	argv []string
}

// NewCodex returns the Codex CLI adapter. argv is the command line to start
// it with; nil means plain "codex".
func NewCodex(argv []string) *Codex {
	if len(argv) == 0 {
		argv = []string{"codex"}
	}
	return &Codex{argv: argv}
}

// Name implements Adapter.
func (c *Codex) Name() string { return "codex" }

// ReportsStatus implements Adapter.
func (c *Codex) ReportsStatus() bool { return true }

// ReportsReady implements Adapter. Codex CLI runs no hook until the first
// message is sent.
func (c *Codex) ReportsReady() bool { return false }

// ReportsAnswer implements Adapter.
func (c *Codex) ReportsAnswer() bool { return true }

// Mention implements Adapter.
func (c *Codex) Mention(path string) string { return "@" + path + " " }

// codexHookEvents are the hooks cicoria listens to.
var codexHookEvents = []string{
	"SessionStart", "UserPromptSubmit", "PreToolUse", "PermissionRequest", "PostToolUse", "Stop", "Interrupt",
}

// codexHooks returns the options that make Codex CLI run cicoria on every
// hook it listens to. The command is the same wherever cicoria is installed,
// as it finds the binary through the environment: Codex CLI asks the user to
// trust a hook once, and again whenever its command changes.
func codexHooks() []string {
	var argv []string
	for _, name := range codexHookEvents {
		// An interrupted turn waits three seconds for its hooks at most.
		argv = append(argv, "-c", "hooks."+name+`=[{hooks=[{type="command",command='"$`+ipc.EnvSelf+`" hook',timeout=3}]}]`)
	}
	return argv
}

// codexMCP returns the configuration value that gives Codex CLI cicoria's
// MCP server. A JSON string is a TOML string too.
func codexMCP(command string, args []string) string {
	quote := func(v string) string { b, _ := json.Marshal(v); return string(b) }
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = quote(a)
	}
	return "mcp_servers." + mcpName + "={command=" + quote(command) + ",args=[" + strings.Join(quoted, ",") + "]}"
}

// Command implements Adapter.
func (c *Codex) Command(o LaunchOpts) *exec.Cmd {
	argv := append([]string{}, c.argv...)
	if o.Self != "" && o.Socket != "" {
		argv = append(argv, codexHooks()...)
	}
	if command, args, ok := mcpServer(o); ok {
		argv = append(argv, "-c", codexMCP(command, args))
	}
	// Codex CLI names its conversations itself, and tells the name through
	// the hooks: one that it told is continued.
	if o.Resume != "" && codexTranscript(o.Resume) != "" {
		argv = append(argv, "resume", o.Resume)
	}
	return baseCommand(o, argv)
}

// codexTranscript returns where Codex CLI keeps the transcript of a
// conversation, or nothing when it has none.
func codexTranscript(conversation string) string {
	root := os.Getenv("CODEX_HOME")
	if root == "" {
		home, _ := os.UserHomeDir()
		root = filepath.Join(home, ".codex")
	}
	// Transcripts are filed by the day they were started on.
	found, _ := filepath.Glob(filepath.Join(root, "sessions", "*", "*", "*", "rollout-*-"+conversation+".jsonl"))
	if len(found) == 0 {
		return ""
	}
	return found[0]
}

// codexHook is the part of a Codex CLI hook payload cicoria reads.
type codexHook struct {
	Event       string `json:"hook_event_name"`
	SessionID   string `json:"session_id"`
	Cwd         string `json:"cwd"`
	ToolName    string `json:"tool_name"`
	LastMessage string `json:"last_assistant_message"`
	Prompt      string `json:"prompt"`
	// TranscriptPath is the rollout file of the conversation, when told.
	TranscriptPath string `json:"transcript_path"`
	// ToolInput is an object for most tools, but not for all of them.
	ToolInput json.RawMessage `json:"tool_input"`
}

// MapEvent implements Adapter.
func (c *Codex) MapEvent(ev ipc.Event) (Update, bool) {
	var h codexHook
	if err := json.Unmarshal(ev.Payload, &h); err != nil {
		return Update{}, false
	}
	u, ok := c.mapHook(h)
	if ok {
		u.Conversation = h.SessionID
	}
	if h.Event == "Stop" {
		// Codex CLI tells its rate limits only in the rollout, after each
		// response: the end of a turn is when they are worth reading.
		path := h.TranscriptPath
		if path == "" && h.SessionID != "" {
			path = codexTranscript(h.SessionID)
		}
		u.Limits = codexLimits(path)
	}
	return u, ok
}

// codexTail is how much of the end of a rollout is read for the limits:
// rollouts grow large, and the limits come after every response.
const codexTail = 256 << 10

// codexLimit is one rate-limit window as Codex CLI writes it.
type codexLimit struct {
	UsedPercent float64 `json:"used_percent"`
	// ResetsAt is in unix seconds; older versions did not write it.
	ResetsAt int64 `json:"resets_at"`
	// WindowMinutes differs by plan: five hours, or thirty days on Free.
	WindowMinutes int64 `json:"window_minutes"`
}

func (l *codexLimit) limit() Limit {
	if l == nil {
		return Limit{}
	}
	out := Limit{Used: l.UsedPercent, Window: time.Duration(l.WindowMinutes) * time.Minute}
	if l.ResetsAt > 0 {
		out.Resets = time.Unix(l.ResetsAt, 0)
	}
	return out
}

// codexLimits returns the last rate limits of a rollout, nil if it has
// none: they are not there for an API key.
func codexLimits(path string) *Limits {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err == nil && fi.Size() > codexTail {
		_, _ = f.Seek(fi.Size()-codexTail, io.SeekStart)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	lines := bytes.Split(b, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		// A cheap test first: most lines are not token counts.
		if !bytes.Contains(lines[i], []byte(`"rate_limits"`)) {
			continue
		}
		var e struct {
			Payload struct {
				Type   string `json:"type"`
				Limits *struct {
					Primary   *codexLimit `json:"primary"`
					Secondary *codexLimit `json:"secondary"`
					Plan      string      `json:"plan_type"`
				} `json:"rate_limits"`
			} `json:"payload"`
		}
		if json.Unmarshal(lines[i], &e) != nil || e.Payload.Type != "token_count" || e.Payload.Limits == nil {
			continue
		}
		l := e.Payload.Limits
		plan := l.Plan
		if plan != "" {
			plan = strings.ToUpper(plan[:1]) + plan[1:]
		}
		// Codex CLI runs on a ChatGPT plan.
		return &Limits{Session: l.Primary.limit(), Week: l.Secondary.limit(), Plan: plan, Service: "ChatGPT"}
	}
	return nil
}

func (c *Codex) mapHook(h codexHook) (Update, bool) {
	switch h.Event {
	case "SessionStart":
		// It runs when the first message is sent, so the agent is at work
		// already.
		return Update{Status: Working, HasStatus: true}, true
	case "UserPromptSubmit":
		return Update{Status: Working, HasStatus: true, TurnStarted: true, Text: h.Prompt}, true
	case "PreToolUse":
		return Update{Status: Working, HasStatus: true, Tool: toolOf(h.ToolName, h.ToolInput)}, true
	case "PermissionRequest":
		return Update{Status: NeedsInput, HasStatus: true, Tool: toolOf(h.ToolName, h.ToolInput)}, true
	case "PostToolUse":
		return Update{Status: Working, HasStatus: true, File: h.edited()}, true
	case "Interrupt":
		// The user stopped the turn: there is no answer to follow up on, and
		// what waits in the queue stays there.
		return Update{Status: Idle, HasStatus: true, Interrupted: true}, true
	case "Stop":
		return Update{
			Status:    Idle,
			HasStatus: true,
			TurnEnded: true,
			Answer:    h.LastMessage,
		}, true
	}
	return Update{}, false
}

// edited returns the file a tool changed, if it is the one that writes
// files. A patch names each file it touches; the first stands for all.
func (h codexHook) edited() string {
	if h.ToolName != "apply_patch" {
		return ""
	}
	var input struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(h.ToolInput, &input)
	for line := range strings.SplitSeq(input.Command, "\n") {
		for _, mark := range []string{"*** Add File: ", "*** Update File: "} {
			if path, ok := strings.CutPrefix(line, mark); ok {
				path = strings.TrimSpace(path)
				if !filepath.IsAbs(path) {
					path = filepath.Join(h.Cwd, path)
				}
				return path
			}
		}
	}
	return ""
}
