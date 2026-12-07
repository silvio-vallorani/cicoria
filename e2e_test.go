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

package main

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/henomis/cicoria/internal/term"
)

// fakeAgent stands in for Claude Code: it prints what it is told, and
// reports hook events through "cicoria hook" the way the real agent would.
const fakeAgent = `
hook() { printf '%s' "$1" | "$CICORIA_BIN" hook; }
echo "agent ready"
hook '{"hook_event_name":"SessionStart"}'
while read -r cmd arg; do
  case "$cmd" in
    work) hook '{"hook_event_name":"UserPromptSubmit"}' ;;
    ask)  hook '{"hook_event_name":"Notification","notification_type":"permission_prompt"}' ;;
    menu) hook '{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"rm build"}}'
          printf 'Do you want to proceed?\n\342\235\257 1. Yes\n  2. No, and tell me what to do (esc)\n'
          hook '{"hook_event_name":"Notification","notification_type":"permission_prompt","message":"May I run Bash?"}'
          read -r ans
          printf 'answer %s\n' "$ans" | cat -v
          hook '{"hook_event_name":"PostToolUse"}' ;;
    stop) hook '{"hook_event_name":"Stop"}' ;;
    reply) hook "{\"hook_event_name\":\"Stop\",\"last_assistant_message\":\"$arg\"}" ;;
    fail) hook '{"hook_event_name":"StopFailure"}' ;;
    news) hook '{"hook_event_name":"Notification","notification_type":"auth_success"}' ;;
    edit) echo "hello from the agent" > "$arg"
          hook "{\"hook_event_name\":\"PostToolUse\",\"tool_input\":{\"file_path\":\"$PWD/$arg\"}}" ;;
    branch) git switch -q -c "$arg" ;;
    size) echo "size $(stty size)" ;;
    pwd)  echo "in $PWD" ;;
    many) seq 1 100 ;;
    *)    echo "got $cmd $arg" ;;
  esac
done
`

// fakeCopilot stands in for Copilot CLI: its hooks say their name on the
// command line, and none runs before the first message.
const fakeCopilot = `
hook() { printf '%s' "$2" | "$CICORIA_BIN" hook "$1"; }
echo "copilot ready"
while read -r cmd arg; do
  case "$cmd" in
    work) hook userPromptSubmitted '{"prompt":"work"}'
          hook sessionStart '{"source":"new"}' ;;
    ask)  hook notification '{"notification_type":"permission_prompt"}' ;;
    stop) hook agentStop '{"stopReason":"end_turn"}' ;;
    edit) echo "hello from copilot" > "$arg"
          hook postToolUse "{\"toolName\":\"create\",\"toolArgs\":{\"path\":\"$PWD/$arg\"}}" ;;
    *)    echo "got $cmd" ;;
  esac
done
`

// fakeCodex stands in for Codex CLI: its payloads say which hook they are
// from, and none runs before the first message.
const fakeCodex = `
hook() { printf '{"hook_event_name":"%s","cwd":"%s",%s}' "$1" "$PWD" "$2" | "$CICORIA_BIN" hook; }
echo "codex ready"
while read -r cmd arg; do
  case "$cmd" in
    work) hook SessionStart '"source":"startup"'
          hook UserPromptSubmit '"prompt":"work"' ;;
    ask)  hook PermissionRequest '"tool_name":"Bash"' ;;
    stop) hook Stop '"last_assistant_message":"done"' ;;
    edit) echo "hello from codex" > "$arg"
          hook PostToolUse "\"tool_name\":\"apply_patch\",\"tool_input\":{\"command\":\"*** Begin Patch\\n*** Add File: $arg\\n+hello\\n*** End Patch\"}" ;;
    *)    echo "got $cmd" ;;
  esac
done
`

// fakeDSH stands in for dsh-tui: it reports its state as OSC 7501, says idle
// when it starts, and takes any other line as a message to work on.
const fakeDSH = `
osc() { printf '\033]7501;state=%s:app=dsh-tui\033\\' "$1"; }
echo "dsh ready"
osc idle
while read -r cmd arg; do
  case "$cmd" in
    work) osc working ;;
    ask)  osc "blocked:kind=approval:msg=$(printf 'Run rm build?' | base64)" ;;
    stop) osc done ;;
    fail) osc error ;;
    edit) echo "hello from dsh" > "$arg" ;;
    *)    echo "got $cmd"
          osc working ;;
  esac
done
`

// workspace is a cicoria instance running in a PTY against a scratch project.
type workspace struct {
	t   *testing.T
	tm  *term.Terminal
	env []string
	bin string
	dir string
}

// buildBinary compiles cicoria into a temporary directory.
func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "cicoria")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

// newWorkspace prepares a git project and a config whose "claude" is the
// fake agent, with all state kept under temporary directories.
func newWorkspace(t *testing.T) *workspace {
	t.Helper()
	bin := buildBinary(t)
	home := t.TempDir()
	dir := filepath.Join(home, "project")

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "api"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "api", "auth.go"), []byte("package api\n"), 0o644))
	// A second project, which is not a git repository.
	must(os.MkdirAll(filepath.Join(home, "other"), 0o755))
	must(os.WriteFile(filepath.Join(home, "other", "elsewhere.txt"), []byte("hi\n"), 0o644))
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init"},
	} {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	config := fmt.Sprintf("notify = false\nanimations = false\n\n[agents.claude]\ncommand = [\"sh\", \"-c\", %q, \"fake-claude\"]\n", fakeAgent)
	config += fmt.Sprintf("\n[agents.copilot]\ncommand = [\"sh\", \"-c\", %q, \"fake-copilot\"]\n", fakeCopilot)
	// Any other command line, which is offered a worktree as an agent is.
	config += "\n[agents.aider]\ncommand = [\"sh\"]\n"
	config += fmt.Sprintf("\n[agents.codex]\ncommand = [\"sh\", \"-c\", %q, \"fake-codex\"]\n", fakeCodex)
	config += fmt.Sprintf("\n[agents.dsh-tui]\ncommand = [\"sh\", \"-c\", %q, \"fake-dsh\"]\n", fakeDSH)
	must(os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o644))
	must(os.MkdirAll(filepath.Join(home, "run"), 0o700))

	return &workspace{
		t:   t,
		bin: bin,
		dir: dir,
		env: append(os.Environ(),
			"CICORIA_BIN="+bin,
			"XDG_STATE_HOME="+filepath.Join(home, "state"),
			"XDG_RUNTIME_DIR="+filepath.Join(home, "run"),
			"CLAUDE_CONFIG_DIR="+filepath.Join(home, "claude"),
			"COPILOT_HOME="+filepath.Join(home, "copilot"),
			"CODEX_HOME="+filepath.Join(home, "codex"),
			"XDG_CACHE_HOME="+filepath.Join(home, "cache"),
			"SHELL=/bin/sh",
		),
	}
}

// set adds a line to the settings cicoria is launched with.
func (w *workspace) set(line string) {
	w.t.Helper()
	path := filepath.Join(filepath.Dir(w.dir), "config.toml")
	old, err := os.ReadFile(path)
	if err == nil {
		// Before the tables at the end of the file.
		err = os.WriteFile(path, append([]byte(line+"\n"), old...), 0o644)
	}
	if err != nil {
		w.t.Fatal(err)
	}
}

// launch starts cicoria on the project.
func (w *workspace) launch(width, height int) {
	w.t.Helper()
	cmd := exec.Command(w.bin, "-config", filepath.Join(filepath.Dir(w.dir), "config.toml"), w.dir)
	cmd.Env = w.env
	tm, err := term.Start(cmd, width, height)
	if err != nil {
		w.t.Fatal(err)
	}
	w.tm = tm
	w.t.Cleanup(func() { _ = tm.Close() })
}

// see waits until the screen shows every one of the given texts.
// plain is a screen, or a text looked for on it, without the unread dot
// of the changes panel, which sits where a space is: "M•api.go" is read as
// "M api.go", and a row gone is gone in both forms.
func plain(s string) string { return strings.ReplaceAll(s, "•", " ") }

func (w *workspace) see(wants ...string) {
	w.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		screen := plain(w.tm.String())
		missing := ""
		for _, want := range wants {
			if !strings.Contains(screen, plain(want)) {
				missing = want
				break
			}
		}
		if missing == "" {
			return
		}
		select {
		case <-w.tm.Updates():
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			w.t.Fatalf("screen never showed %q; got:\n%s", missing, screen)
		}
	}
}

// title waits until the window title is want.
func (w *workspace) title(want string) {
	w.t.Helper()
	deadline := time.After(10 * time.Second)
	for w.tm.Title() != want {
		select {
		case <-w.tm.Updates():
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			w.t.Fatalf("window title never became %q; it is %q", want, w.tm.Title())
		}
	}
}

// gone waits until the screen no longer shows text.
func (w *workspace) gone(text string) {
	w.t.Helper()
	deadline := time.After(10 * time.Second)
	for strings.Contains(plain(w.tm.String()), plain(text)) {
		select {
		case <-w.tm.Updates():
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			w.t.Fatalf("screen still shows %q:\n%s", text, w.tm.String())
		}
	}
}

// at returns the column and row where text is on the screen.
func (w *workspace) at(text string) (int, int) {
	w.t.Helper()
	for y, line := range strings.Split(plain(w.tm.String()), "\n") {
		if i := strings.Index(line, plain(text)); i >= 0 {
			return ansi.StringWidth(line[:i]), y
		}
	}
	w.t.Fatalf("%q is not on the screen:\n%s", text, w.tm.String())
	return 0, 0
}

// openFile opens the file found by name in the full-screen view.
func (w *workspace) openFile(name string) {
	w.t.Helper()
	w.prefix('/')
	w.see("file ›")
	w.typeText(name)
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("file  " + name)
	w.gone("file ›")
}

// typeText types characters; line also presses enter.
func (w *workspace) typeText(text string) {
	for _, r := range text {
		w.tm.SendKey(uv.Key{Code: r, Text: string(r)})
	}
}

func (w *workspace) line(text string) {
	w.typeText(text)
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
}

// prefix presses the prefix key followed by a command key.
func (w *workspace) prefix(key rune) {
	w.tm.SendKey(uv.Key{Code: 'a', Mod: uv.ModCtrl})
	w.typeText(string(key))
}

// quit leaves cicoria and waits for it to end.
func (w *workspace) quit() {
	w.t.Helper()
	w.prefix('q')
	select {
	case <-w.tm.Done():
	case <-time.After(5 * time.Second):
		w.t.Fatalf("did not quit; screen:\n%s", w.tm.String())
	}
}

func TestVersion(t *testing.T) {
	out, err := exec.Command(buildBinary(t), "-version").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := string(out); !strings.HasPrefix(got, "cicoria ") || len(strings.Fields(got)) != 2 {
		t.Errorf("cicoria -version printed %q", got)
	}
}

