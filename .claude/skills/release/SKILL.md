---
name: release
description: Prepare a cicoria release - run the checks, pick the next version, and tag it. Stops before pushing the tag.
disable-model-invocation: true
argument-hint: "[version, e.g. v0.4.0 or v0.4.0-rc.1]"
---

# Release cicoria

A release is a pushed tag `vX.Y.Z`. `.github/workflows/release.yml` then runs GoReleaser: it builds linux and darwin for amd64 and arm64, sets `main.released` from the tag, and writes the changelog from the commits. No file in the repo holds the version, so there is nothing to bump.

Tags with a suffix (`v0.4.0-rc.1`) are published as pre-releases.

## Steps

1. Confirm the working tree is clean and on `main`, up to date with the remote: check with `but status`, and sync with the GitButler skill's recipe if behind.
2. Run `make check`. Run `make lint` if `golangci-lint` is installed; otherwise say it was skipped (CI runs it).
3. List the changes since the last tag: `git log --oneline $(git describe --tags --abbrev=0)..HEAD`.
4. Pick the version, unless `$ARGUMENTS` names one:
   - patch (`v0.3.1`) for fixes only;
   - minor (`v0.4.0`) for a new feature. Minor releases usually land as a PR titled `vX.Y.Z: <what it brings>`.
5. Show the user the version and the change list, and wait for a yes.
6. Create an annotated tag: `git tag -a vX.Y.Z -m "vX.Y.Z"`.
7. Stop. Tell the user the command that publishes it: `git push origin vX.Y.Z`. Do not push it yourself; a pushed tag publishes a release to everyone.
