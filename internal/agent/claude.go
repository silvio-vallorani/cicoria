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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/henomis/cicoria/internal/ipc"
)

// Claude runs Claude Code. It registers hooks, for the launched process only,
// that report what the agent is doing.
type Claude struct {
	argv []string
	// plan is the Claude.ai plan of the account, read once.
	plan func() string
}

// NewClaude returns the Claude Code adapter. argv is the command line to
// start it with; nil means plain "claude".
func NewClaude(argv []string) *Claude {
	if len(argv) == 0 {
		argv = []string{"claude"}
	}
	return &Claude{argv: argv, plan: sync.OnceValue(claudePlan)}
}

// Name implements Adapter.
func (c *Claude) Name() string { return "claude" }

// ReportsStatus implements Adapter.
func (c *Claude) ReportsStatus() bool { return true }

// ReportsReady implements Adapter.
func (c *Claude) ReportsReady() bool { return true }

// ReportsAnswer implements Adapter.
func (c *Claude) ReportsAnswer() bool { return true }

// Mention implements Adapter.
func (c *Claude) Mention(path string) string { return "@" + path + " " }

// claudeHookEvents are the hooks cicoria listens to.
var claudeHookEvents = []string{
	"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Notification", "Stop", "StopFailure",
}

// hookSettings returns Claude Code settings that run command on every hook
// cicoria listens to, and as the status line, named "statusline": only the
// status line is told the plan's rate limits.
func hookSettings(command string) string {
	type hook struct {
		Type    string `json:"type"`
		Command string `json:"command"`
	}
	type matcher struct {
		Hooks []hook `json:"hooks"`
	}

	hooks := map[string][]matcher{}
	for _, name := range claudeHookEvents {
		hooks[name] = []matcher{{Hooks: []hook{{Type: "command", Command: command}}}}
	}
	b, _ := json.Marshal(map[string]any{
		"hooks":      hooks,
		"statusLine": hook{Type: "command", Command: command + " statusline"},
	})
	return string(b)
}

// Command implements Adapter.
func (c *Claude) Command(o LaunchOpts) *exec.Cmd {
	argv := append([]string{}, c.argv...)

	// A session that already has a transcript is resumed; otherwise a new one
	// is started under the same ID, so that it can be resumed next time. The
	// conversation Claude Code was last in comes first: /clear starts another
	// one, under an ID of its own.
	resume := ""
	for _, id := range []string{o.Resume, o.SessionID} {
		if _, err := os.Stat(claudeTranscript(o.Dir, id)); id != "" && resume == "" && err == nil {
			resume = id
		}
	}
	if resume != "" {
		argv = append(argv, "--resume", resume)
	} else {
		argv = append(argv, "--session-id", o.SessionID)
	}

	// The option takes several values: given with "=", it takes only this
	// one.
	if command, args, ok := mcpServer(o); ok {
		argv = append(argv, "--mcp-config="+mcpJSON(command, args, nil))
	}
	if o.Self != "" && o.Socket != "" {
		argv = append(argv, "--settings", hookSettings(strconv.Quote(o.Self)+" hook"))
	}
	return baseCommand(o, argv)
}

var nonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// claudeTranscript returns where Claude Code keeps the transcript of a
// session started in dir.
func claudeTranscript(dir, sessionID string) string {
	return filepath.Join(claudeConfigDir(), "projects", nonAlnum.ReplaceAllString(dir, "-"), sessionID+".jsonl")
}