func TestWorkspace(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)

	// The agent runs in the centre pane, between the side panels.
	w.see("Sessions", "Files · project", "working tree clean", "agent ready", "claude-1 · claude · idle")
	// The pane is headed by the directory and the branch it is on.
	w.see("project · main ─")
	w.see("▸ api/", "main.go")
	w.line("ping")
	w.see("got ping")
	// 140 columns less the panels (32 + 32) and the border; 40 rows less the
	// status bar and the border.
	w.line("size")
	w.see("size 37 74")

	// Hook events drive the status.
	w.line("work")
	w.see("claude-1 · claude · working")
	w.line("ask")
	w.see("claude-1 · claude · needs input")
	w.line("stop")
	w.see("claude-1 · claude · idle")

	// News that asks for nothing is not a request, and a turn that fails is
	// over.
	w.line("work")
	w.see("claude-1 · claude · working")
	w.line("news")
	w.line("pong")
	w.see("got pong", "claude-1 · claude · working")
	w.line("fail")
	w.see("claude-1 · claude · idle", "claude-1: the turn ended on an error")

	// A file the agent writes shows up as a change.
	w.line("edit notes.txt")
	w.see("Changes (1)", "? notes.txt", "+1", "claude-1 · claude · working")
	w.line("stop")
	w.see("claude-1 · claude · idle")

	// A branch the agent moves to is shown without asking.
	w.line("branch feature/login")
	w.see("project · feature/login ─")

	// Its diff opens on the whole screen and closes back to the workspace.
	w.prefix('g')
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("diff  notes.txt", "+hello from the agent")
	w.gone("Sessions")
	w.typeText("d")
	w.see("file  notes.txt", "1 hello from the agent")
	w.typeText("q")
	w.see("Sessions", "agent ready")

	// A file opens from the tree the same way.
	w.prefix('f')
	w.typeText("j") // api/, then main.go
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("file  main.go", "3 func main() {}")
	w.typeText("q")
	w.see("Sessions")

	// And by name, through the file finder.
	w.prefix('/')
	w.see("file ›")
	w.typeText("auth")
	w.see("api/auth.go")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("file  api/auth.go", "1 package api")
	w.typeText("q")
	w.see("Sessions")

	// A second session, then back to the first by number.
	w.prefix('c')
	w.see("agent ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.sameTree()
	w.see("session name: claude-2")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude-2 · claude · idle")
	// Two sessions in one directory cannot be told apart by their changes.
	w.see("claude-1 already works in this directory")
	w.line("second")
	w.see("got second")
	w.prefix('1')
	w.see("claude-1 · claude · idle", "got ping")
	w.gone("got second")

	// A background session that blocks is announced in the status bar.
	w.prefix('2')
	w.line("work")
	w.see("claude-2 · claude · working")
	w.prefix('1')
	w.see("claude-1 · claude")
	w.prefix('2')
	w.line("ask")
	w.prefix('1')
	w.see("▲ claude-2 needs input")
	// The window title tells it too, for a terminal in the background.
	w.title("▲ claude-2 · claude-1 · idle · cicoria")
	w.prefix('a')
	w.see("claude-2 · claude · needs input")
	w.title("claude-2 · needs input · cicoria")
	w.line("stop")
	w.see("claude-2 · claude · idle")
	w.title("claude-2 · idle · cicoria")

	// Sessions are remembered across runs.
	w.quit()
	w.launch(140, 40)
	w.see("claude-1", "claude-2", "claude-2 · claude · idle")

	// A session can work in another project: the directory is asked for,
	// with completion, and the side panels follow the session on screen.
	w.prefix('c')
	w.see("agent ›")
	w.typeText("shell")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("shell in directory: ")
	w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
	w.typeText("../oth")
	w.tm.SendKey(uv.Key{Code: uv.KeyTab})
	w.see("shell in directory: ../other/")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("session name: shell-1")
	w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
	w.typeText("scratch")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("scratch · shell", "Files · other", "elsewhere.txt", "not a git repository")
	// Outside a repository the pane is headed by the directory alone.
	w.see("/other ─")
	w.gone("main.go")
	w.line("pwd")
	w.see(filepath.Join(filepath.Dir(w.dir), "other"))
	w.prefix('1')
	w.see("Files · project", "main.go", "Changes (1)")
	w.gone("elsewhere.txt")

	// A directory that does not exist is refused.
	w.prefix('c')
	w.see("agent ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude in directory: ")
	w.typeText("/nope")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("does not exist")

	// The directory of each session is remembered too.
	w.quit()
	w.launch(140, 40)
	w.see("claude-1", "claude-2", "scratch")
	w.prefix('3')
	w.see("scratch · shell", "Files · other", "elsewhere.txt")
	w.prefix('2')
	w.see("claude-2 · claude · idle", "Files · project")

	// Closing a session asks first.
	w.prefix('x')
	w.see("close claude-2 and stop its agent?")
	w.typeText("y")
	w.gone("claude-2")
	// The session that takes its place comes on screen, with its project.
	w.see("scratch · shell", "Files · other")
	w.quit()
}

// sameTree turns down the worktree offered to a session that is created in
// the work tree of another one.
func (w *workspace) sameTree() {
	w.t.Helper()
	w.see("give this session a worktree of its own?")
	w.typeText("n")
}

