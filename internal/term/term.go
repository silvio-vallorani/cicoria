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

// Package term runs a command in a pseudo-terminal and keeps an emulated
// screen of its output, so the command can be drawn inside a pane.
package term

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
)

// Terminal is a running command attached to a PTY and a virtual screen.
type Terminal struct {
	cmd *exec.Cmd
	pty *os.File

	// mu guards emu. Reading the emulator's input pipe needs no lock, and must
	// not take one: the emulator writes to that pipe while mu is held.
	mu  sync.Mutex
	emu *vt.Emulator
	// back is how many lines of history are shown above the screen, and
	// mouse the mouse modes the command has asked for. Both are guarded by mu.
	back  int
	mouse map[ansi.Mode]bool
	// statuses are the bodies of the OSC 7501 status reports the command made
	// since TakeStatuses was last called. Guarded by mu.
	statuses []string

	updates chan struct{}
	done    chan struct{}
	exitErr error

	cursorHidden atomic.Bool
	bell         atomic.Bool
	// title is the window title the command last set.
	title     atomic.Value
	closeOnce sync.Once
}

// Start launches cmd in a PTY of the given size.
func Start(cmd *exec.Cmd, width, height int) (*Terminal, error) {
	width, height = max(width, 1), max(height, 1)

	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "TERM=xterm-256color", "COLORTERM=truecolor")

	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(width), Rows: uint16(height)})
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Path, err)
	}

	t := &Terminal{
		cmd:     cmd,
		pty:     f,
		emu:     vt.NewEmulator(width, height),
		mouse:   map[ansi.Mode]bool{},
		updates: make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	t.emu.SetCallbacks(vt.Callbacks{
		Bell:  func() { t.bell.Store(true) },
		Title: func(title string) { t.title.Store(title) },
		// The emulator calls these while it is written to, with mu held.
		EnableMode:  func(mode ansi.Mode) { t.setMode(mode, true) },
		DisableMode: func(mode ansi.Mode) { t.setMode(mode, false) },
	})
	// The emulator does not check that margins fit on the screen, and the
	// next scroll in margins that do not crashes it. A command that has not
	// seen a resize yet asks for those of its old size: they are left out,
	// and the command sets them again when it draws for the new size.
	// The handlers run before the emulator's own, with mu held.
	t.emu.RegisterCsiHandler('r', func(p ansi.Params) bool {
		bottom, _, _ := p.Param(1, 0)
		return bottom > t.emu.Height()
	})
	t.emu.RegisterCsiHandler('s', func(p ansi.Params) bool {
		right, _, _ := p.Param(1, 0)
		return right > t.emu.Width()
	})
	// A command reports its status in OSC 7501: "7501;state=working". The
	// handler runs with mu held.
	t.emu.RegisterOscHandler(7501, func(data []byte) bool {
		if _, body, ok := strings.Cut(string(data), ";"); ok {
			t.statuses = append(t.statuses, body)
		}
		return true
	})

	go t.readOutput()
	go t.writeInput()

	return t, nil
}

// readOutput feeds the command's output to the emulator until the PTY closes.
func (t *Terminal) readOutput() {
	buf := make([]byte, 32*1024)
	var control stringFilter
	for {
		n, err := t.pty.Read(buf)
		if n > 0 {
			control.filter(buf[:n])
			t.mu.Lock()
			before := t.emu.ScrollbackLen()
			_, _ = t.emu.Write(buf[:n])
			// What is being read stays where it is while more is written.
			if t.back > 0 {
				t.back = min(t.back+max(t.emu.ScrollbackLen()-before, 0), t.emu.ScrollbackLen())
			}
			t.mu.Unlock()
			t.notify()
		}
		if err != nil {
			break
		}
	}

	t.exitErr = t.cmd.Wait()
	close(t.done)
	t.notify()
}

// writeInput forwards what the emulator produces (encoded keys, mouse events
// and replies to terminal queries) to the command.
func (t *Terminal) writeInput() {
	_, _ = io.Copy(t.pty, t.emu)
	// Keep draining once the command is gone, so senders never block.
	_, _ = io.Copy(io.Discard, t.emu)
}

func (t *Terminal) notify() {
	select {
	case t.updates <- struct{}{}:
	default:
	}
}

// Updates signals that the screen changed or the command exited. Signals are
// coalesced: one receive may stand for many changes.
func (t *Terminal) Updates() <-chan struct{} { return t.updates }

// Done is closed when the command has exited.
func (t *Terminal) Done() <-chan struct{} { return t.done }

// Err returns the command's exit error. It is only valid after Done is closed.
func (t *Terminal) Err() error { return t.exitErr }

// Render returns the screen as text styled with ANSI escape codes. Scrolled
// back, the lines that left the screen take the place of its last ones.
func (t *Terminal) Render() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	back := t.scrolled()
	if back == 0 {
		return t.emu.Render()
	}

	history, height := t.emu.Scrollback(), t.emu.Height()
	lines := make([]string, 0, height)
	for i := history.Len() - back; i < history.Len() && len(lines) < height; i++ {
		lines = append(lines, history.Line(i).Render())
	}
	screen := strings.Split(t.emu.Render(), "\n")
	lines = append(lines, screen[:min(height-len(lines), len(screen))]...)
	return strings.Join(lines, "\n")
}

