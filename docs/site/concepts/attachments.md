---
title: Attachments
description: Sending files and images to an agent, and how agents show you files they made.
sidebar_position: 8
tags: [concepts, attachments, chat]
---

# Attachments

Files go both ways: you send files and images with a message, and agents show you files
they produced.

## Sending files

Add files to a message in any of three ways:

- **drag** them onto the chat (it dims under a dashed "Drop to attach");
- press the **paperclip** in the composer;
- **paste** an image or copied files with Ctrl+V.

![Drag files onto the chat to attach them](../assets/attachments-drop.png)

They line up above your text as thumbnails and file cards and upload at once (a ring or bar
shows progress). Hover one to remove it; removing deletes it from the server at once.

![Files in the composer before sending](../assets/attachments-composer.png)

Send with or without text. In the chat, images show as a grid (one alone as a thumbnail) and
other files as cards (click to open or save), also after a restart. Click a picture to see it
full size: the viewer steps through that message's pictures (arrows or Left/Right), shows
"2 / 5" and each picture's caption. A long screenshot opens fitted to the window: double-click it
to read it, drag to move down it, and double-click again to see it whole. The wheel, the buttons
at the top and [the keys](../reference/keyboard-shortcuts.md#in-the-picture-viewer) zoom too. On
Android pinch or double-tap, and drag or fling; the buttons are at the bottom.

To keep a picture, hover it and click the **download** button in its corner, or click
**Download** beside the viewer's close button. You get the original file, not the smaller copy
the chat shows: a save dialog opens in your Downloads folder with the picture's own name, made
safe for any disk (an agent's `../shot.html` that is really a PNG saves as `shot.html.png`).
Closing the dialog, saved or not, leaves the viewer open with its keys working.
On Android, long-press a picture and tap **Download**, or tap Download in the viewer: it goes
to Downloads/Switchboard, no permission needed, and a message says the name it was saved under.
The save finishes even if you scroll on or close the viewer meanwhile.

![A sent message with an image, a pasted screenshot and three files](../assets/attachments-sent.png)

If you press Enter while uploads are still running, the message is sent when they finish.

<!-- source: Sh1d0w/switchboard:src/AttachmentStrip.qml; Sh1d0w/switchboard:src/DropOverlay.qml; Sh1d0w/switchboard:src/AttachmentGrid.qml; Sh1d0w/switchboard:src/Lightbox.qml; Sh1d0w/switchboard:src/ImageSaver.qml; switchboard-android app/src/main/java/app/switchboard/chat/Rows.kt (PictureTile); docs/TESTING.md section 8 -->

### Limits

| Limit | Value |
|---|---|
| One file | 4 GB (a server older than chunked uploads: 20 MB) |
| Files per message | 10 |
| All files in one message | 8 GB (an older server: 50 MB) |
| A file name | 200 bytes, one path element, no control or invisible characters |
| An upload never sent | removed after a day |

The server's owner can change the first and third (`swbctl uploads set`). Files over the
limit, folders and empty files show in red and must be removed before you can send.

A file over 20 MB uploads in pieces and resumes by itself after a dropped connection or a server
restart ("Waiting for the connection…"); its card shows how much is sent and about how long is
left. On Android it keeps uploading in the background. The server refuses an upload that would
leave it under 5 GB of free disk. See
[Edit videos with an agent](../how-to/edit-videos.md#send-your-footage).

![A file that's too large blocks sending until you remove it](../assets/attachments-error.png)

<!-- source: internal/core/attachments.go:31-45; internal/core/chunkupload.go; docs/STATUS.md "Files the user sends" -->

## Where the agent finds them

Before the agent reads your message, the runner fetches each file over the chat's control
socket and writes it to `/work/.attachments/<id>/<name>`, outside every repository so it's
never committed. Your message, as the agent sees it, lists the paths. This also works for
messages that arrive mid-turn or while the agent waits. A fresh workspace (after a move to
another machine, or after its disk was freed) gets the files you sent before.

The host never writes into the workspace: only the runner does, and the control socket
serves only files you sent to **that** chat, or that an agent passed on to it (below). A
message can carry only files uploaded to its own chat.

<!-- source: internal/core/attachments.go:25-30; docs/STATUS.md "Files the user sends" -->

### Files passed on to agents

Send a file to the project's main chat and ask for work on it: the agent that does the work
gets it too, at the same path, whatever kind of file it is. A task or message from one agent
to another carries the files the sender has (you sent them to it, or they were passed on to
it) that its text names, by path or by name; a task that names none carries the files of
your latest message with files to the sender (among the last three it read, within two
hours). An agent isn't handed a file it already has. Its own agents' messages back can pass files on the same
way. The sender's tool result lists what went with it, and the receiving agent's message
lists the paths.

The main chat has no shell: it reads text files and images itself, and leaves a Word
document, a spreadsheet, an archive or (on most models) a PDF to an agent, and is told so
with your files. Word, Excel, PowerPoint and OpenDocument files are labelled as what they
are, not as zip archives.

<!-- source: internal/core/attachments.go (handFiles, leanFilesNote); internal/store/uploads.go (GrantUpload) -->

### Images on models that can see

On a model with vision, images that start a turn also go to the model as images (PNG, JPEG,
GIF or WebP, sniffed from the bytes): up to 4 in each batch of messages the agent receives,
each up to 3.5 MB and 8000 pixels a side. Larger or extra images are still files the agent can open.

<!-- source: internal/core/attachments.go:37-41 -->

## Files from agents

An agent shows you a file it made with `switchboard_attach(path, caption)`; the path must be
under `/work`. Agents keep such files in `/work/.scratch`, which isn't checked for unsaved work;
an attached file elsewhere in `/work` doesn't hold the workspace either, since Switchboard
keeps a copy. Images show as thumbnails with their caption under them (click for the viewer;
download them as your own pictures, above), videos play in place (they show a picture of their
first frame and load when you click; **Download** saves the file, **Enlarge** opens a large
player, fullscreen on the desktop with F), and other files appear as cards. A video an agent
recorded of a flow is paced so you can follow it: each step's result stays on screen a moment
before the next, and the blank screen between two windows is cut.

For your safety the app opens only inert files directly (images, PDF, text). Anything else
is saved and its folder shown, rather than opened.

<!-- source: internal/core/tools.go (attach); docs/STATUS.md "Security model": The desktop app -->

## How long they're kept

- An attachment stays as long as something refers to it: a message, an agent's file, an
  artifact or an upload.
- Deleting a chat or project removes the attachments nothing else uses.
- The desktop app keeps files you opened for two weeks.

<!-- source: docs/STATUS.md "Disk space"; internal/store/uploads.go (blob_refs, collectOrphans) -->

## Over the API

```sh
# upload one file to a chat (raw bytes; the server sniffs the type)
curl -s --data-binary @screenshot.png \
  "http://127.0.0.1:7777/api/v1/threads/$CHAT/attachments?name=screenshot.png"
# → {"sha": "...", "name": "screenshot.png", "mime": "image/png", "size": 12345}

# send a message with it
curl -s -H 'Content-Type: application/json' \
  -d '{"text":"What is wrong here?","attachments":[{"sha":"…","name":"screenshot.png"}]}' \
  "http://127.0.0.1:7777/api/v1/threads/$CHAT/messages"
```

See the [REST API reference](../reference/rest-api.md) for the exact fields.

<!-- source: internal/api/api.go:445-476 -->
