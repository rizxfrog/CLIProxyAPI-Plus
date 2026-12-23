---
name: upstream-sync
description: Merge router-for-me/CLIProxyAPI upstream main or a pinned release into CLIProxyAPI-Plus feature/dev while preserving fork providers and validating regressions. Use for 同步上游, 合并上游版本, or an explicit merge rehearsal. For changelog-only questions, inspect history without merging.
---

# Sync CLIProxyAPI-Plus

Read AGENTS.md in both trees. Use CodeGraph first for code exploration in indexed trees. Keep release, deployment and remote publication separate unless requested.

## Pin the inputs

- Inspect status, worktrees, remotes and the current branch. Verify origin is router-for-me/CLIProxyAPI and my-github is the fork. Fetch origin main and the requested tag explicitly. Compare the fork branch with its remote and preserve local commits.
- Resolve the target once with `git rev-parse --verify "${target}^{commit}"`. Check ancestry against origin/main. Never substitute a moving branch for a requested version. Stop if the target is already included.
- Record the fork SHA, merge base, `git rev-list --left-right --count "$fork...$pin"` and `git merge-tree --write-tree --name-only "$fork" "$pin"`. Exit 1 indicates conflicts. For a rehearsal, report and stop here.
- Create a unique backup branch at the fork SHA and a sibling worktree with `git worktree add -b "sync/upstream-$label" "$dir" "$fork"`. Do not copy credentials or untracked files. Check the Go version against go.mod and record baseline failures from `go test ./...` before merging.
- In the isolated worktree run `git merge --no-commit --no-ff "$pin"`. Inspect unmerged paths with `git diff --name-only --diff-filter=U`. Compare stages 1, 2 and 3 and inspect both sides' changes since the merge base, including automatically merged files.

## Reconcile behavior

- Keep Plus documentation, deployment settings, build requirements and fork endpoints listed in AGENTS.md. Retain upstream changes to shared dependencies and run `go mod tidy` when needed.
- Follow upstream moves into SDK credential helpers and config parsing. Check Plus key families, sanitizers, check-in, schedules, metrics, system prompts, provider overlays and v8 configuration round trips. Avoid duplicate YAML keys.
- Compare provider inventories from the fork and target. Follow each through login, callback, file metadata, refresh, executor ownership, model publication, quota, TUI and v8 routes. Include providers with dynamic catalogs. Check cancellation, registration fences, cooldowns, prefix enforcement, Home and stream retries.
- Merge shared model sections against the base. Keep fork-only sections, remote omission protection and change notifications. Preserve intentional upstream endpoints for independent catalogs and services. Run `bash .agents/skills/upstream-sync/scripts/check-fork.sh "$fork" "$pin"` from the root with jq installed. Investigate any intentional section removals explicitly.
- Preserve final payload rule ordering. Add targeted regression tests for integration changes. Respect translator scope and deprecated endpoint restrictions.

## Verify and integrate

Run gofmt per AGENTS.md, inspect unrelated formatting, then run the following in the integration tree.

```sh
go build -o test-output ./cmd/server && rm test-output
go test ./...
go test -race ./sdk/cliproxy/auth/...
go vet ./...
git diff --check
git ls-files -u
```

Compare failures by test name and cause with the baseline. Test suspect upstream failures on the pinned commit separately. Exercise config preflight on a disposable fixture. Distinguish mock coverage from live provider verification. Avoid logging secrets.

Stage reviewed paths only. Confirm no unmerged entries, inspect the staged diff against both parents and commit the merge. Verify both SHAs are ancestors. Record test results, remaining risks and the backup ref. Fast-forward the intended local branch only if it still points at the original fork SHA and the update preserves working files. Otherwise leave the integration branch ready for review. Never force-push. Before publication the original branch or backup is the rollback point. After publication prefer a reviewed merge revert.