// claudeConfigDir returns where Claude Code keeps its settings and
// transcripts.
func claudeConfigDir() string {
	if root := os.Getenv("CLAUDE_CONFIG_DIR"); root != "" {
		return root
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

// claudeHook is the part of a Claude Code hook payload cicoria reads.
type claudeHook struct {
	Event            string `json:"hook_event_name"`
	SessionID        string `json:"session_id"`
	PromptID         string `json:"prompt_id"`
	PromptText       string `json:"prompt"`
	NotificationType string `json:"notification_type"`
	Message          string `json:"message"`
	LastMessage      string `json:"last_assistant_message"`
	ToolName         string `json:"tool_name"`
	// ToolInput is an object for most tools, but not for all of them.
	ToolInput json.RawMessage `json:"tool_input"`
	// RateLimits comes with the status line only, and only for a Claude.ai
	// plan.
	RateLimits *struct {
		FiveHour claudeLimit `json:"five_hour"`
		SevenDay claudeLimit `json:"seven_day"`
	} `json:"rate_limits"`
}

// claudeLimit is one rate-limit window of the status line. resets_at is
// read both as Unix seconds and as an ISO 8601 time.
type claudeLimit struct {
	Used   float64         `json:"used_percentage"`
	Resets json.RawMessage `json:"resets_at"`
}

func (l claudeLimit) limit(window time.Duration) Limit {
	var at time.Time
	var secs float64
	var text string
	switch {
	case json.Unmarshal(l.Resets, &secs) == nil && secs > 0:
		at = time.Unix(int64(secs), 0)
	case json.Unmarshal(l.Resets, &text) == nil:
		at, _ = time.Parse(time.RFC3339, text)
	}
	return Limit{Used: l.Used, Resets: at, Window: window}
}

// MapEvent implements Adapter.
func (c *Claude) MapEvent(ev ipc.Event) (Update, bool) {
	var h claudeHook
	if err := json.Unmarshal(ev.Payload, &h); err != nil {
		return Update{}, false
	}
	if ev.Name == "statusline" {
		if h.RateLimits == nil {
			return Update{}, false
		}
		return Update{Limits: &Limits{
			Session: h.RateLimits.FiveHour.limit(5 * time.Hour),
			Week:    h.RateLimits.SevenDay.limit(7 * 24 * time.Hour),
			Plan:    c.plan(),
			Service: "Claude",
		}}, true
	}
	u, ok := c.mapHook(h)
	if ok {
		u.Conversation, u.Prompt = h.SessionID, h.PromptID
	}
	return u, ok
}

func (c *Claude) mapHook(h claudeHook) (Update, bool) {
	switch h.Event {
	case "SessionStart":
		//
		return Update{Status: Idle, HasStatus: true}, true
	case "UserPromptSubmit":
		return Update{Status: Working, HasStatus: true, TurnStarted: true, Text: h.PromptText}, true
	case "PreToolUse":
		return Update{Status: Working, HasStatus: true, Tool: toolOf(h.ToolName, h.ToolInput)}, true
	case "PostToolUse":
		var input struct {
			FilePath     string `json:"file_path"`
			NotebookPath string `json:"notebook_path"`
		}
		_ = json.Unmarshal(h.ToolInput, &input)
		file := input.FilePath
		if file == "" {
			file = input.NotebookPath
		}
		return Update{Status: Working, HasStatus: true, File: file}, true
	case "Notification":
		return notification(h.NotificationType, h.Message)
	case "Stop", "StopFailure":
		// A turn that ended on an error is over, but there is no answer to
		// follow up on: what waits in the queue stays there.
		failed := h.Event == "StopFailure"
		return Update{
			Status:    Idle,
			HasStatus: true,
			TurnEnded: !failed,
			Answer:    h.LastMessage,
			Failed:    failed,
		}, true
	}
	return Update{}, false
}

// notification interprets a notification of the given type, which Claude
// Code and Copilot CLI name alike, and its message.
func notification(kind, message string) (Update, bool) {
	switch kind {
	case "permission_prompt", "elicitation_dialog", "elicitation_url_dialog", "agent_needs_input":
		return Update{Status: NeedsInput, HasStatus: true, Question: strings.TrimSpace(message)}, true
	case "idle_prompt":
		return Update{Status: Idle, HasStatus: true}, true
	}
	// The rest is news, such as a login that went well, and asks for
	// nothing.
	return Update{}, false
}

// claudePlan names the Claude.ai plan of the logged-in account, such as
// "Pro" or "Max 20x", from the profile Claude Code keeps in .claude.json;
// empty if it is not there.
func claudePlan() string {
	path := filepath.Join(claudeConfigDir(), ".claude.json")
	if os.Getenv("CLAUDE_CONFIG_DIR") == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".claude.json")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var s struct {
		Account struct {
			Type string `json:"organizationType"`
			Tier string `json:"organizationRateLimitTier"`
		} `json:"oauthAccount"`
	}
	if json.Unmarshal(b, &s) != nil {
		return ""
	}
	plan, ok := strings.CutPrefix(s.Account.Type, "claude_")
	if !ok || plan == "" {
		return ""
	}
	plan = strings.ToUpper(plan[:1]) + strings.ReplaceAll(plan[1:], "_", " ")
	// Max comes as 5x or 20x the usage of Pro, told by the tier only.
	if _, mult, ok := strings.Cut(s.Account.Tier, "_max_"); ok {
		plan += " " + mult
	}
	return plan
}

// ClaudeStatusLine reports the status line's payload, read from r, to
// cicoria, then runs the status line the user set for Claude Code, if any,
// on the same payload, so that it shows as without cicoria.
func ClaudeStatusLine(r io.Reader, w io.Writer) {
	payload, _ := io.ReadAll(io.LimitReader(r, 1<<20))
	_ = ipc.Forward("statusline", bytes.NewReader(payload))

	// shortcut: reads the local, project and user settings files only, not
	// managed settings; read those too if someone's status line goes missing.
	files := []string{
		filepath.Join(".claude", "settings.local.json"),
		filepath.Join(".claude", "settings.json"),
		filepath.Join(claudeConfigDir(), "settings.json"),
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s struct {
			StatusLine *struct {
				Command string `json:"command"`
			} `json:"statusLine"`
		}
		if json.Unmarshal(b, &s) != nil || s.StatusLine == nil || s.StatusLine.Command == "" {
			continue
		}
		cmd := exec.Command("sh", "-c", s.StatusLine.Command)
		cmd.Stdin, cmd.Stdout = bytes.NewReader(payload), w
		_ = cmd.Run()
		return
	}
}
