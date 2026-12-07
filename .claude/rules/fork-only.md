# Fork-only setup

The `claude-setup` branch holds this personal Claude Code setup: `.claude/` and `.mcp.json`.

- It lives only on the fork, `origin` (silvio-vallorani/cicoria). Never open a pull request from it to the original repository, `upstream` (henomis/cicoria), and never merge it there.
- Keep `.claude/` and `.mcp.json` out of every branch meant for upstream. Before opening a pull request to upstream, check that its diff contains neither.
- Push `claude-setup` only to `origin`.