// setMode records that the command showed or hid the cursor, or turned a
// mouse mode on or off. The cursor is followed here rather than through the
// emulator's CursorVisibility callback, which misses a hidden cursor made
// visible again by a restore of the cursor (ESC 8), as zsh prompts do.
func (t *Terminal) setMode(mode ansi.Mode, on bool) {
	switch mode {
	case ansi.ModeTextCursorEnable:
		t.cursorHidden.Store(!on)
	case ansi.ModeMouseX10, ansi.ModeMouseNormal, ansi.ModeMouseHighlight, ansi.ModeMouseButtonEvent, ansi.ModeMouseAnyEvent:
		if on {
			t.mouse[mode] = true
		} else {
			delete(t.mouse, mode)
		}
	}
}

// scrolled returns how far back the screen is scrolled. A command on the
// alternate screen has no history. The caller holds mu.
func (t *Terminal) scrolled() int {
	if t.emu.IsAltScreen() {
		return 0
	}
	return min(t.back, t.emu.ScrollbackLen())
}

// OwnsScrolling reports whether scrolling is left to the command: it reads
// the mouse itself, or draws on the alternate screen as an editor does.
// Otherwise the terminal scrolls through what has left the screen.
func (t *Terminal) OwnsScrolling() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.mouse) > 0 || t.emu.IsAltScreen()
}

// Scroll moves the screen back through its history by lines, or forward
// when lines is negative.
func (t *Terminal) Scroll(lines int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.back = max(min(t.scrolled()+lines, t.emu.ScrollbackLen()), 0)
}

// Scrolled returns how many lines back the screen is scrolled.
func (t *Terminal) Scrolled() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.scrolled()
}

// String returns the screen as plain text.
func (t *Terminal) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.emu.String()
}

// Cursor returns the cursor position and whether it should be shown. It is
// not shown while the screen is scrolled back.
func (t *Terminal) Cursor() (x, y int, visible bool) {
	t.mu.Lock()
	p, back := t.emu.CursorPosition(), t.scrolled()
	t.mu.Unlock()
	return p.X, p.Y, back == 0 && !t.cursorHidden.Load()
}

// Title returns the window title the command last set, if any.
func (t *Terminal) Title() string {
	title, _ := t.title.Load().(string)
	return title
}

// TakeBell reports whether the command rang the bell since the last call.
func (t *Terminal) TakeBell() bool { return t.bell.Swap(false) }

// TakeStatuses returns the status reports the command made since the last
// call, oldest first.
func (t *Terminal) TakeStatuses() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.statuses
	t.statuses = nil
	return s
}

// Resize changes the size of the screen and tells the command about it.
func (t *Terminal) Resize(width, height int) {
	width, height = max(width, 1), max(height, 1)

	t.mu.Lock()
	defer t.mu.Unlock()
	if width == t.emu.Width() && height == t.emu.Height() {
		return
	}
	t.emu.Resize(width, height)
	_ = pty.Setsize(t.pty, &pty.Winsize{Cols: uint16(width), Rows: uint16(height)})
}

// SendKey sends a key press to the command. What is typed is typed at the
// end, so the screen leaves its history.
func (t *Terminal) SendKey(k uv.Key) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.back = 0
	if seq, ok := encodeKey(k); ok {
		t.emu.SendText(seq)
		return
	}
	// The emulator matches keys by exact value, so keep only the key and its
	// modifiers: Windows Terminal also reports the base key, the lock keys
	// and repeats, and esc or the arrows would otherwise send nothing.
	mod := k.Mod &^ (uv.ModCapsLock | uv.ModNumLock | uv.ModScrollLock)
	t.emu.SendKey(uv.KeyPressEvent{Code: k.Code, Mod: mod})
}

// SendMouse sends a mouse event to the command, if it asked for them.
func (t *Terminal) SendMouse(m uv.MouseEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.emu.SendMouse(m)
}

// Type sends text to the command as if it had been typed.
func (t *Terminal) Type(text string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.emu.SendText(text)
}

// Paste sends pasted text to the command.
func (t *Terminal) Paste(text string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.back = 0
	t.emu.Paste(text)
}

// grace is how long a command that was told its terminal is gone has to
// end by itself.
const grace = 2 * time.Second

// signal sends a signal to the command and to what it started, unless the
// command has ended. The command leads a process group of its own, as the
// first process of a terminal does.
func (t *Terminal) signal(sig syscall.Signal) {
	select {
	case <-t.done:
	default:
		if t.cmd.Process != nil {
			_ = syscall.Kill(-t.cmd.Process.Pid, sig)
		}
	}
}

// Close ends the command and releases the PTY. The command is told that its
// terminal is gone, as when a terminal window is closed, and has a moment to
// put its things in order: only one that is still there after that is
// killed. Close waits for it.
func (t *Terminal) Close() error {
	var err error
	t.closeOnce.Do(func() {
		t.signal(syscall.SIGHUP)
		select {
		case <-t.done:
		case <-time.After(grace):
			t.signal(syscall.SIGKILL)
		}
		err = t.pty.Close()
		// Closing the input pipe ends writeInput. Emulator.Close would do the
		// same, but it also sets a flag that Read checks without a lock.
		if c, ok := t.emu.InputPipe().(io.Closer); ok {
			err = errors.Join(err, c.Close())
		}
	})
	return err
}
