---
name: tui-verify
description: Run cicoria in a detached tmux session, send it keys and read the screen, to see a TUI change working. Use after changing views, keys or layout in internal/app or internal/ui.
---

# Verify cicoria's TUI in tmux

Unit and e2e tests do not show what the screen looks like. Drive the real binary.

## Setup

Unset `CICORIA_SOCK` and `CICORIA_SESSION`: inside a cicoria session they would point the new one at the cicoria already running.

```sh
make build
D=$(mktemp -d) && git -C "$D" init -q        # a throwaway workspace
tmux new-session -d -s cv -x 160 -y 45 \
  "env -u CICORIA_SOCK -u CICORIA_SESSION $PWD/cicoria $D"
sleep 1; tmux capture-pane -p -t cv
```

The default agent is `claude`. If it is not installed, or the change does not need a real agent, start a session with another command through `ctrl+a c`.

## Driving it

- Send keys: `tmux send-keys -t cv C-a i` (Stats), `C-a 0` (Board), `C-a e` (Timeline), `C-a ?` (help). Plain text goes to the agent.
- Read the screen: `tmux capture-pane -p -t cv`. Add `-e` to keep colors when they matter.
- Wait about half a second after each key before you capture.
- Try another size: `tmux resize-window -t cv -x 80 -y 24`.

## Teardown

Quit with `tmux send-keys -t cv C-a q`, then `tmux kill-session -t cv` and `rm -rf "$D"`.

Report what the screen showed, and quote the relevant lines of the capture.
