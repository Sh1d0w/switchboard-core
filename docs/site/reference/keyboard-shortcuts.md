---
title: Keyboard shortcuts
description: Every keyboard shortcut in the desktop app.
sidebar_position: 1
tags: [reference, app, keyboard]
---

# Keyboard shortcuts

Press **F1** (or **Ctrl+/**) in the app to see the main shortcuts. This page lists all of
them, including the ones that work only in a panel or dialog.

![The keyboard help overlay (F1)](../assets/keyboard-help.png)

<!-- The screenshot predates the Ctrl+Shift+F, "/", Ctrl+Shift+K and Ctrl+Shift+P rows; the tables below follow the code. -->
<!-- screenshot needed: the F1 help overlay as it is now, with the skills rows, F1 / Ctrl+/ and Ctrl+Shift+> -->

## Everywhere

| Keys | Action |
|---|---|
| **F1** or **Ctrl+/** | Show or hide the keyboard help |
| **Ctrl+K** | Switch the open chat's model |
| **Ctrl+N** | New project |
| **Ctrl+,** | Project settings (when a project is open) |
| **Ctrl+Shift+S** | Settings (models, connections, usage, server, machines, chat) |
| **Ctrl+.** | Stop this chat |
| **Ctrl+Shift+>** (Ctrl+Shift+. on a US layout) | Stop this chat and all its agents |
| **Ctrl+I** | Needs you: approvals and questions waiting for you |
| **Ctrl+↑** / **Ctrl+↓** | Previous / next chat in the sidebar |
| **Ctrl+Shift+B** | Show or hide the sidebar (projects and chats); it stays as you left it. In a coordinator chat in a window under 1164 px the sidebar has tucked away for the Overview panel: the key opens it over the chat until you pick something in it, press Esc, click outside it or press the key again |
| **Ctrl+Shift+L** | The coordinator's Overview panel: the focus goes to its first row (pressed again, or Esc: back to the message box) |
| **Ctrl+Shift+D** | Changes on the chat's branch, over the window (the dock's views: the key again closes it, another view's key switches to that one) |
| **Ctrl+Shift+A** | Artifacts: the list and the one picked |
| **Ctrl+Shift+M** | Project memory |
| **Ctrl+Shift+K** | Project skills |
| **Ctrl+Shift+P** | Pull requests (the project's, by the agent that opened them; the coordinator's: open ones only) |
| **Ctrl+Shift+F** | Search and manage artifacts (the Artifacts browser; when a project is open) |
| **Ctrl+Shift+T** | Automations (pressed again: the same as Esc) |
| **Ctrl+Shift+O** | Operator, the assistant built into the server (pressed again, or Esc: back to the chat) |
| **Ctrl+Shift+H** | Dashboard: every project at a glance (pressed again, or Esc: back to the chat) |
| **Esc** | Close the help, the image viewer, the open artifact or the Dashboard (when no dialog is open); dialogs close with Esc too |
| **Ctrl+Q** | Quit |

<!-- source: Sh1d0w/switchboard:src/Main.qml:69-95; Sh1d0w/switchboard:src/HelpOverlay.qml:31-41 -->

## In the Changes diff

These act while the diff itself has the focus (click a line), not while you type in a box.

| Keys | Action |
|---|---|
| **↑** / **↓** (or **K** / **J**) | Move the line cursor |
| **Shift+↑** / **Shift+↓** | Select lines from the cursor |
| **C** or **Enter** | Comment on the line or the selected lines |
| **N** / **P** | Next / previous comment thread |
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

<!-- source: Sh1d0w/switchboard:src/ArtifactPanel.qml:178; Sh1d0w/switchboard:src/MemoryView.qml:296; Sh1d0w/switchboard:src/SkillsEditor.qml:427; Sh1d0w/switchboard:src/ProjectDialog.qml (Shortcut Ctrl+S); Sh1d0w/switchboard:src/Main.qml (saveKeyTaken) -->

## In the Artifacts browser (Ctrl+Shift+F)

| Keys | Action |
|---|---|
| **↑** / **↓** | Move through the list |
| **Enter** | Open the artifact |
| **Space** | Select or unselect the current row |
| **Ctrl+A** | Select all |
| **Ctrl+click** / **Shift+click** | Add to the selection / select a range |
| **Delete** | Delete the selection (click again to confirm; a held key doesn't repeat) |
| **Esc** | Close |

<!-- source: Sh1d0w/switchboard:src/ArtifactsBrowser.qml:265-268,419-424 -->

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

## In Automations (Ctrl+Shift+T)

| Keys | Action |
|---|---|
| **Ctrl+N** | New automation |
| **Ctrl+S** | Save |
| **Ctrl+Enter** | Run now (when saved) |
| **Ctrl+D** | Duplicate (an unsaved, paused copy) |
| **Ctrl+F** | Search |
| **↑** / **↓** | Move through the list (from the search box, into the list) |
| **Space** | Switch the focused automation on or off |
| **Delete** | Arm delete; **Delete** again confirms |
| **Esc** | Close the ⋯ menu; else close (with unsaved changes, the first Esc asks to discard) |
| **↑** / **↓**, mouse wheel | In the time field: minutes by 1 / by 5 |

<!-- source: Sh1d0w/switchboard:src/AutomationsBrowser.qml, Sh1d0w/switchboard:src/TimeField.qml -->