// newShell opens a shell session with the name it is offered. A shell is
// not offered a worktree.
func (w *workspace) newShell() {
	w.t.Helper()
	w.prefix('c')
	w.see("agent ›")
	w.typeText("shell")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("shell in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("session name: shell-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("shell-1 · shell")
}

// A file is handed to the system's opener from the files panel.
func TestWorkTreeLeftAloneWhileAway(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("working tree clean", "agent ready")

	// A terminal that is not in front has nobody looking at its panels.
	w.tm.Type("\x1b[O")
	time.Sleep(200 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(w.dir, "away.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	if strings.Contains(w.tm.String(), "away.txt") {
		t.Fatalf("the work tree was looked at while away:\n%s", w.tm.String())
	}

	// Coming back looks at once.
	w.tm.Type("\x1b[I")
	w.see("Changes (1)", "? away.txt")
}

func TestOpenWithTheSystem(t *testing.T) {
	w := newWorkspace(t)
	// A stand-in for the opener, which records what it was asked for.
	bin := t.TempDir()
	log := filepath.Join(bin, "opened")
	script := fmt.Sprintf("#!/bin/sh\necho \"$PWD $1\" >> %q\n", log)
	for _, name := range []string{"xdg-open", "open"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w.env = append(w.env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	w.launch(140, 40)
	w.see("▸ api/", "main.go")

	w.prefix('f')
	w.typeText("j") // api/, then main.go
	w.typeText("o")
	w.see("opening main.go")

	want := w.dir + " main.go\n"
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, _ := os.ReadFile(log)
		if string(got) == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the opener was asked for %q, not %q", got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
	w.quit()
}

// A session goes with its agent, unless the agent ends as soon as it starts.
func TestSessionClosesWithItsAgent(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude")

	// A shell that ends at once stays, and can be restarted.
	w.newShell()
	w.line("exit")
	w.see("shell-1 exited — ctrl+a r restarts it")
	w.prefix('r')
	w.gone("shell-1 exited")

	// One that has been running takes its session with it.
	time.Sleep(4 * time.Second)
	w.line("exit")
	w.gone("shell-1")
	w.see("claude-1 · claude")
	w.quit()
}

// Quitting right after a session was closed still waits for its agent, and
// kills one that does not end when told to.
func TestQuitWhileSessionCloses(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude")

	// A command that stays when its terminal goes, and does not read from it.
	w.newShell()
	pidFile := filepath.Join(filepath.Dir(w.dir), "pid")
	w.line(fmt.Sprintf("trap '' HUP; echo $$ > %s; exec sleep 300", pidFile))
	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for pid == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the command never said which process it is")
		}
		time.Sleep(20 * time.Millisecond)
		out, _ := os.ReadFile(pidFile)
		_, _ = fmt.Sscanf(string(out), "%d", &pid)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	w.prefix('x')
	w.see("close shell-1 and stop its agent?")
	w.typeText("y")
	w.gone("shell-1")
	w.quit()

	// A process that is gone cannot be signalled, once it has been reaped.
	deadline = time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the command outlived cicoria")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// What has left the agent's screen comes back with page up and the wheel.
func TestScrollBack(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude")
	w.line("many")
	w.see("100")
	w.gone("agent ready")

	w.tm.SendKey(uv.Key{Code: uv.KeyPgUp})
	w.see("lines back")
	w.tm.SendKey(uv.Key{Code: uv.KeyPgUp})
	w.tm.SendKey(uv.Key{Code: uv.KeyPgUp})
	w.see("agent ready")
	w.tm.SendKey(uv.Key{Code: uv.KeyPgDown})
	w.gone("agent ready")

	// Typing goes back to the end.
	w.line("pwd")
	w.gone("lines back")

	// The wheel does the same over the agent's pane.
	w.tm.SendMouse(uv.MouseWheelEvent{X: 70, Y: 10, Button: uv.MouseWheelUp})
	w.see("3 lines back")
	w.tm.SendMouse(uv.MouseWheelEvent{X: 70, Y: 10, Button: uv.MouseWheelDown})
	w.gone("lines back")
	w.see("in " + w.dir)
	w.quit()
}

// The settings can keep a session whose agent has exited.
func TestSessionKeptAfterItsAgent(t *testing.T) {
	w := newWorkspace(t)
	w.set("close_on_exit = false")
	w.launch(140, 40)
	w.see("claude-1 · claude")

	w.newShell()
	time.Sleep(4 * time.Second)
	w.line("exit")
	w.see("shell-1 exited — ctrl+a r restarts it")
	w.quit()
}

// Sessions belong to the directory cicoria was opened on. Opened on another
// one, it says where they are and goes there when asked.
func TestOtherWorkspaces(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("agent ready", "claude-1 · claude · idle")
	w.prefix('w')
	w.see("no other workspace is saved")

	// A session of this workspace that works in another directory.
	w.prefix('c')
	w.see("agent ›")
	w.typeText("shell")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("shell in directory: ")
	w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
	w.typeText("../other")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("session name: shell-1")
	w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
	w.typeText("scratch")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("scratch · shell", "Files · other")
	w.quit()

	// Opened on that directory, cicoria has no session of its own to show,
	// and points at the one that works there.
	w.dir = filepath.Join(filepath.Dir(w.dir), "other")
	w.launch(140, 40)
	w.see("claude-1 · claude · idle", "scratch works here from the workspace")
	w.prefix('w')
	w.see("workspace ›", "project", "scratch works here")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("scratch · shell", "claude-1", "Files · other")
	w.prefix('1')
	w.see("claude-1 · claude · idle", "Files · project", "main.go")

	// The way back is there too.
	w.prefix('w')
	w.see("workspace ›", "other", "1 session(s)")
	w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
	w.gone("workspace ›")
	w.quit()
}

// A workspace that another cicoria has open is asked about before its agents
// are started a second time.
func TestWorkspaceOpenTwice(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle", "agent ready")
	first := w.tm

	// Anything but a yes leaves it to the one that has it.
	w.launch(140, 40)
	w.see("is open in another cicoria, and its agents would run twice. open it here too?")
	if screen := w.tm.String(); strings.Contains(screen, "agent ready") {
		t.Fatalf("an agent was started before the answer:\n%s", screen)
	}
	w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
	select {
	case <-w.tm.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("did not quit; screen:\n%s", w.tm.String())
	}

	w.launch(140, 40)
	w.see("open it here too?")
	w.typeText("y")
	w.see("claude-1 · claude · idle", "agent ready")
	w.quit()

	w.tm = first
	w.see("claude-1 · claude · idle")
	w.quit()
}

// Unless the settings say otherwise, the changes are what is not committed,
// and what a session did since it started is one key away.
func TestChangesAreUncommittedByDefault(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("agent ready", "working tree clean")

	w.line("edit notes.txt")
	w.see("Changes (1)", "? notes.txt", "claude-1 · claude · working")
	w.line("stop")
	w.see("claude-1 · claude · idle")
	for _, args := range [][]string{
		{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "notes"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", w.dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	w.see("working tree clean")
	w.gone("? notes.txt")

	w.prefix('g')
	w.typeText("s")
	w.see("everything since it started", "Changes (1) · 1 commit", "A notes.txt")
	w.quit()
}

// ignore makes git ignore a file and a folder of the project.
func (w *workspace) ignore() {
	w.t.Helper()
	for name, content := range map[string]string{
		".gitignore":    "secret.env\nbuild/\n",
		"secret.env":    "KEY=1\n",
		"build/out.bin": "x\n",
	} {
		path := filepath.Join(w.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			w.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			w.t.Fatal(err)
		}
	}
}

// What git ignores is in the files panel too, an ignored folder with what
// it holds once it is open, and one key hides it all.
func TestIgnoredFiles(t *testing.T) {
	w := newWorkspace(t)
	w.ignore()
	w.launch(140, 40)
	w.see("agent ready", "main.go", "secret.env", "▸ build/")

	// Folders come first: api, then build.
	w.prefix('f')
	w.typeText("jl")
	w.see("▾ build/", "out.bin")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.gone("out.bin")

	w.typeText("i")
	w.see("ignored files hidden")
	w.gone("secret.env")
	w.gone("build/")
	w.typeText("i")
	w.see("ignored files shown", "secret.env", "▸ build/")
	w.quit()
}

// The settings can leave what git ignores out until it is asked for.
func TestIgnoredFilesHiddenBySetting(t *testing.T) {
	w := newWorkspace(t)
	w.ignore()
	w.set(`ignored_files = false`)
	w.launch(140, 40)
	w.see("agent ready", "main.go", ".gitignore")
	w.gone("secret.env")

	w.prefix('f')
	w.typeText("i")
	w.see("ignored files shown", "secret.env", "▸ build/")
	w.quit()
}

// The changes of a session can be counted from where it started, so that
// work the agent commits is still there to review.
func TestReviewSinceTheStart(t *testing.T) {
	w := newWorkspace(t)
	w.set(`changes = "session"`)
	w.launch(140, 40)
	w.see("agent ready", "working tree clean")

	w.line("edit notes.txt")
	w.see("Changes (1)", "? notes.txt", "claude-1 · claude · working")
	w.line("stop")
	w.see("claude-1 · claude · idle")
	for _, args := range [][]string{
		{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "notes"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", w.dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	w.see("Changes (1) · 1 commit", "A notes.txt")

	// Its diff is against the start, not against the commit.
	w.prefix('g')
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("diff  notes.txt", "+hello from the agent")
	w.typeText("q")
	w.see("Sessions")

	// What is not committed is one key away, and back.
	w.typeText("s")
	w.see("what is not committed", "working tree clean")
	w.gone("A notes.txt")
	w.typeText("s")
	w.see("everything since it started", "Changes (1) · 1 commit")

	// Once it has been looked at, the count starts again, and stays so.
	w.prefix('h')
	w.see("counted from here", "working tree clean")
	w.gone("1 commit")
	w.quit()
	w.launch(140, 40)
	w.see("agent ready", "working tree clean")
	w.gone("1 commit")
	w.quit()
}

// The status bar names the keys of the side panel that has the focus.
func TestPanelHints(t *testing.T) {
	w := newWorkspace(t)
	w.launch(160, 40)
	w.see("agent ready", "ctrl+a ? help")
	for _, c := range []struct {
		key  rune
		hint string
	}{
		{'s', "enter go · , rename"},
		{'f', "enter open · d diff"},
		{'g', "enter diff · v view · s all ⇄ uncommitted"},
	} {
		w.prefix(c.key)
		w.see(c.hint)
		w.gone("ctrl+a ? help")
	}
	w.typeText("q")
	w.see("ctrl+a ? help")
	w.quit()
}

// The commits made since a session started are listed under its changes,
// and the changes can be narrowed to one of them.
func TestCommitsPanel(t *testing.T) {
	w := newWorkspace(t)
	w.set(`changes = "session"`)
	w.launch(140, 40)
	w.see("agent ready", "working tree clean")
	w.gone("Commits (")

	commit := func(subject string) {
		t.Helper()
		for _, args := range [][]string{
			{"add", "-A"},
			{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", subject},
		} {
			if out, err := exec.Command("git", append([]string{"-C", w.dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
	}
	w.line("edit notes.txt")
	w.see("? notes.txt")
	w.line("stop")
	w.see("claude-1 · claude · idle")
	commit("write the notes")
	w.line("edit later.txt")
	w.see("? later.txt")
	w.line("stop")
	w.see("claude-1 · claude · idle")
	commit("write later")
	w.see("Changes (2) · 2 commits", "Commits (2)", "write later", "write the notes")

	// The older commit narrows the changes to its own file.
	w.prefix('l')
	w.see("enter narrow · d diff")
	w.typeText("j")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("changes of", "A notes.txt")
	w.see("Changes (1) · ")
	w.gone("A later.txt")

	// d shows the whole commit, which takes no notes, and enter on the
	// commit again shows all the changes.
	w.prefix('l')
	w.typeText("d")
	w.see("write the notes", "+++ b/notes.txt", "+hello from the agent", "tab next file")
	w.gone("later.txt")
	w.typeText("c")
	w.see("this is the whole commit")
	w.typeText("q")
	w.see("Commits (2)")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("Changes (2) · 2 commits", "A later.txt")

	// The commits stay listed with what is not committed, and narrowing to
	// one goes back to everything since the session started.
	w.prefix('g')
	w.typeText("s")
	w.see("what is not committed", "working tree clean", "Commits (2)")
	w.prefix('l')
	w.typeText("k")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("Changes (1) · ", "A later.txt")
	w.gone("A notes.txt")
	w.prefix('l')
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("Changes (2) · 2 commits")

	// Once it has been looked at, the list starts again.
	w.prefix('h')
	w.see("counted from here")
	w.gone("Commits (")
	w.quit()
}

// Notes are written on lines of a diff or a file and reach the agent as one
// message, at once or through the queue.
func TestNotes(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("agent ready")
	w.line("edit notes.txt")
	w.see("Changes (1)", "claude-1 · claude · working")
	w.line("stop")
	w.see("claude-1 · claude · idle")

	// In a diff, the lines of the file can carry a note; its headers cannot.
	w.prefix('g')
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("diff  notes.txt", "+hello from the agent")
	w.typeText("c")
	w.see("no line of the file here")
	w.typeText("Gc")
	w.see("note on notes.txt:1:")
	w.line("say hi properly")
	w.see("1 note(s)", "*▌+hello from the agent")
	// The prefix works in the view too: ctrl+a g leaves it for the changes
	// panel, where g alone would go to the top.
	w.prefix('g')
	w.see("Sessions")

	// In a file, several lines are selected first.
	w.prefix('/')
	w.see("file ›")
	w.typeText("main")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("file  main.go")
	w.typeText("vjjc")
	w.see("note on main.go:1-3:")
	w.line("add a doc comment")
	w.see("2 note(s)", "* 1 package main", "*▌3 func main() {}")

	// Leaving the question of how to send them goes back to the file.
	w.typeText("t")
	w.see("send 2 note(s) to claude-1", "Send to the agent now", "Add to the queue")
	w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
	w.see("file  main.go", "2 note(s)")
	w.gone("Send to the agent now")

	// Sent at once, the agent gets one message with every note.
	w.typeText("t")
	w.see("Send to the agent now")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("got Review", "got notes.txt:1", "got say", "got main.go:1-3", "got add")
	w.gone("note(s)")

	// Through the queue, they wait for the end of the turn. A note can be
	// rewritten and deleted before it goes.
	w.prefix('/')
	w.see("file ›")
	w.typeText("main")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("file  main.go")
	w.typeText("jjc")
	w.see("note on main.go:3:")
	w.line("too short")
	w.see("1 note(s)")
	w.typeText("x")
	w.gone("note(s)")
	w.typeText("c")
	w.line("too short")
	w.typeText("c")
	w.see("note on main.go:3: too short")
	w.line("ly named")
	w.see("1 note(s)")
	w.typeText("t")
	w.see("Add to the queue")
	w.tm.SendKey(uv.Key{Code: uv.KeyDown})
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("Queue (1)", "▸ Review notes: …")
	w.line("stop")
	w.see("got main.go:3", "too shortly named", "got too")
	w.gone("Queue (")
	w.line("stop")
	w.see("claude-1 · claude · idle")
	w.quit()
}

func TestMarkdown(t *testing.T) {
	w := newWorkspace(t)
	guide := "# Guide\n\nRead **this** first.\n\n## Setup\n\n- run `make`\n\n" +
		"| Tool | Use |\n|---|---|\n| make | " + strings.Repeat("build ", 30) + "TAIL |\n"
	if err := os.WriteFile(filepath.Join(w.dir, "guide.md"), []byte(guide), 0o644); err != nil {
		t.Fatal(err)
	}
	w.launch(140, 40)
	w.see("agent ready", "Changes (1)")

	// A Markdown file opens as the document it describes.
	w.prefix('/')
	w.see("file ›")
	w.typeText("guide")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("rendered  guide.md", "Read this first.", "• run make")
	w.gone("## Setup")

	// A table wider than the screen keeps its shape and scrolls sideways.
	w.see("make │ build build", "›")
	w.gone("TAIL")
	w.typeText("ll")
	w.see("TAIL", "column ")
	w.typeText("hh")
	w.gone("TAIL")
	w.gone("column ")

	// Notes are for its text, which m shows at the same place.
	w.typeText("c")
	w.see("notes are written on the text of the file")
	w.typeText("]")
	w.see("▌Setup")
	w.typeText("m")
	w.see("file  guide.md", "3 Read **this** first.", "▌ 5 ## Setup")
	w.typeText("c")
	w.see("note on guide.md:5:")
	w.line("name the tools")
	w.see("1 note(s)", "*▌ 5 ## Setup")

	// The document shows where the notes are, and the choice of the text
	// is kept for the next file.
	w.typeText("m")
	w.see("rendered  guide.md", "*▌Setup")
	w.typeText("mq")
	w.see("Sessions")
	w.prefix('/')
	w.see("file ›")
	w.typeText("guide")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("file  guide.md", "5 ## Setup")
	w.typeText("mq")
	w.see("Sessions")

	// What is reviewed is the text.
	w.prefix('g')
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("diff  guide.md", "+## Setup")
	w.typeText("d")
	w.see("file  guide.md", "5 ## Setup")
	w.typeText("q")
	w.see("Sessions")
	w.quit()
}

func TestNarrowTerminalHidesPanels(t *testing.T) {
	w := newWorkspace(t)
	w.launch(60, 20)
	w.see("agent ready")
	w.line("size")
	w.see("size 19 60")
	if strings.Contains(w.tm.String(), "Sessions") {
		t.Errorf("panels shown in a narrow terminal:\n%s", w.tm.String())
	}
	w.quit()
}

func TestHidePanelsBySide(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("agent ready", "Sessions", "Changes")

	w.prefix('[')
	w.gone("Sessions")
	w.see("Changes")
	// The agent gets the room of the left panels: 140 less 32 and the border.
	w.line("size")
	w.see("size 37 106")

	w.prefix(']')
	w.gone("Changes")
	// Asking for a panel brings its side back, and only that one.
	w.prefix('g')
	w.see("Changes")
	if strings.Contains(w.tm.String(), "Sessions") {
		t.Errorf("left panels came back with the right ones:\n%s", w.tm.String())
	}
	// With one side on screen, b hides it; again, and both are back.
	w.prefix('b')
	w.gone("Changes")
	w.prefix('b')
	w.see("Sessions", "Changes")
	w.quit()
}

func TestAnimations(t *testing.T) {
	w := newWorkspace(t)
	path := filepath.Join(filepath.Dir(w.dir), "config.toml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	config = []byte(strings.Replace(string(config), "animations = false", "animations = true", 1))
	if err := os.WriteFile(path, config, 0o644); err != nil {
		t.Fatal(err)
	}

	// The chicory grows over the name while the agent starts under it.
	w.launch(140, 40)
	w.see("─ cicoria ", "c i c o r i a", "( @ )")
	w.see("agent ready")

	// A new session lifts off, and a key brings the agent forward.
	w.prefix('c')
	w.see("agent ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.sameTree()
	w.see("session name: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("launching claude-2", "|[]|")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.gone("launching claude-2")
	w.see("claude-2 · claude", "agent ready")

	// A closed session goes in a puff.
	w.prefix('x')
	w.see("close claude-2")
	w.typeText("y")
	w.see("claude-2 closed", "*poof*")
	w.see("claude-1 · claude")

	w.prefix('q')
	w.see("─ ciao ", "c i a o !")
	select {
	case <-w.tm.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("did not quit; screen:\n%s", w.tm.String())
	}
}

// A side that does not fit next to the one on screen stays hidden, and
// leaves the other where it is.
func TestNarrowTerminalKeepsTheSideOnScreen(t *testing.T) {
	w := newWorkspace(t)
	path := filepath.Join(filepath.Dir(w.dir), "config.toml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("left_panel = false\n"), config...), 0o644); err != nil {
		t.Fatal(err)
	}

	// 70 columns have room for the agent and one side, not both.
	w.launch(70, 20)
	w.see("agent ready", "Changes")
	w.prefix('s')
	w.see("too narrow", "Changes")
	if strings.Contains(w.tm.String(), "Sessions") {
		t.Errorf("the left panels are on screen:\n%s", w.tm.String())
	}
	// The agent still has the keys, and its size.
	w.line("size")
	w.see("size 17 42")
	w.quit()
}

// TestCopilot runs a Copilot CLI session: its hooks name themselves, and
// the first of them comes with the first message.
func TestCopilot(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")

	w.prefix('c')
	w.see("agent ›")
	w.typeText("copilot")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("copilot in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.sameTree()
	w.see("session name: copilot-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})

	// It says nothing when it starts: it is ready once its screen is quiet.
	w.see("copilot ready", "copilot-1 · copilot · idle")

	w.line("work")
	w.see("copilot-1 · copilot · working")
	w.line("ask")
	w.see("copilot-1 · copilot · needs input")
	w.line("edit notes.txt")
	w.see("copilot-1 · copilot · working", "? notes.txt")

	// The end of a turn sends what waits in the queue.
	w.queue("next")
	w.see("Queue (1)")
	w.line("stop")
	w.see("got next", "copilot-1 · copilot · working")
	w.line("stop")
	w.see("copilot-1 · copilot · idle")

	// It does not tell what it said, so it cannot be asked a question.
	w.prefix('1')
	w.see("claude-1 · claude · idle")
	w.prefix('k')
	w.see("message for ›", "copilot-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("Send a message", "not supported by copilot")
	w.tm.SendKey(uv.Key{Code: uv.KeyDown})
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("asking is not supported by copilot")
	w.quit()
}

// TestCodex runs a Codex CLI session: the first of its hooks comes with the
// first message, and a patch names the file it wrote.
func TestCodex(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")

	w.prefix('c')
	w.see("agent ›")
	w.typeText("codex")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("codex in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.sameTree()
	w.see("session name: codex-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})

	// It says nothing when it starts: it is ready once its screen is quiet.
	w.see("codex ready", "codex-1 · codex · idle")

	w.line("work")
	w.see("codex-1 · codex · working")
	w.line("ask")
	w.see("codex-1 · codex · needs input")
	w.line("edit notes.txt")
	w.see("codex-1 · codex · working", "? notes.txt")

	// The end of a turn sends what waits in the queue.
	w.queue("next")
	w.see("Queue (1)")
	w.line("stop")
	w.see("got next", "codex-1 · codex · working")
	w.line("stop")
	w.see("codex-1 · codex · idle")
	w.quit()
}

// TestDSH runs a dsh-tui session: it reports its state in OSC 7501, and is
// not asked questions.
func TestDSH(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")

	w.prefix('c')
	w.see("agent ›")
	w.typeText("dsh-tui")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("dsh-tui in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.sameTree()
	w.see("session name: dsh-tui-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("dsh ready", "dsh-tui-1 · dsh-tui · idle")

	w.line("work")
	w.see("dsh-tui-1 · dsh-tui · working")
	w.line("ask")
	w.see("dsh-tui-1 · dsh-tui · needs input")
	w.line("work")
	w.see("dsh-tui-1 · dsh-tui · working")

	// The end of a turn sends what waits in the queue.
	w.queue("next")
	w.see("Queue (1)")
	w.line("stop")
	w.see("got next", "dsh-tui-1 · dsh-tui · working")
	w.line("edit notes.txt")
	w.line("stop")
	w.see("dsh-tui-1 · dsh-tui · idle", "? notes.txt")

	w.line("work")
	w.see("dsh-tui-1 · dsh-tui · working")
	w.line("fail")
	w.see("the turn ended on an error", "dsh-tui-1 · dsh-tui · idle")

	// It does not tell what it said, so it cannot be asked a question.
	w.prefix('1')
	w.see("claude-1 · claude · idle")
	w.prefix('k')
	w.see("message for ›", "dsh-tui-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("Send a message", "not supported by dsh-tui")
	w.tm.SendKey(uv.Key{Code: uv.KeyDown})
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("asking is not supported by dsh-tui")
	w.quit()
}

// TestRealAgent embeds the real Claude Code and checks that its hooks reach
// cicoria. It is a manual check, since it needs a logged-in Claude Code and a
// folder it already trusts: set CICORIA_E2E_REAL to that folder. No prompt is
// sent to the agent.
func TestRealAgent(t *testing.T) {
	dir := os.Getenv("CICORIA_E2E_REAL")
	if dir == "" {
		t.Skip("CICORIA_E2E_REAL not set")
	}
	w := &workspace{t: t, bin: buildBinary(t), dir: dir}

	// The stock configuration, so that "claude" is the real one.
	cmd := exec.Command(w.bin, "-config", filepath.Join(t.TempDir(), "none.toml"), dir)
	cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+t.TempDir())
	tm, err := term.Start(cmd, 150, 40)
	if err != nil {
		t.Fatal(err)
	}
	w.tm = tm
	defer func() { _ = tm.Close() }()

	// The SessionStart hook is what moves the session out of "starting".
	w.see("claude-1 · claude · idle", "Claude Code")
	t.Logf("screen:\n%s", tm.String())
	w.quit()
}

// queue adds messages to the queue of the session on screen.
func (w *workspace) queue(messages ...string) {
	w.t.Helper()
	for _, msg := range messages {
		w.prefix('m')
		w.see("queue for ")
		w.typeText(msg)
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		// One message is asked for at a time.
		w.gone("queue for ")
	}
}

// TestAskSession sends a message from one session to another, with and
// without its answer coming back.
func TestAskSession(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")

	// With one session there is nobody to send to.
	w.prefix('k')
	w.see("there is no other session")

	w.prefix('c')
	w.see("agent ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.sameTree()
	w.see("session name: claude-2")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude-2 · claude · idle")
	w.line("work")
	w.see("claude-2 · claude · working")

	// A question from the first session waits in the queue of the second,
	// which says where it is from.
	w.prefix('1')
	w.see("claude-1 · claude · idle")
	w.prefix('k')
	w.see("message for ›", "claude-2")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("Send a message", "Ask, and get the answer here")
	w.tm.SendKey(uv.Key{Code: uv.KeyDown})
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("ask claude-2:")
	w.line("ping")
	w.see("then tell claude-1 (optional):")
	w.line("carry on")
	w.prefix('2')
	w.see("Queue (1)", "▸ from claude-1: ping")

	// The turn that was going on is not the answer; the one the question
	// starts is.
	w.line("reply early")
	w.see("got ping")
	w.gone("Queue (")
	w.line("work")
	w.line("reply pong")
	w.see("claude-2 answered claude-1")
	w.prefix('1')
	w.see(`got I asked the session "claude-2":`, "got > ping", "got > pong", "got carry on")
	if strings.Contains(w.tm.String(), "early") {
		t.Fatal("the answer of another turn was sent back")
	}

	// A turn that gives way to another message was cut short, and has no
	// answer.
	w.line("stop")
	w.see("claude-1 · claude · idle")
	w.prefix('k')
	w.see("message for ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("Send a message")
	w.tm.SendKey(uv.Key{Code: uv.KeyDown})
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("ask claude-2:")
	w.line("again")
	w.see("then tell claude-1 (optional):")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.prefix('2')
	w.see("got again")
	w.line("work")
	w.line("work")
	w.see("claude-2 did not finish its turn: no answer for claude-1")
	w.line("reply late")
	w.see("claude-2 · claude · idle")
	w.prefix('1')
	w.see("claude-1 · claude · idle")
	if strings.Contains(w.tm.String(), "late") {
		t.Fatal("the answer of a turn that was cut short was sent back")
	}

	// A message that is only sent brings nothing back.
	w.line("stop")
	w.see("claude-1 · claude · idle")
	w.prefix('k')
	w.see("message for ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("Send a message")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("queue for claude-2:")
	w.line("hello")
	w.prefix('2')
	w.see("got hello")
	w.line("reply unasked")
	w.see("claude-2 · claude · idle")
	w.prefix('1')
	w.see("claude-1 · claude · idle")
	if strings.Contains(w.tm.String(), "unasked") {
		t.Fatal("an answer nobody asked for was sent back")
	}
	w.quit()
}

// A click on a session goes to it, and the panels keep following the work
// tree afterwards.
func TestClickOnSession(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle", "working tree clean")
	w.tm.SendMouse(uv.MouseClickEvent{X: 5, Y: 1, Button: uv.MouseLeft})
	w.prefix('1')
	w.line("edit clicked.txt")
	w.see("? clicked.txt", "claude-1 · claude · working")
	// A session left working would be asked about before quitting.
	w.line("stop")
	w.see("claude-1 · claude · idle")
	w.quit()
}

// TestSessionsPanelKeys renames and restarts from the sessions panel: the
// session under the cursor, not the one on screen.
func TestSessionsPanelKeys(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")
	w.newShell()
	w.prefix('s')
	w.typeText("k")
	w.typeText(",")
	w.see("rename session: claude-1")
	w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
	w.line("first-agent")
	w.see("first-agent", "shell-1 · shell")
	w.typeText("r")
	w.see("first-agent is still running")

	// Over a full-screen file the cursor of the panel is not on screen: the
	// commands are for the session the file is shown for.
	w.prefix('/')
	w.see("file ›")
	w.typeText("main")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("file  main.go")
	w.prefix(',')
	w.see("rename session: shell-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
	w.gone("rename session")

	// Closing it asks over the file, and the file goes with the session.
	w.prefix('x')
	w.see("close shell-1", "file  main.go")
	w.typeText("y")
	w.see("first-agent · claude")
	w.gone("file  main.go")
	w.quit()
}

// The agent pane is split in two, and the keys go from one session to the
// other.
func TestSplit(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")

	// With one session there is nothing to show below.
	w.prefix('-')
	w.see("there is no other session")
	w.tm.SendKey(uv.Key{Code: 'a', Mod: uv.ModCtrl})
	w.tm.SendKey(uv.Key{Code: uv.KeyTab})
	w.see("one session on screen")

	w.prefix('c')
	w.see("agent ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.sameTree()
	w.see("session name: claude-2")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude-2 · claude · idle")

	w.prefix('-')
	w.see("show below ›", "claude-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude-2 · claude · idle", "claude-1 · claude · idle")
	// The 39 rows above the status bar are shared: 20 above and 19 below,
	// borders included.
	w.line("size")
	w.see("size 18 74")

	// The keys go to the pane below, and back by the number of the session.
	w.tm.SendKey(uv.Key{Code: 'a', Mod: uv.ModCtrl})
	w.tm.SendKey(uv.Key{Code: uv.KeyTab})
	w.line("size")
	w.see("size 17 74")
	w.line("work")
	w.see("claude-1 · claude · working", "claude-2 · claude · idle")
	w.prefix('2')
	w.line("work")
	w.see("claude-1 · claude · working", "claude-2 · claude · working")

	// Without the side panels the two are still told apart.
	w.prefix('b')
	w.gone("Sessions")
	w.see("claude-1 · claude · working", "claude-2 · claude · working")
	w.line("size")
	w.see("size 18 138")
	w.prefix('b')
	w.see("Sessions")

	// The same command goes back to one pane.
	w.prefix('-')
	w.gone("claude-1 · claude")
	w.line("size")
	w.see("size 37 74")

	// A session that is closed leaves its pane to the other.
	w.prefix('-')
	w.see("show below ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude-1 · claude · working")
	w.tm.SendKey(uv.Key{Code: 'a', Mod: uv.ModCtrl})
	w.tm.SendKey(uv.Key{Code: uv.KeyTab})
	// Closed from a full-screen file, the file goes with it.
	w.openFile("main")
	w.prefix('x')
	w.see("close claude-1 and stop its agent?", "file  main.go")
	w.typeText("y")
	w.gone("claude-1")
	w.gone("file  main.go")
	w.see("claude-2 · claude · working")
	// Quitting asks over the file.
	w.openFile("main")
	w.prefix('q')
	w.see("still working", "file  main.go")
	w.typeText("y")
	select {
	case <-w.tm.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("did not quit; screen:\n%s", w.tm.String())
	}
}

// A terminal that is too short for two panes keeps one.
func TestSplitNeedsRoom(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 12)
	w.see("claude-1 · claude · idle")
	w.prefix('c')
	w.see("agent ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.sameTree()
	w.see("session name: claude-2")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude-2 · claude · idle")
	w.prefix('-')
	w.see("show below ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("the terminal is too short for two sessions")
	w.quit()
}

func TestQueue(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")

	// To an idle agent the message goes at once. It counts as working from
	// then on, until it says that its turn is over.
	w.queue("one")
	w.see("got one", "claude-1 · claude · working")
	w.gone("Queue (")

	// While the agent works, messages wait; each end of turn sends one.
	w.queue("two", "three")
	w.see("Queue (2)", "▸ two", "three", "⋯2", "queue 2")
	if strings.Contains(w.tm.String(), "got two") {
		t.Fatal("a message was sent while the agent was working")
	}
	w.line("stop")
	w.see("got two", "Queue (1)", "▸ three")
	if strings.Contains(w.tm.String(), "got three") {
		t.Fatal("two messages were sent for one end of turn")
	}
	w.line("stop")
	w.see("got three")
	w.gone("Queue (")

	// Nothing is sent to an agent that waits for a permission.
	w.queue("four")
	w.line("ask")
	w.see("claude-1 · claude · needs input", "Queue (1)")
	if strings.Contains(w.tm.String(), "got four") {
		t.Fatal("a message was sent to an agent that needs input")
	}
	w.line("stop")
	w.see("got four")

	// A paused queue holds its messages through the end of a turn, and
	// sends when it is released.
	w.queue("five")
	w.prefix('u')
	w.typeText("p")
	w.see("Queue (1) · paused", "queue 1 paused")
	w.typeText("q") // leaves the panel
	w.line("stop")
	w.see("claude-1 · claude · idle")
	if strings.Contains(w.tm.String(), "got five") {
		t.Fatal("a paused queue sent a message")
	}
	w.prefix('u')
	w.typeText("p")
	w.see("got five")
	w.gone("Queue (")
	w.line("stop")
	w.see("claude-1 · claude · idle")

	// Messages can be reordered and deleted before they go.
	w.line("work")
	w.see("claude-1 · claude · working")
	w.queue("six", "seven", "eight")
	w.see("Queue (3)", "▸ six")
	w.prefix('u')
	w.typeText("K") // already first: stays
	w.typeText("J") // six goes below seven
	w.see("▸ seven")
	w.typeText("x") // deletes six, which the cursor followed
	w.see("Queue (2)", "▸ seven", "eight")
	w.gone("six")
	w.typeText("d") // deletes nothing: d is for diffs
	w.typeText("m") // adds, as ctrl+a m does
	w.see("queue for ")
	w.line("nine")
	w.see("Queue (3)", "nine")
	w.typeText("q")
	w.line("stop")
	w.see("got seven")
	w.line("stop")
	w.see("got eight")
	w.line("stop")
	w.see("got nine")
	w.line("stop")
	w.see("claude-1 · claude · idle")

	// An agent that does not report its status gets a message only when
	// asked to. The message prints 42x when the shell runs it.
	w.prefix('c')
	w.see("agent ›")
	w.typeText("shell")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("shell in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("session name: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("shell-1 · shell")
	w.queue("echo $((6*7))x")
	w.see("Queue (1) · manual")
	time.Sleep(2 * time.Second) // long enough for the shell to look idle
	if strings.Contains(w.tm.String(), "42x") {
		t.Fatal("a message was sent unasked to an agent that does not report its status")
	}
	w.prefix('u')
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("42x")
	w.gone("Queue (")

	// A queue left behind is restored, held back.
	w.prefix('1')
	w.line("work")
	w.see("claude-1 · claude · working")
	w.queue("later")
	w.see("Queue (1)")
	w.prefix('q')
	w.see("still working")
	w.typeText("y")
	select {
	case <-w.tm.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("did not quit; screen:\n%s", w.tm.String())
	}
	w.launch(140, 40)
	w.see("claude-1 · claude · idle", "Queue (1) · paused", "▸ later")
	if strings.Contains(w.tm.String(), "got later") {
		t.Fatal("a restored queue sent a message by itself")
	}
	w.prefix('u')
	w.typeText("p")
	w.see("got later")
}

// TestSessionsPanelScrolls keeps the cursor of a list too long for its
// panel in sight, and a click picks the session shown.
func TestSessionsPanelScrolls(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 14)
	w.see("claude-1 · claude · idle")
	for i := 1; i <= 4; i++ {
		w.prefix('c')
		w.see("agent ›")
		w.typeText("shell")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("shell in directory: ")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see(fmt.Sprintf("session name: shell-%d", i))
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see(fmt.Sprintf("shell-%d · shell", i))
	}
	// Four rows: the panel follows the session on screen, the last one.
	w.gone("claude-1")
	w.prefix('s')
	w.typeText("kkkk")
	w.see("claude-1")
	x, y := w.at("shell-2")
	w.tm.SendMouse(uv.MouseClickEvent{X: x, Y: y, Button: uv.MouseLeft})
	w.see("shell-2 · shell")
	w.quit()
}

// TestHelpScrolls scrolls a help screen longer than the terminal, and
// closes it with any other key.
func TestHelpScrolls(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 20)
	w.see("claude-1 · claude · idle")
	w.prefix('?')
	w.see("starts a command:")
	w.gone("a note is a remark")
	w.typeText("G")
	w.see("a note is a remark", "message with the file, the lines")
	w.gone("starts a command:")
	w.typeText("g")
	w.see("starts a command:", "any other key closes")
	x, y := w.at("starts a command:")
	w.tm.SendMouse(uv.MouseWheelEvent{X: x, Y: y, Button: uv.MouseWheelDown})
	w.gone("starts a command:")
	w.typeText("g")
	w.see("starts a command:")
	w.typeText("jj") // past the blank line and the heading
	w.gone("starts a command:")
	w.typeText("z")
	w.see("claude-1 · claude · idle")
	w.gone("any other key closes")
	w.quit()
}

// TestKeptCommandsInView restarts, queues and reviews from a full-screen
// file, which stays on screen or gives way to the diff.
func TestKeptCommandsInView(t *testing.T) {
	w := newWorkspace(t)
	w.set("close_on_exit = false")
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")
	w.line("edit kept.txt")
	w.see("claude-1 · claude · working")
	w.line("stop")
	w.see("claude-1 · claude · idle")

	w.newShell()
	w.line("exit")
	w.see("shell-1 exited")
	w.openFile("main")
	w.prefix('r')
	w.see("restarting shell-1", "file  main.go")
	w.typeText("q")
	w.gone("file  main.go")
	w.gone("exited")

	// To an idle agent a message queued from the file goes at once.
	w.prefix('1')
	w.see("claude-1 · claude · idle")
	w.openFile("main")
	w.prefix('m')
	w.see("queue for claude-1:")
	w.line("now")
	w.see("sent to claude-1", "file  main.go")
	w.typeText("q")
	w.see("got now")
	w.line("stop")
	w.see("claude-1 · claude · idle")

	w.line("work")
	w.see("claude-1 · claude · working")
	w.openFile("main")
	w.prefix('m')
	w.see("queue for claude-1:")
	w.line("later")
	w.see("queued for claude-1", "file  main.go")

	w.prefix('d')
	w.see("diff  kept.txt")
	w.typeText("q")
	w.line("stop")
	w.see("got later")
	w.line("stop")
	w.see("claude-1 · claude · idle")
	w.quit()
}

// TestPrefixInView runs commands from a full-screen file: help and the
// palettes open over it and go back to it, a reply keeps the file on screen,
// and the commands that show the workspace leave it.
func TestPrefixInView(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")
	w.prefix('/')
	w.see("file ›")
	w.typeText("main")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("file  main.go")

	w.prefix('?')
	w.see("starts a command:")
	w.typeText("z")
	w.see("file  main.go")
	w.gone("starts a command:")

	w.prefix(' ')
	w.typeText("find")
	// The palette is drawn over the file, whose status stays below.
	w.see("Find a file by name", "file  main.go", "esc back")
	w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
	w.see("file  main.go")
	w.gone("Find a file by name")

	// A command picked in the palette runs as from the prefix.
	w.prefix(' ')
	w.typeText("find a file")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("file ›")
	w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
	w.see("file  main.go")
	w.gone("file ›")

	// A command that only replies, or asks for a line, keeps the file on
	// screen.
	w.prefix('a')
	w.see("no session needs input", "file  main.go")
	w.prefix(',')
	w.see("rename session: claude-1", "file  main.go")
	w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
	w.gone("rename session")
	w.see("file  main.go")

	// Review from here changes what the changes panel counts: it is shown.
	w.prefix('h')
	w.see("counted from here", "Sessions")
	w.prefix('/')
	w.see("file ›")
	w.typeText("main")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("file  main.go")

	// The prefix pressed twice goes to the agent, which is shown first.
	w.tm.SendKey(uv.Key{Code: 'a', Mod: uv.ModCtrl})
	w.tm.SendKey(uv.Key{Code: 'a', Mod: uv.ModCtrl})
	w.see("Sessions")
	w.quit()
}

// TestClickInScrolledQueue clicks a message of a queue too long for its
// panel, scrolled down to the last one.
func TestClickInScrolledQueue(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 20)
	w.see("claude-1 · claude · idle")
	w.line("work")
	w.see("claude-1 · claude · working")
	w.queue("msg-a", "msg-b", "msg-c", "msg-d", "msg-e", "msg-f")
	w.see("Queue (6)")
	w.prefix('u')
	w.see("msg-d")
	w.gone("msg-e")

	// The bottom border is no message: the cursor stays on the first.
	x, y := w.at("msg-d")
	w.tm.SendMouse(uv.MouseClickEvent{X: x, Y: y + 1, Button: uv.MouseLeft})
	w.typeText("x")
	w.see("Queue (5)", "msg-e")
	w.gone("msg-a")

	// Scrolled down to the last message, a click picks the message shown.
	w.typeText("jjjj")
	w.see("msg-f")
	w.gone("msg-b")
	x, y = w.at("msg-c")
	w.tm.SendMouse(uv.MouseClickEvent{X: x, Y: y, Button: uv.MouseLeft})
	w.typeText("x")
	w.see("Queue (4)")
	w.gone("msg-c")

	// The wheel moves the cursor: up to the first message.
	x, y = w.at("msg-d")
	w.tm.SendMouse(uv.MouseWheelEvent{X: x, Y: y, Button: uv.MouseWheelUp})
	w.typeText("x")
	w.see("Queue (3)", "msg-d")
	w.gone("msg-b")
	w.typeText("p")
	w.typeText("q")
	w.line("stop")
	w.see("claude-1 · claude · idle")
	w.quit()
}

// A session created where another one works can have a git worktree of its
// own, which is offered for removal when the session is closed.
func TestWorktree(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")
	tree := filepath.Join(w.dir+".worktrees", "aider-1")
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// Of the files git ignores, the ones the include file names go into a
	// worktree.
	for name, content := range map[string]string{".gitignore": ".env\n*.key\n", ".worktreeinclude": ".env\n", ".env": "SECRET=1\n", "local.key": "x\n"} {
		if err := os.WriteFile(filepath.Join(w.dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git(w.dir, "add", "-A")
	git(w.dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "include")
	head := git(w.dir, "rev-parse", "--short", "HEAD")

	create := func() {
		t.Helper()
		w.prefix('c')
		w.see("agent ›")
		w.typeText("aider")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("aider in directory: ")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("claude-1 already works in this repository: give this session a worktree of its own?")
		w.typeText("y")
		w.see("session name: aider-1")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		// It works there, on the commit of the project and on no branch.
		w.see("aider-1 · aider", "project.worktrees/aider-1", head)
	}
	create()
	if _, err := os.Stat(filepath.Join(tree, "main.go")); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(tree, ".env")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf(".env in the worktree: %v, %v", st, err)
	}
	if _, err := os.Stat(filepath.Join(tree, "local.key")); err == nil {
		t.Error("a file the include file does not name is in the worktree")
	}

	// What is changed there is not a change of the first session.
	w.line("echo draft > draft.txt")
	w.see("Changes (1)")
	w.prefix('1')
	w.see("claude-1 · claude · idle")
	w.gone("draft.txt")

	// The worktree comes back with the session.
	w.quit()
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")
	w.prefix('2')
	w.see("aider-1 · aider", head)

	// One with work that is not committed outlives its session, unless it
	// is removed anyway.
	w.prefix('x')
	w.see("close aider-1 and stop its agent?")
	w.typeText("y")
	w.see("remove the worktree aider-1 anyway? it has changes that are not committed, lost with it")
	w.typeText("n")
	w.see("worktree kept at", "it has changes that are not committed")
	if _, err := os.Stat(tree); err != nil {
		t.Fatal(err)
	}

	// Its name is taken: another one is offered, and no session is made on
	// top of it.
	w.prefix('c')
	w.see("agent ›")
	w.typeText("aider")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("aider in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("a worktree of its own?")
	w.typeText("y")
	w.see("session name: aider-2")
	w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
	w.typeText("aider-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("already exists")
	w.gone("aider-1 · aider")

	// A clean one is removed when its session is closed, and no branch is
	// made or left behind.
	git(w.dir, "worktree", "remove", "--force", tree)
	create()
	w.prefix('x')
	w.see("close aider-1 and stop its agent?")
	w.typeText("y")
	w.see("remove the worktree")
	w.typeText("y")
	w.see("removed the worktree")
	if _, err := os.Stat(tree); err == nil {
		t.Error("the worktree is still there")
	}
	if got := git(w.dir, "branch", "--list"); strings.Count(got, "\n") != 0 {
		t.Errorf("branches: %q", got)
	}

	// One whose commits are on no branch outlives its session, so that they
	// are not lost with it.
	create()
	if err := os.WriteFile(filepath.Join(tree, "work.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(tree, "add", "-A")
	git(tree, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "work")
	w.prefix('x')
	w.see("close aider-1 and stop its agent?")
	w.typeText("y")
	w.see("remove the worktree aider-1 anyway? it has commits that are on no branch, lost with it")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("worktree kept at", "it has commits that are on no branch")
	if _, err := os.Stat(tree); err != nil {
		t.Fatal(err)
	}
	w.quit()
}

// A worktree of a repository the settings give a setup for gets a shell
// session that runs it, next to the agent. One that works closes, however
// soon; one that fails stays as a shell in the worktree.
func TestWorktreeSetup(t *testing.T) {
	w := newWorkspace(t)
	w.set("close_on_exit = false")
	home := filepath.Dir(w.dir)
	// The setup fails once there is a file named fail next to the project.
	script := "test -e ../../fail && exit 3; echo ok > setup.txt"
	f, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "\n[[worktree]]\nrepo = %q\nsetup = [\"sh\", \"-c\", %q]\n", w.dir, script)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")

	create := func(name string) {
		t.Helper()
		w.prefix('c')
		w.see("agent ›")
		w.typeText("aider")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("aider in directory: ")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("a worktree of its own?")
		w.typeText("y")
		w.see("session name: ")
		w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
		w.typeText(name)
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see(name + " · aider")
	}

	create("first")
	w.see("first-setup exited")
	w.gone("first-setup")
	tree := filepath.Join(w.dir+".worktrees", "first")
	if out, err := os.ReadFile(filepath.Join(tree, "setup.txt")); err != nil || string(out) != "ok\n" {
		t.Errorf("setup.txt = %q, %v", out, err)
	}

	if err := os.WriteFile(filepath.Join(home, "fail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	create("second")
	w.see("second-setup")
	w.prefix('4')
	w.see("cicoria: the setup failed with status 3; this shell is in the worktree")
	w.line("pwd")
	w.see("project.worktrees/second")
	w.quit()
}

// Each session has ports of its own, kept across restarts, which the setup
// of its worktree shares. The teardown runs before a worktree is removed,
// and one that fails keeps it. A setup that failed closes with its session.
func TestWorktreePorts(t *testing.T) {
	w := newWorkspace(t)
	home := filepath.Dir(w.dir)
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	base := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	if base+10 > 65535 {
		base -= 10
	}
	w.set(fmt.Sprintf("port_base = %d\nports_per_session = 2", base))
	// Out of the worktree, which a file it does not ignore would keep.
	setup := "test -e ../../setupfail && exit 3; echo $CICORIA_PORT > ../../port.txt"
	down := "test -e ../../fail && { echo containers still up; exit 4; }; pwd > ../../torn.txt"
	f, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "\n[[worktree]]\nrepo = %q\nsetup = [\"sh\", \"-c\", %q]\nteardown = [\"sh\", \"-c\", %q]\n", w.dir, setup, down)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")

	// claude-1 has the first two ports, so a new session has the next.
	port := fmt.Sprintf("port=%d", base+2)
	create := func(name string) string {
		t.Helper()
		w.prefix('c')
		w.see("agent ›")
		w.typeText("aider")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("aider in directory: ")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("a worktree of its own?")
		w.typeText("y")
		w.see("session name: ")
		w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
		w.typeText(name)
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see(name + " · aider")
		w.see(name + "-setup exited")
		w.gone(name + "-setup")
		tree := filepath.Join(w.dir+".worktrees", name)
		if out, err := os.ReadFile(filepath.Join(home, "port.txt")); err != nil || "port="+strings.TrimSpace(string(out)) != port {
			t.Errorf("the setup had port %q, %v; want %s", out, err, port)
		}
		w.line("echo port=$((CICORIA_PORT))")
		w.see(port)
		return tree
	}
	closeIt := func(name string) {
		t.Helper()
		w.prefix('x')
		w.see("close " + name + " and stop its agent?")
		w.typeText("y")
		w.see("remove the worktree")
		w.typeText("y")
	}

	tree := create("first")
	// A restart keeps the ports of a session.
	w.quit()
	w.launch(140, 40)
	w.see("first · aider")
	w.prefix('2')
	w.line("clear; echo port=$((CICORIA_PORT))")
	w.see(port)
	closeIt("first")
	w.see("removed the worktree")
	if out, err := os.ReadFile(filepath.Join(home, "torn.txt")); err != nil || strings.TrimSpace(string(out)) != tree {
		t.Errorf("the teardown ran in %q, %v; want %s", out, err, tree)
	}

	// The ports of a closed session are free again. A teardown that fails
	// keeps the worktree.
	if err := os.WriteFile(filepath.Join(home, "fail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	tree = create("second")
	closeIt("second")
	w.see("open a shell in the worktree second? it is kept: its teardown failed: exit status 4: containers still up")
	w.typeText("n")
	w.see("worktree kept at", "its teardown failed: exit status 4: containers still up")
	if _, err := os.Stat(tree); err != nil {
		t.Error(err)
	}

	// A setup that failed stays as a shell in the worktree, which does not
	// keep the worktree once its session closes: the shell goes with it.
	if err := os.Remove(filepath.Join(home, "fail")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "setupfail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w.prefix('c')
	w.see("agent ›")
	w.typeText("aider")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("aider in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("a worktree of its own?")
	w.typeText("y")
	w.see("session name: ")
	w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
	w.typeText("third")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("third · aider", "third-setup")
	w.prefix('x')
	w.see("close third and stop its agent and the setup of its worktree?")
	w.typeText("y")
	w.see("remove the worktree")
	w.typeText("y")
	w.see("removed the worktree")
	w.gone("third-setup")
	w.quit()
}

// With worktree_dir set, worktrees go there, under the name of their
// repository. The list of worktrees tells which can go, and acts on one.
func TestOldWorktrees(t *testing.T) {
	w := newWorkspace(t)
	trees := filepath.Join(filepath.Dir(w.dir), "trees")
	w.set(fmt.Sprintf("worktree_dir = %q", trees))
	w.launch(160, 40)
	w.see("claude-1 · claude · idle")

	create := func(name string) {
		t.Helper()
		w.prefix('c')
		w.see("agent ›")
		w.typeText("aider")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("aider in directory: ")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("a worktree of its own?")
		w.typeText("y")
		w.see("session name: ")
		w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
		w.typeText(name)
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see(name+" · aider", "trees/project/"+name)
	}

	// One a session works in, one with work not committed, and one that
	// can go.
	create("busy")
	create("dirty")
	w.line("echo x > x.txt")
	w.see("Changes (1)")
	w.prefix('x')
	w.see("close dirty and stop its agent?")
	w.typeText("y")
	w.see("remove the worktree dirty anyway?")
	w.typeText("n")
	w.see("worktree kept at")
	create("spare")
	w.prefix('x')
	w.see("close spare and stop its agent?")
	w.typeText("y")
	w.see("remove the worktree")
	w.typeText("n")
	w.gone("remove the worktree")

	w.prefix('o')
	w.see("worktree ›", "spare can be removed", "dirty kept: has changes that are not committed", "busy busy works there")
	w.typeText("spare")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("spare ›", "New session there", "Shell there", "Remove")
	w.typeText("Remove")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("remove the worktree")
	w.typeText("y")
	w.see("removed the worktree")
	if _, err := os.Stat(filepath.Join(trees, "project", "spare")); err == nil {
		t.Error("the worktree is still there")
	}

	// One a session works in can be gone to, not removed.
	w.prefix('o')
	w.see("worktree ›")
	w.gone("spare")
	w.typeText("busy")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("busy ›", "Go to busy")
	w.gone("Remove")
	w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
	w.gone("busy ›")

	// One kept for its work is removed only anyway, once that is said.
	w.prefix('o')
	w.see("worktree ›")
	w.typeText("dirty")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("dirty ›", "Remove anyway", "has changes that are not committed, lost with it")
	w.typeText("anyway")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("remove the worktree dirty anyway?")
	w.typeText("n")
	w.see("worktree kept at", "it has changes that are not committed")
	if _, err := os.Stat(filepath.Join(trees, "project", "dirty")); err != nil {
		t.Error(err)
	}
	w.quit()
}

// A worktree its session leaves with work in it can be removed anyway once
// its agent has ended, and one with files that cannot be deleted is offered
// a shell there.
func TestWorktreeKeptOnClose(t *testing.T) {
	w := newWorkspace(t)
	w.launch(160, 40)
	w.see("claude-1 · claude · idle")
	newTree := func(name string) string {
		t.Helper()
		w.prefix('c')
		w.see("agent ›")
		w.typeText("claude")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("claude in directory: ")
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("give this session a worktree of its own?")
		w.typeText("y")
		w.see("session name: ")
		w.tm.SendKey(uv.Key{Code: 'u', Mod: uv.ModCtrl})
		w.typeText(name)
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see(name+" · claude · idle", "project.worktrees/"+name)
		return filepath.Join(w.dir+".worktrees", name)
	}

	// Work that is not committed goes with it, once that is said.
	tree := newTree("work")
	if err := os.WriteFile(filepath.Join(tree, "work.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.prefix('x')
	w.see("close work and stop its agent?")
	w.typeText("y")
	w.see("remove the worktree work anyway? it has changes that are not committed, lost with it")
	w.typeText("y")
	w.see("removed the worktree")
	if _, err := os.Stat(tree); err == nil {
		t.Error("the worktree is still there")
	}

	// Removing it anyway would not delete a file that cannot be: a shell
	// there can.
	tree = newTree("locked")
	locked := filepath.Join(tree, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if err := os.WriteFile(filepath.Join(w.dir, ".git", "info", "exclude"), []byte("locked/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.prefix('x')
	w.see("close locked and stop its agent?")
	w.typeText("y")
	w.see("open a shell in the worktree locked? it is kept: it has files you cannot delete")
	w.typeText("y")
	w.see("session name: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("· shell", "project.worktrees/locked")
	w.quit()
}

// Enter answers a question with no, which is what it offers.
func TestWorktreeTurnedDownWithEnter(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")

	w.prefix('c')
	w.see("agent ›")
	w.typeText("aider")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("aider in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("a worktree of its own?")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("session name: aider-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("aider-1 · aider", "their changes will be mixed")
	if _, err := os.Stat(w.dir + ".worktrees"); err == nil {
		t.Error("a worktree was made")
	}

	// A question with nothing to do on no is only put away.
	w.prefix('x')
	w.see("close aider-1 and stop its agent?")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.gone("close aider-1 and stop its agent?")
	w.see("aider-1 · aider")
	w.quit()
}

// A shell is a way to run a command, not a session at work: it is neither
// offered a worktree nor a reason to offer one.
func TestShellIsNotAtWork(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")
	w.newShell()
	w.gone("their changes will be mixed")

	w.prefix('1')
	w.see("claude-1 · claude · idle")
	w.prefix('x')
	w.see("close claude-1 and stop its agent?")
	w.typeText("y")
	w.gone("claude-1")

	w.prefix('c')
	w.see("agent ›")
	w.typeText("aider")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("aider in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("session name: aider-1")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("aider-1 · aider")
	w.gone("their changes will be mixed")
	w.quit()
}

// TestWebCockpit opens the web cockpit, follows a session from a client
// that opened its link, and directs the agent from there.
func TestWebCockpit(t *testing.T) {
	w := newWorkspace(t)
	w.set(`web_address = "127.0.0.1:0"`)
	w.launch(160, 50)
	w.see("claude-1 · claude · idle")

	w.prefix('v')
	w.see("Web cockpit", "[x]", "only this machine can open it", "http://127.0.0.1:")
	link := regexp.MustCompile(`http://127\.0\.0\.1:\d+/\?t=[0-9a-f]{32}`).FindString(w.tm.String())
	if link == "" {
		t.Fatalf("no link on the screen:\n%s", w.tm.String())
	}
	w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
	w.gone("Web cockpit")
	w.see("↗", "web")

	u, _ := url.Parse(link)
	base, token := "http://"+u.Host, u.Query().Get("t")

	events, err := http.Get(base + "/events?t=" + token)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = events.Body.Close() }()
	stream := bufio.NewScanner(events.Body)
	stream.Buffer(nil, 1<<20)
	var id string
	// snapshot waits for an event that has every one of the texts.
	snapshot := func(wants ...string) string {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) && stream.Scan() {
			data, ok := strings.CutPrefix(stream.Text(), "data: ")
			if !ok {
				continue
			}
			if id == "" {
				id = regexp.MustCompile(`"id":"([^"]+)"`).FindStringSubmatch(data)[1]
			}
			found := true
			for _, want := range wants {
				found = found && strings.Contains(data, want)
			}
			if found {
				return data
			}
		}
		t.Fatalf("no event had %q", wants)
		return ""
	}
	ask := func(kind, body string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, base+"/api/sessions/"+id+"/"+kind, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		return r.StatusCode
	}
	post := func(kind, body string) {
		t.Helper()
		if code := ask(kind, body); code != http.StatusNoContent {
			t.Fatalf("%s: %d", kind, code)
		}
	}
	snapshot(`"name":"claude-1"`, `"status":"idle"`)

	// A message queued from the web goes to the idle agent at once.
	post("queue", `{"text":"hello web"}`)
	w.see("got hello web", "from the web: a message queued for claude-1")
	snapshot(`"status":"working"`)

	// What the agent says at the end of its turn reaches the page.
	post("send", `{"text":"reply all-done"}`)
	snapshot(`"answer":"all-done"`, `"status":"idle"`)

	// A question drawn as a menu is answered with one of its choices, and
	// only if it is still the one on the screen.
	w.line("menu")
	snapshot(`"status":"needs input"`, `"lane":"needs"`, `"question":"May I run Bash?"`, `"tool":{"name":"Bash","detail":"rm build"}`,
		`"prompt":"Do you want to proceed?"`, `"choices":["Yes","No, and tell me what to do"]`)
	if code := ask("choose", `{"text":"Maybe","index":1}`); code != http.StatusConflict {
		t.Errorf("a choice not on the screen: %d", code)
	}
	// A message typed into the menu could pick a choice: it waits for the
	// answer.
	if code := ask("send", `{"text":"hello"}`); code != http.StatusConflict {
		t.Errorf("send while a menu is on the screen: %d", code)
	}
	post("choose", `{"text":"No, and tell me what to do","index":1}`)
	w.see("answer ^[[B")
	snapshot(`"status":"working"`)
	w.line("stop")
	snapshot(`"status":"idle"`)

	// A session shared to watch takes no message at once, nor keys: only
	// what is queued.
	w.prefix('v')
	w.see("Web cockpit")
	w.typeText("w")
	w.see("[w]")
	snapshot(`"control":false`)
	if code := ask("send", `{"text":"hello"}`); code != http.StatusForbidden {
		t.Errorf("send while watching: %d", code)
	}
	if code := ask("interrupt", ``); code != http.StatusForbidden {
		t.Errorf("interrupt while watching: %d", code)
	}

	// A queued message can be taken back from the page.
	w.typeText("q")
	w.gone("Web cockpit")
	// Nothing is sent to an agent that needs input, so the message waits.
	w.line("ask")
	snapshot(`"status":"needs input"`)
	post("queue", `{"text":"later please"}`)
	snapshot(`"queue":["later please"]`)
	post("unqueue", `{"text":"later please","index":0}`)
	snapshot(`"queue":[]`)
	w.see("taken back from claude-1")

	// Stopping the cockpit takes the link with it.
	w.prefix('v')
	w.see("Web cockpit")
	w.typeText("x")
	w.see("stopped the web cockpit")
	if r, err := http.Get(base + "/"); err == nil {
		_ = r.Body.Close()
		t.Errorf("the cockpit still answers: %s", r.Status)
	}
}

// TestBoard writes cards in the backlog, starts one as a session, and shows
// the sessions in the columns of what they need.
func TestBoard(t *testing.T) {
	w := newWorkspace(t)
	// The editor writes in the card what the test put in next.txt.
	next := filepath.Join(filepath.Dir(w.dir), "next.txt")
	editor := filepath.Join(filepath.Dir(w.dir), "editor.sh")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\ncat "+next+" > \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.env = append(w.env, "VISUAL="+editor)
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(next, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")

	w.prefix('0')
	w.see("Backlog (0)", "c writes a card", "○ Settled (1)", "claude-1")

	// A card is written in the editor: its title, then its prompt.
	write("Write the docs!\n\nhello from-card\n")
	w.typeText("c")
	w.see("Backlog (1)", "□ Write the docs!", "hello from-card")
	write("Second card\n")
	w.typeText("c")
	w.see("Backlog (2)", "□ Second card")
	// Emptied, a card is kept as it was.
	write("")
	w.typeText("e")
	w.see("kept as it was", "□ Second card")
	// The order is the user's.
	above := func(a, b string) bool {
		_, ya := w.at(a)
		_, yb := w.at(b)
		return ya < yb
	}
	order := func(first, second string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !above(first, second) {
			if time.Now().After(deadline) {
				t.Fatalf("%q never came above %q:\n%s", first, second, w.tm.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	w.typeText("K")
	order("Second card", "Write the docs!")
	w.typeText("J")
	order("Write the docs!", "Second card")
	w.typeText("g")

	// The backlog comes back with the workspace, and nothing starts by
	// itself.
	w.typeText("q")
	w.quit()
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")
	w.prefix('0')
	w.see("Backlog (2)", "□ Write the docs!", "□ Second card")
	if strings.Count(w.tm.String(), "claude") > 2 {
		t.Fatalf("a session was started from a card:\n%s", w.tm.String())
	}

	// Started, a card becomes a session, named after it, whose agent gets
	// its prompt once it says it is ready.
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("agent for Write the docs! ›")
	w.typeText("claude")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	// For a card, enter takes the worktree.
	w.see("claude-1 already works in this repository: give this session a worktree of its own? [Y/n]")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("session name: write-the-docs")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	// The board stays, the card left the backlog, and the cursor is on its
	// session, at work.
	w.see("started write-the-docs", "Backlog (1)", "● Working (1)", "write-the-docs", "claude · wt", "○ Settled (1)")
	w.gone("□ Write the docs!")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("write-the-docs · claude", "orktrees/write-the-docs", "got hello from-card")

	// A session that asks for something needs the user; one that ended its
	// turn while the user was away is to review.
	w.line("ask")
	w.see("write-the-docs · claude · needs input")
	w.prefix('0')
	w.see("▲ Needs you (1)", "1 wait for you")
	w.prefix('1')
	w.line("edit notes.txt")
	w.line("stop")
	w.see("claude-1 · claude · idle", "notes.txt")
	w.prefix('0')
	w.see("✓ To review (1)", "1 file", "▲ Needs you (1)", "2 wait for you")

	// space shows the end of its screen over the board.
	w.typeText(" ")
	w.see("write-the-docs · claude · any key closes", "got hello from-card")
	w.typeText("j")
	w.gone("any key closes")

	// enter goes to the session under the cursor, which starts on what
	// needs the user.
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("write-the-docs · claude · needs input")
	w.gone("Backlog (")

	// A card goes when the user says so.
	w.prefix('0')
	w.typeText("h")
	w.typeText("x")
	w.see("delete the card Second card?")
	w.typeText("y")
	w.see("Backlog (0)")
	w.prefix('0')
	w.gone("Backlog (")
}

// TestBoardNarrow shows the columns of a narrow board one under the other.
func TestBoardNarrow(t *testing.T) {
	w := newWorkspace(t)
	w.launch(80, 24)
	w.see("agent ready")
	// The board is opened once the agent is idle: had it stopped while the
	// board was open, it would be waiting to be reviewed.
	w.title("claude-1 · idle · cicoria")
	w.prefix('0')
	w.see("── Backlog (0)", "── ○ Settled (1)", "○ claude-1")
	if strings.Contains(w.tm.String(), "Working (") {
		t.Fatalf("an empty column is listed:\n%s", w.tm.String())
	}
	// The lanes that are not listed are skipped: from the backlog, the next
	// one is the session's.
	w.see("h/l column · c new card")
	w.typeText("l")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.gone("── Backlog")
}

// TestBoardCardForQuietAgent starts a card with an agent that says nothing
// when it starts: it gets the prompt once its screen is quiet.
func TestBoardCardForQuietAgent(t *testing.T) {
	w := newWorkspace(t)
	editor := filepath.Join(filepath.Dir(w.dir), "editor.sh")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\nprintf 'quiet\\n\\nhowdy partner\\n' > \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.env = append(w.env, "VISUAL="+editor)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")
	w.prefix('0')
	w.typeText("c")
	w.see("□ quiet", "howdy partner")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("agent for quiet ›")
	w.typeText("copilot")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("copilot in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("give this session a worktree of its own?")
	w.typeText("n")
	w.see("session name: quiet")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("started quiet", "● Working (1)")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("copilot ready", "got howdy")
}

// TestBoardCardGivenUp gives up on starting a card at each step, which
// keeps it, then starts it with an agent that cannot start: its session
// keeps the prompt, and needs the user.
func TestBoardCardGivenUp(t *testing.T) {
	w := newWorkspace(t)
	editor := filepath.Join(filepath.Dir(w.dir), "editor.sh")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\nprintf 'keep me\\n' > \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.env = append(w.env, "VISUAL="+editor)
	config := filepath.Join(filepath.Dir(w.dir), "config.toml")
	f, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0)
	if err == nil {
		_, err = f.WriteString("\n[agents.broken]\ncommand = [\"" + filepath.Join(w.dir, "no-such-agent") + "\"]\n")
		_ = f.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")
	w.prefix('0')
	w.typeText("c")
	w.see("Backlog (1)", "□ keep me")
	// What was asked goes, before the next key: esc and enter close
	// together read as alt+enter.
	esc := func(asked string) {
		t.Helper()
		w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
		w.gone(asked)
		w.see("Backlog (1)", "□ keep me")
	}
	pick := func(agent string) {
		t.Helper()
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see("agent for keep me ›")
		w.typeText(agent)
		w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
		w.see(agent + " in directory: ")
	}

	// At the agent, the directory, the worktree question and the name.
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("agent for keep me ›")
	esc("agent for keep me ›")
	pick("claude")
	esc("claude in directory: ")
	pick("claude")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("give this session a worktree of its own?")
	esc("give this session a worktree of its own?")
	pick("claude")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("give this session a worktree of its own?")
	w.typeText("n")
	w.see("session name: keep-me")
	esc("session name: keep-me")

	pick("broken")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("give this session a worktree of its own?")
	w.typeText("n")
	w.see("session name: keep-me")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("Backlog (0)", "▲ Needs you (1)", "keep-me", "⋯1", "could not start")
}

// TestBoardCardAlone offers the session of a card a worktree even when no
// other session works in the repository.
func TestBoardCardAlone(t *testing.T) {
	w := newWorkspace(t)
	editor := filepath.Join(filepath.Dir(w.dir), "editor.sh")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\nprintf 'alone\\n' > \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.env = append(w.env, "VISUAL="+editor)
	w.launch(140, 40)
	w.see("claude-1 · claude · idle")
	w.prefix('x')
	w.see("close claude-1 and stop its agent?")
	w.typeText("y")
	w.see("no sessions")

	w.prefix('0')
	w.typeText("c")
	w.see("□ alone")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("agent for alone ›")
	w.typeText("claude")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("claude in directory: ")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("give this session a worktree of its own? [Y/n]")
	if strings.Contains(w.tm.String(), "already works") {
		t.Fatalf("no session works in the repository:\n%s", w.tm.String())
	}
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("session name: alone")
	w.tm.SendKey(uv.Key{Code: uv.KeyEnter})
	w.see("started alone", "claude · wt")
	if _, err := os.Stat(filepath.Join(w.dir+".worktrees", "alone", "main.go")); err != nil {
		t.Fatal(err)
	}
}

// The run box runs a command in the session's directory, tells how it
// ended, shows its output, and offers it again.
func TestRunBox(t *testing.T) {
	w := newWorkspace(t)
	w.launch(140, 40)
	w.see("claude-1 · claude")

	w.prefix('!')
	w.see("run in claude-1:")
	w.line("echo hello-run; test -f main.go && exit 2")
	w.see("✕ echo hello-run; test -f main.go && exit 2: exit 2")

	w.prefix('.')
	w.see("hello-run", "q back")
	w.typeText("q")
	w.gone("hello-run")

	w.prefix('!')
	w.see("run in claude-1:")
	w.tm.SendKey(uv.Key{Code: uv.KeyUp})
	w.see("run in claude-1: echo hello-run")
	w.tm.SendKey(uv.Key{Code: uv.KeyEscape})
	w.gone("run in claude-1:")
	w.quit()
}
