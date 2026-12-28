---
title: Set up an automation
description: Put recurring work on a timetable, from the app, from a chat, or from the terminal, and follow its runs.
order: 9
sidebar_position: 9
tags: [how-to, automations]
---

# Set up an automation

An automation starts an agent with your instructions on a timetable. This page shows how to
make one, check its runs and let agents manage them for you. For how runs work, see
[Automations](../concepts/automations.md).

## In the app

1. Open **Automations**: the row under the Switchboard name in the sidebar, or
   `Ctrl+A` from anywhere outside a text field. (From a project's settings: **Automations → Open
   Automations**.) It opens as a page over the view you were in; `Esc` goes back.
2. Press **New** (`Ctrl+N`).
3. **What runs**
   - **Name**, such as *Nightly dependency check*.
   - **Instructions**: everything the agent needs. Each run starts fresh and sees only this
     text plus the project's memory and skills.
   - **Project**, **Model** (the project's default unless you pick one) and
     **Repositories** (all of them, or only some: a run checks out only those).
4. **When**: pick **Once**, **Hourly**, **Daily**, **Weekdays**, **Weekly**, **Monthly** or
   **Cron**, set the time, and check the time zone. The preview under it says the timetable
   in words and lists the next three runs.
5. **What happens**: run it as an **agent under the coordinator** (it reports to the
   project's main chat) or in its **own chat**; choose when to be notified and whether a
   finished run's chat is archived or kept open.
6. **Permissions** (only you can turn these on):
   - **Allow push** / **Allow pull request**, if its runs may push their own branch or open
     a pull request without asking. Allowing a PR also allows the push it needs.
   - **May use 'Ask' tools without asking**, if its runs may call the project's
     [connected tools](../concepts/connected-tools.md) set to **Ask** without waiting for
     you. It's shown when the project has connected tools switched on. Tools set to **Off**
     stay off. See [Connected tools in a run](../concepts/automations.md#connected-tools-in-a-run).
7. **Save** (`Ctrl+S`).

![The Automations screen: the list on the left, the editor on the right](../../screenshots/automations-list-editor.png)

<!-- screenshot needed: Automations as a main-area page (list on the left, editor beside it); automations-list-editor.png shows the old dialog -->

To try it at once, press **Run now** (`Ctrl+Enter`). The **Runs** tab lists every run with
its outcome and a link to its chat.

### Keyboard

| Keys | Does |
|---|---|
| `Ctrl+A` | Open Automations (pressed again, the same as `Esc`) |
| `Ctrl+N` | New automation |
| `Ctrl+S` | Save |
| `Ctrl+Enter` | Run now |
| `Ctrl+F` | Search |
| `Up` / `Down` | Move through the list (from the search box, into the list) |
| `Space` | Switch the focused automation on or off |
| `Delete` | Arm delete; `Delete` again confirms |
| `Esc` | Close the ⋯ menu, else go back to the view underneath (with unsaved changes, the first `Esc` asks to discard) |

In the time field, `Up` / `Down` change the minutes by 1 and the mouse wheel by 5 (and
AM/PM on a 12-hour locale). The date picker takes the arrow keys, `PgUp` / `PgDn` and
`Enter`; the time zone list filters as you type.

Clicking another automation while you have unsaved changes doesn't discard them: the save
bar turns yellow and shakes until you save or discard.

## From a chat

Ask the project's coordinator, or one of your own chats:

> every weekday at 9 summarise the repo's recent commits

The agent proposes an automation, and an approval card appears in the chat (and in the
inbox, which links to it) with exactly what would be saved.

![An agent's proposal, waiting for approval](../../screenshots/automations-approval-card.png)
 **Approve** saves it; **Decline** doesn't;
**Review in editor** opens it in Automations as a draft you can change and save yourself.
You can also ask an agent to list, pause ("pause the nightly check while I'm away") or
delete automations; pausing and deleting happen at once and the chat shows **Resume** or
**Restore**.

Agents can't switch on pushes, pull requests or 'Ask' tools for an automation, and agents
and runs can't touch automations at all.

## From the terminal

```sh
# every weekday at 09:00 Berlin time, as its own chat, only the web repository
swbctl automation add <project> --name "Morning summary" --cron "0 9 * * 1-5" \
  --tz Europe/Berlin --repo web --mode chat "Summarise yesterday's merged PRs in three bullets."

# once, on a given day
swbctl automation add <project> --name "Release check" --once "2026-12-04 16:00" "Check the release branch builds."

swbctl automation list [project]
swbctl automation preview --cron "30 */4 * * *" --tz Europe/Berlin
swbctl automation set <id> --cron "0 8 * * 1-5"
swbctl automation set <id> --allow-mcp-ask    # its runs may use 'Ask' connected tools unasked
swbctl automation run <id>          # start a run now
swbctl automation runs <id>         # the run history
swbctl automation pause <id>        # resume <id> switches it back on
swbctl automation rm <id>
```

`swbctl schedule …` still works for the older form.

## Troubleshooting

- **"automations can run at most every 15 minutes"**: the timetable would start runs closer
  together than that. Use a longer interval.
- **A run "couldn't start"**: the run history and the inbox say why (often: no default model
  for the project, or the project's agent limit reached). It's tried again every 5 minutes.
- **"Skipped: previous run still going"**: the previous run was still working when the next
  came due. Give it a longer interval, or check why runs take long.
- **The run waits for approvals**: in a project that asks before commands and edits, each
  command waits for you. Switch the project's permission mode if runs should work unattended.
- **The run waits for a connected tool**: the tool is set to **Ask** for the project. Approve
  it in the inbox, set the tool to **Allow** (Project settings → Network & tools → Connected tools → Choose
  tools), or turn on **May use 'Ask' tools without asking** for the automation. In an **Ask
  me first** project every connected tool call still waits.
