---
title: Review an agent's changes line by line
description: Comment on lines of a chat's diff, send the comments as one review, and follow the agent's answers in threads on those lines.
sidebar_position: 9
tags: [how-to, git, review]
---

# Review an agent's changes line by line

When an agent (or any chat with a branch) has committed something, you can review it like a
pull request, in real time: comment on lines of its diff, send the comments, and the agent
amends its work and answers each comment where you wrote it.

![A comment box under two lines of a diff](../assets/review-inline-box.png)

To have an agent review a change instead, ask it ("review PR #42") or run
`/code-review`: see [the `code-review` skill](../concepts/skills.md#code-review).

## Comment on a line

1. Open the chat's **Pull requests** (its pill, or Ctrl+P → Pull requests), then the request, and
   its **Changes** tab. Pick the file. Work with no request yet is under the list, "On this
   chat's branch".
2. Hover a line: a comment button appears next to its number. Click it, or press on a line
   number and drag over several lines for a range (Shift+click extends one). A range keeps
   to one side: the new code, or the removed lines.
3. A box opens under the last line. Write your question or the change you want; Markdown
   works (the eye previews it).
4. Choose:
   - **Add to review** (Ctrl+Enter, "Start a review" for the first one): it waits as an amber
     **Draft** with the others.
   - **Send to agent** (Ctrl+Shift+Enter): just this comment goes to the agent at once.
   - **Cancel** (Esc; twice when there's text).

From the keyboard, with the diff focused: ↑/↓ move a line cursor, Shift+↑/↓ select lines,
**C** or **Enter** comments, **N**/**P** jump between comments.

<!-- source: Sh1d0w/switchboard:src/DiffView.qml; Sh1d0w/switchboard:src/ReviewComposer.qml; Sh1d0w/switchboard:src/diffmodel.cpp -->

## Send the review

While you have drafts, a bar floats at the bottom of the diff: **N comments in your
review**, an optional overall message, **Discard** (asks once) and **Send to agent** (or
Ctrl+Enter in the message). Clicking the count takes you to each draft in turn.

![The review bar with one draft](../assets/review-bar.png)

Drafts are kept on the server: close the panel, switch files or chats, even restart the app,
and they're still there. Each file keeps its own open comment box and its text. If a box
still has text, or a draft edit isn't saved, **Send to agent** asks once ("Send without
greet.py:8?") before sending without it.

The review reaches the agent as **one message in your own words**: for each comment, the
file, the line(s), a short excerpt of the code and your comment, then "Address each comment
and commit, and reply per comment with what you did; ask if something is unclear." If you
ticked **Allow: push / open PR/MR** (shown when your text mentions them), that permission
goes with it, as with any message.

In an agent's chat, the coordinator hears one line with its next turn (it isn't woken for it) ("The user sent 2 review comments to
your agent … on `greet.py`"), not the code.

<!-- source: Sh1d0w/switchboard:src/ReviewBar.qml; internal/core/review.go:235-305, 440-470 -->

## Follow the answers

- The chat shows your review as a **Code review** card. Each comment has a file:line chip
  with its state; click it to open the request's Changes at that line.
- The agent commits its changes and answers each comment with `switchboard_review_reply`.
  The answer appears in the thread on the line, and as a **Replied on** row in the chat;
  "Resolved" when the agent says it's done.
- Each thread can be **resolved** or **reopened**, and you can **reply** in it: the reply
  goes to the agent, which answers there again.
- Resolved threads fold to one line; click to open.

![A thread with the agent's answer, your reply and its answer](../assets/review-outdated.png)

<!-- source: Sh1d0w/switchboard:src/ReviewThread.qml; Sh1d0w/switchboard:src/ReviewCard.qml; Sh1d0w/switchboard:src/ReviewReplyCard.qml -->

## When the code moves

After each turn the branch is published and the diff reloads at the same line of code.
Comments follow their code: Switchboard asks git how each file changed since the commit the
comment was made on, moves the comment by the lines added or removed above it, and checks
its code is still there. A comment whose lines were changed (or whose file left the diff)
becomes **outdated**: it moves to **Outdated comments** at the end of the file, with the
code it was about. An outdated comment stays outdated.

A comment box you're writing when the branch moves stays on its lines if their code is
unchanged; otherwise it waits at the end of the file with your text ("The code moved…"):
cancel it, or press + on a line to move it there.

<!-- source: internal/core/review.go (parseLineMap, mapLines, reanchor, reanchorReviews); internal/core/changes.go (changesScript, parseChanges); Sh1d0w/switchboard:src/DiffView.qml (placeComposer, restoreScroll) -->

## Limits

- A comment, a reply and the overall message: 16 KB each. At most 50 comments in a review,
  and 50 drafts in a chat. A comment covers at most 500 lines.
- The agent can reply at most 20 times on one comment.
- Only a chat with its own branch can be reviewed (not the coordinator).
- Comments, replies and drafts go with the chat when it's deleted.

<!-- source: internal/core/review.go:24-33, 104-117; internal/store/cleanup.go -->
