#!/bin/sh
# Installs the soshell pre-commit gates for this checkout (item 33).
# hooks/ is gitignored: git hooks do not travel with clones, so each
# checkout opts in by running this once. `git commit --no-verify`
# bypasses the hook — the DEV GATES convention in sessions/state.md
# (parse gate runs on every commit and every deploy regardless) is
# the authoritative gate; this hook is a backstop.
git config core.hooksPath hooks
echo "installed: core.hooksPath=hooks (pre-commit runs node --check public/scripts.js; go vet on staged *.go)"
