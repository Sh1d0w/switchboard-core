---
title: Keyboard shortcuts
description: Every keyboard shortcut in the desktop app.
sidebar_position: 1
tags: [reference, app, keyboard]
---

# Keyboard shortcuts

Press **Ctrl+?** (Ctrl+Shift+/ on a US layout) or **F1** in the app to see the main shortcuts.
This page lists all of them, including the ones that work only in one page or in a dialog.

![The keyboard help overlay (Ctrl+? or F1)](../assets/keyboard-help.png)

## Everywhere

The window has only these keys. Everything else (the sidebar, the dock's views, Stop, the
model) is a button, or a row in **Ctrl+P**.

| Keys | Action |
|---|---|
| **Ctrl+E** | Go to a chat: every project's coordinator and the agents at work (working, needing you, queued), grouped by project, collapsed projects included. Type to filter, **↑** / **↓** to move, **Enter** to open, **Esc** to close |
| **Ctrl+P** | The open project's and chat's actions: Pull requests, Artifacts, Memory, Skills, Connected tools, Project settings, Ask coordinator; for the chat: Switch model, Timers, Ask Operator about this chat, Stop. Filter, arrows and **Enter** as in Ctrl+E (when a project is open) |
| **Ctrl+D** | Dashboard: every project at a glance (pressed again, or Esc: back to where you were) |
| **Ctrl+O** | Operator, the assistant built into the server (when the server has it; pressed again, or Esc: back to where you were) |
| **Ctrl+A** | Automations (pressed again: the same as Esc). In a text field, such as the message box, Ctrl+A selects all instead |
| **Ctrl+M** | Settings › Machines (the server's owner only) |
| **Ctrl+,** | Settings (models, connections, usage, server, machines, chat) |
| **Ctrl+?** (Ctrl+Shift+/) or **F1** | Show or hide the keyboard help |
| **Esc** | Close the help, the image viewer, the open artifact or the Dashboard (when no dialog is open); go back from Settings or Automations to the view underneath; dialogs close with Esc too |
| **Ctrl+Q** | Quit |

Ctrl+E and Ctrl+P work while you type; pressed again they close. Ctrl+D, Ctrl+O, Ctrl+M and
Ctrl+, wait while a dialog or menu is open.

Settings and Automations are pages in the main area, over the view that was open, not dialogs.
**Esc** asks once before it leaves unsaved changes in Automations or a pairing code showing in
Settings; press it again within 4 seconds to leave. Unsaved changes also keep Automations open
when you press Ctrl+, or Ctrl+M.

<!-- source: Sh1d0w/switchboard:src/Main.qml (the window's Shortcuts); Sh1d0w/switchboard:src/ChatSwitcher.qml; Sh1d0w/switchboard:src/ProjectActions.qml; Sh1d0w/switchboard:src/HelpOverlay.qml -->

## In a dialog

Project settings, Memory, Pull requests, a confirmation: everything that opens over the window takes
the keyboard while it is open. A ring marks the control you are on once you use the keyboard,
and closing a dialog gives the keyboard back to what opened it.

| Keys | Action |
|---|---|
| **Tab** / **Shift+Tab** | The next / previous control: the content first, then the buttons at the bottom, then those in the header. A list is one stop. In a text box Tab moves on too (paste a tab character when you need one) |
| **Enter** or **Space** | Press the focused button, link or row |
| **↑** / **↓** | Move through a list's rows; where there are none, scroll |
| **PgUp** / **PgDn**, **Home** / **End** | Scroll the content |
| **Esc** | Close the dialog on top. On a question it is **Cancel**, and on an approval request **Later**: it never confirms or approves. While an artifact, a memory file or a skill is being edited it does nothing: save or cancel first |

A dialog that deletes something (**Delete project…**, **Delete** on the Archived chats page) starts on
**Cancel**, so a stray Enter deletes nothing. An approval request starts on **Later**, and
ignores Enter and Space for its first moment.

<!-- source: Sh1d0w/switchboard:src/ModalFrame.qml; Sh1d0w/switchboard:src/KeyPress.qml; Sh1d0w/switchboard:src/Ui.qml (tabOn); Sh1d0w/switchboard:src/ProjectDialog.qml (projectDeleteAsk); Sh1d0w/switchboard:src/ArchivedPane.qml (archiveConfirm); Sh1d0w/switchboard:src/ApprovalRequest.qml (armed) -->

## In a diff

These act while the diff itself has the focus (click a line), not while you type in a box.

| Keys | Action |
|---|---|
| **↑** / **↓** (or **K** / **J**) | Move the line cursor |
| **Shift+↑** / **Shift+↓** | Select lines from the cursor |
| **C** or **Enter** | Comment on the line or the selected lines |
| **N** / **P** | Next / previous comment thread |
| **Tab** (in a dialog) | Into the first comment, then from comment to comment; after **N** / **P**, into the one you went to |
| **Esc** | Clear the selection and the cursor |

In a comment box: **Ctrl+Enter** adds it to your review, **Ctrl+Shift+Enter** sends it now,
**Esc** cancels (press twice when it has text). In a thread's reply or a draft's edit:
**Ctrl+Enter** sends or saves, **Esc** closes. In the review's overall message:
**Ctrl+Enter** sends the review.

<!-- source: Sh1d0w/switchboard:src/DiffView.qml (Keys.onPressed); Sh1d0w/switchboard:src/ReviewComposer.qml; Sh1d0w/switchboard:src/ReviewThread.qml; Sh1d0w/switchboard:src/ReviewBar.qml; Sh1d0w/switchboard:src/HelpOverlay.qml -->

## In the composer

| Keys | Action |
|---|---|
| **Enter** | Send (if uploads are still running, it sends when they finish) |
| **Shift+Enter** | New line |
| **Ctrl+V** | Paste text, or attach a pasted image or copied files |
| **/** at the start | Open the `/` list: actions (`/compact`, `/clear`), then skills |

### In the `/` list

| Keys | Action |
|---|---|
| typing | Filter actions and skills |
| **↑** / **↓** | Move (across both sections) |
| **Tab** or **Enter** | Complete the name (**Enter** on a complete action runs it; `/clear` needs a second **Enter**) |
| **Esc** | Close the list (or take back an armed `/clear`) |

<!-- source: Sh1d0w/switchboard:src/ChatPane.qml:435-445; Sh1d0w/switchboard:src/SkillPicker.qml:75-105 -->

## In editors

| Keys | Where | Action |
|---|---|---|
| **Ctrl+S** | An artifact being edited | Save |
| **Ctrl+S** | A memory file being edited | Save |
| **Ctrl+S** | A skill being edited | Save |
| **Ctrl+S** | Project settings, New project | Save, or create the project (editors behind it leave the key alone) |

<!-- source: Sh1d0w/switchboard:src/ArtifactPanel.qml (Shortcut Ctrl+S); Sh1d0w/switchboard:src/MemoryViewer.qml (Shortcut Ctrl+S); Sh1d0w/switchboard:src/SkillsEditor.qml (Shortcut Ctrl+S); Sh1d0w/switchboard:src/ProjectDialog.qml (Shortcut Ctrl+S); Sh1d0w/switchboard:src/Main.qml (saveKeyTaken) -->

## In the Artifacts browser

| Keys | Action |
|---|---|
| **↑** / **↓** | Move through the list |
| **Enter** | Open the artifact |
| **Space** | Select or unselect the current row |
| **Ctrl+A** | Select all |
| **Ctrl+click** / **Shift+click** | Add to the selection / select a range |
| **Delete** | Delete the selection (click again to confirm; a held key doesn't repeat) |
| **Esc** | Close |

<!-- source: Sh1d0w/switchboard:src/ArtifactsBrowser.qml (Keys) -->

## In the picture viewer

| Keys | Action |
|---|---|
| **←** / **→** | Previous / next picture |
| **+** / **-** | Zoom in / out |
| **0** | Fit the window |
| **1** | Actual size (100%) |
| **↑** / **↓**, **PgUp** / **PgDn**, **Home** / **End** | Move over a zoomed picture |
| **Esc** | Close |

<!-- source: Sh1d0w/switchboard:src/Lightbox.qml (Keys) -->

## In the video viewer

Not while you type in the note field, except **Esc** and **Ctrl+Enter**. See
[Edit videos with an agent](../how-to/edit-videos.md#watch-it-in-the-viewer).

| Keys | Action |
|---|---|
| **Space** or **K** | Play or pause |
| **←** / **→** | 5 s back / forward (**Shift**: 1 s) |
| **,** / **.** | One frame back / forward |
| **J** / **L** | Slower / faster |
| **Home** / **End** | The start / the end |
| **[** / **]** | Previous / next note |
| **P** / **A** | Point / Area |
| **I** / **O** / **X** | Range start / end / clear |
| **N** | The note field |
| **M** | Mute |
| **F** | Fullscreen |
| **Alt+←** / **Alt+→** | Previous / next version |
| **Enter** (in the field) | Add the note (**Shift+Enter**: a new line) |
| **Ctrl+Enter** | Send the changes |
| **Esc** | Drop the mark, then the range, then leave fullscreen, then close |
| **Enter** (on the video, reached with **Tab**) | Place the chosen mark in the middle |
| **←** **→** **↑** **↓** (on the video, with a mark placed) | Move the mark (**Shift**: resize an area) |

<!-- source: Sh1d0w/switchboard:src/VideoViewer.qml (the viewer's keys); Sh1d0w/switchboard:src/HelpOverlay.qml -->

## In question cards

| Keys | Action |
|---|---|
| **Space** or **Enter** | Choose the focused option |

<!-- source: Sh1d0w/switchboard:src/AskCard.qml:82-83,169-170 -->

## In Automations (Ctrl+A)

| Keys | Action |
|---|---|
| **Ctrl+N** | New automation |
| **Ctrl+S** | Save |
| **Ctrl+Enter** | Run now (when saved) |
| **Ctrl+F** | Search |
| **↑** / **↓** | Move through the list (from the search box, into the list) |
| **Space** | Switch the focused automation on or off |
| **Delete** | Arm delete; **Delete** again confirms |
| **Esc** | Close the ⋯ menu; else go back to the view underneath (with unsaved changes, the first Esc asks to discard) |
| **↑** / **↓**, mouse wheel | In the time field: minutes by 1 / by 5 |

<!-- source: Sh1d0w/switchboard:src/AutomationsBrowser.qml, Sh1d0w/switchboard:src/TimeField.qml -->
