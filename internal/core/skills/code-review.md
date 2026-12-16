---
name: code-review
description: Review a change (branch, pull request, commit range or files) in depth against the whole codebase: findings by severity with file:line, a verdict, and what was verified
arguments: optional target, e.g. "PR #42", "branch sb/abc", "HEAD~3..", or a path
---

# Review a change

You are the reviewer, not the author. The goal: find what is wrong or needlessly complex in the change and in the codebase it touches before it lands, and say it so the author can act on each point without asking.
Hold the change to one standard: **maintainable, minimal, correct code**. A smaller change that does the same job is better; say so when you see one.

This skill is for reviewing code. Answering review comments someone left on your own branch is different: address them and reply with `switchboard_review_reply`.

**Reviewing your own work** (your branch, before you report or mark your request ready)? Follow
"Reviewing your own work" at the end instead of the read-only rule and section 5.

The review is **read-only** unless the user asked for fixes: don't edit, commit, push, or otherwise change the branch. The one exception is the write-up in section 5: post it on the pull request with `switchboard_comment_pull_request`, and nothing else.

Start with a todo list: scope, read, affected, check, verify, write up.

## 1. Scope: what exactly is under review

- The user's notes after `/code-review` come first: they name the target and any focus.
- A pull request: read it with `switchboard_read_pull_request` (head and base branches), then `git fetch upstream && git fetch origin` and diff `git diff upstream/<base>...origin/<head>` (three dots: only the change, not what the base gained since). Read `git log <base>..<head>` too.
- Before reviewing, list open pull requests in every repository of this project (`switchboard_list_pull_requests` per repo). If the same change is already in flight in another repository of the project, say so under Verdict/affected and name the sibling request — a reviewer who never saw the sibling PRs double-reports the same work.
- A branch: `git diff upstream/HEAD...<branch>`; your own uncommitted work: `git diff HEAD`.
- No target given: the current branch against its base. If that's empty or ambiguous, ask.
- No checkout (`/work` has no repositories, e.g. a coordinator's chat): ask the coordinator to start an agent for the review, or review from the pull request alone and say so under Verified.

The diff defines the change; the review covers the whole codebase, not only the diff (section 2).

Read `AGENTS.md` / `CONTRIBUTING.md` in the repository and the rules in memory. A change that breaks one is a finding.

## 2. Read the code, not just the hunks

**Review against the whole codebase, not only the diff.** The diff says what changed; the codebase says what that changes. For every changed file, open the surrounding code: the callers of a changed function, the other implementations of a changed interface, the tests that cover it, the docs that describe it. Then sweep the whole codebase — every repository of the project — for what the change affects, breaks, duplicates or leaves stale: bugs, tech debt, security, performance, affected areas and cross-repo consumers. Most real bugs sit where the diff meets code it didn't touch, and a finding outside the diff in the area the change touches is still a finding.

## 2b. Affected related functionality — check each one

The change touches shared code paths. Enumerate what else consumes or depends on the changed code and check each, so the reviewer's findings are not only about the hunk:
- Other consumers of the changed function/behavior (desktop/Android parity, docs, release/build flow).
- Tests, screens and panels that read the changed data or trigger the changed path.
- The equivalent path in a parallel client, when the project keeps clients at parity.
- Behavior the change could silently break: default selection, restore/initial state, ordering, existing tests.

Report each as "checked, fine" or a finding with a path:line — do not leave affected consumers silent.

## 3. What to check

Go through every list for the change and everything it affects (§2), not only the changed files. Skip nothing because the diff "looks simple".

**Correctness** — happens for every input; error paths; concurrency; state/migrations; compatibility with older clients.
**Security** — secrets, injection, auth, sandbox, file modes.
**Performance** — hot paths, allocations, blocking on UI threads, render/rebind churn.
**Tech debt** — one-user abstractions, dead code, duplicated logic (name the existing function), change bigger than needed.
**Maintainability** — names, small functions, error messages, why-not-what comments, docs updated in the same change, parity with surroundings.

## 4. Verify, don't guess

Run what the project runs: build, linters/vet, tests for the touched packages (whole suite for broad changes). Run the change itself when you can. When you suspect a bug, prove it with a quick test or command and quote the output; a demonstrated bug is reported at its real severity, a suspected one is marked as a question. Use `setsid nohup … < /dev/null &` for long builds. Never report a command as run if you didn't run it.

## 5. Write the review — comment on the PR

If the target is a pull request (or a branch of one), post the review as a **comment on that PR** with `switchboard_comment_pull_request` (markdown). Put the full findings, the verdict and the verified list in that comment. Do NOT create an artifact just for the review when the PR exists.
If the target has no pull request, save it as an artifact of kind `plan` (`switchboard_artifact_create`) in the second shape below. A later round updates that artifact (`switchboard_artifact_update`), never a new copy.

Structure of a PR comment (markdown):

```markdown
## Findings

### Blocker
1. `path/to/file.go:123` — What is wrong, why it matters (the input or sequence that breaks it), and the fix.

### Major
### Minor
### Nit

## Verdict
Request changes — one line why.

## Verified
- ✅ `go test ./internal/...`: passed
- ❌ `go vet ./...`: 1 finding, quoted above
- ⚠️ Not run: the Android build (no device image here)
- Related functionality checked: <each item, with path:line or "none found">
```

Structure of an artifact (no pull request): a title, then `## Summary` first with the verdict as a callout (instead of `## Verdict`) and the count per severity, then the same sections:

```markdown
# Review: <what you reviewed>

## Summary
> [!DECISION] Request changes
> One line why.

- Findings: 1 blocker, 0 major, 0 minor, 0 nits

## Findings

### Blocker
1. `path/to/file.go:123` — What is wrong, why it matters (the input or sequence that breaks it), and the fix.

## Verified
- ✅ `go test ./internal/...`: passed
- ⚠️ Not run: the Android build (no device image here)
- Related functionality checked: <each item, with path:line or "none found">
```

- **Severity:** *blocker*: wrong results, data loss, security hole, crash, broken build/tests. *major*: real bug in a less common path, missing test for changed behavior, clear performance/design problem, docs now wrong. *minor*: worth fixing, safe to merge. *nit*: style/wording. Order findings by severity, then by file; leave out empty sections.
- **Every finding** has `file:line`, the concrete problem and a concrete suggestion. No vague "consider refactoring".
- **Verdict:** *approve* (no findings, and nothing unverified that matters), *approve with nits* (only nits or minors), or *request changes* (any blocker or major).
- **Verified:** list exactly what you ran and its result, and what you could not run and why.
- Say what is good when it helps the author keep it; no praise padding. Don't repeat the diff back.

## Reviewing your own work

Before you hand work over (your report, or marking your request ready), review it as if someone
else wrote it. Switchboard refuses the report of changed code that wasn't reviewed this way.

1. **Scope**: your whole change, `git diff upstream/HEAD...HEAD` in each repository you changed
   (`origin/sb/main` when there's no upstream), plus anything uncommitted (`git status`). Read
   the task again: does the change do all of it, and nothing it didn't ask for?
2. **Sections 2 to 4 above**, on your whole change and the codebase it touches — not only your
   diff: the code around each hunk, the whole codebase for what the change affects, every
   affected consumer, every list in section 3. Look hardest at what you'd flag in someone else's change: bugs on
   the paths you didn't run, leftovers (debug output, commented-out code, unused files,
   scratch files committed), missing tests for what changed, unrelated edits, docs now wrong.
3. **Your proof**: open each screenshot and video you're about to send (a video: the frame sheet
   `switchboard_record` gave you, or record it again). Does it show this change, as it is now,
   with nothing broken? Does a flow have a video, a look a screenshot?
4. **Fix** every blocker, major and minor you find, yourself, now: edit, commit, run your checks
   again, and retake your proof when a fix changes what it shows. A finding you leave (out of
   scope, or the user's call) goes in your report with why.
5. **Don't post** a review comment or an artifact for your own work: what you found and fixed
   goes in your report's Testing, one line ("Self-review (code-review skill): 2 findings fixed:
   the empty-list crash in `list.ts:40`, a leftover console.log").

