---
title: Edit videos with an agent
description: Send your footage and say what you want; an agent cuts it, adds captions, zooms, callouts, titles and music, and gives it back as a video you review with notes, version after version.
sidebar_position: 7.7
tags: [how-to, video, agents]
---

# Edit videos with an agent

Attach your footage, say what you want in your own words, and an agent edits it: it cuts the
pauses and false starts, adds captions, zooms, hand-drawn callouts, titles and music, or makes a
vertical short of it. The result comes back in the chat as a **video**. Open it, point at what
should change, send your notes, and the agent makes the next version. There's no timeline for you
to learn: the agent is the editor.

## Send your footage

Attach videos and pictures the way you attach any file: the paperclip, drag and drop or paste on
the desktop; the photo or file picker, or share from another app, on Android. Add a logo, a
picture, a second clip or a music track the same way, in the same message or later.

| Limit | Value |
|---|---|
| One file | 4 GB |
| All the files of one message | 8 GB |
| Files per message | 10 |

The server's owner can change the first two (`swbctl uploads set --max-file 8GB --max-message 16GB`;
each at least 20 MB, and a message takes at least one file of the largest size). A server older
than this feature takes 20 MB a file: the app says "Update the server to send larger ones."

**Big files upload in pieces and resume.** A file over 20 MB goes up in 8 MB pieces, and its card
shows "Uploading… 34% · 412 MB of 1.2 GB · about 2 min left". If the connection drops or the server
restarts, the card says "Waiting for the connection…" and the upload goes on from where it
stopped, by itself. Press Enter while it uploads and the message is sent when it finishes. On
Android the upload keeps going when you switch apps or lock the phone, with a notification
("Uploading clip.mov · 61%") you can cancel from. An upload is lost if you quit the app mid-way
(start it again), and one left unfinished is forgotten by the server after a day.

The server refuses an upload that would leave its disk with less than 5 GB free ("Not enough
disk space on the server"). Your footage takes its size twice on the server while its chat
lives: the file you sent, and the agent's working copy.

<!-- source: internal/core/chunkupload.go; internal/core/blobstream.go (claimRoom, errNoDisk); internal/cli/provider.go (uploadsCmd); Sh1d0w/switchboard:src/AttachmentStrip.qml; switchboard-android PARITY.md "Video review and big uploads" -->

## Ask in plain words

You don't have to name a tool or a skill. Say what the video is for, and anything you care
about:

- *"Make this ready for YouTube."*
- *"Cut the pauses and the false starts, and add captions."*
- *"Make a 30-second vertical short of the best part, with bold captions."*
- *"Add my logo top right (attached), and zoom in on the button I click at 0:41."*
- *"Put this music under it, quieter while I talk."*
- *"Subtitles in Spanish too, and a captions file for YouTube."*
- *"Blur the number plate at 1:12."*
- *"Fix the glitch at 0:41."*

The agent may ask you one to three questions first, as cards in the chat, when the answer changes
the edit and it can't tell from the footage: wide or vertical, which take you mean, how a name is
spelled, or whether to cut a whole section. Each question has a recommended answer; if you don't
answer, it takes that one and says so. It doesn't ask about pauses, loudness, caption style or
where a zoom goes: it decides and tells you.

## What the agent does

It loads the `video-edit` skill and works with the `video` tool in its container. It never
runs ffmpeg on your files itself: every change is a named step the tool checks before making it.

1. **Reads the footage.** It looks at each file (vertical, no sound, a variable frame rate it
   fixes), at a sheet of frames from it, and at the transcript of what is said.
2. **Plans** in a few lines in the chat, or asks its questions.
3. **Edits.** A first clean pass, then what you asked for and what the footage needs.
4. **Looks** at frames from every place it changed, and fixes what's wrong.
5. **Renders** the MP4 and runs its checks: the file plays everywhere (H.264 and AAC in MP4),
   speech at −14 LUFS, no black or frozen stretch it didn't mean, sound and picture in sync, no
   word cut off at a cut (the render is transcribed again and compared), possible glitches,
   captions not too fast to read. It fixes what fails and renders again.
6. **Delivers** the video into the chat, with two or three sentences on what it did and what it
   chose for you.

While it works, the chat's activity line shows the step ("Transcribing", "Rendering the video ·
64%"). A first render takes about a minute of work for each minute of 1080p video; a round of
notes renders only the parts that changed. A render goes on after the agent's turn ends, and the
chat's container isn't stopped as idle meanwhile.

**Speech to text runs inside the chat's container** (whisper.cpp with the large-v3-turbo model;
a long English recording, over 10 minutes, gets the faster small model). No sound leaves your
server. It takes about 2 minutes for a 47-second clip on a chat's 4 CPUs, and runs in the
background while the agent looks at the footage.

<!-- source: internal/core/skills/video-edit.md; runner/video/tool.ts; runner/video/checks.ts; runner/video/speech.ts (MODEL_FILES, the small model past 600 s); runner/video/renderjob.ts; internal/core/ctl.go (POST /working) -->

## What it can do

**Cut and tidy**

- Clean up a talk: dead air at both ends, pauses shortened (not removed: they stay natural),
  false starts and earlier takes out (the last complete take wins), filler words out where they
  can go cleanly. Cuts are placed on the sound between words, and the render is checked for
  a word cut off.
- Cut a part, keep only the best parts in order for a shorter version, trim the start and end,
  move the strongest line to the front as a hook.
- Speed a stretch up or down (0.25× to 8×, or a ramp), with the pitch kept up to 2× and the sound
  muted above; hold on a frame; a dissolve or a dip to black or white at a cut.
- Repair a glitch of a few frames: rebuild them from the frames either side, hold the last good
  one, or drop them.

**The picture**

- Zoom and punch in, smoothly like a camera operator, never cropping a head; glide from one
  zoom to the next; follow a moving thing; punch-ins on jump cuts so a cut reads as a new shot.
- Reframe to vertical (9:16), square (1:1) or 4:5, on a fixed spot or following the subject.
- Crop, rotate, flip; stabilize shaky footage.
- Fix the colour (exposure, contrast, saturation, warmth, tint, or automatic), match one clip to
  another, or a look (warm, cool, black and white, film).
- Blur or pixelate a face, a number plate or a password, following it if it moves; cover a small
  still mark with its surroundings or a box of colour.

**Graphics and text**

- Hand-drawn callouts: circles, boxes, arrows, underlines, highlighter, ticks, crosses,
  brackets, and a spotlight that dims the rest, drawn on like a thick marker, with a label,
  following a moving thing if needed. One accent colour for the whole video (yours, if you say
  it), and a glowing style for dark footage.
- Titles, name tags (lower thirds), labels, keyword pops (one or two big words), an end card,
  and title cards between clips, with entrances such as pop, rise, wipe or word by word.
- A logo, watermark or sticker image over the picture, with its place, size and opacity.
- Chapters, in the file and as a list for a YouTube description.

**Captions**

- Captions from the transcript, burned in, as a file, or both; clean (two lines at the bottom),
  bold (a few words at a time, the spoken word highlighted, for social video) or keywords only.
- Fix one caption, or a misheard name everywhere; add a caption where nobody speaks.
- Translations: the agent translates line by line and the tool keeps the timing.

**Sound**

- Clean-up and levelling of speech (noise, harshness, loudness to −14 LUFS), on by default.
- Music you send, under the speech and quieter while someone talks, with fades and looping.
- Louder, quieter, muted or bleeped stretches; a voice-over or a replacement sound track; a
  separately recorded microphone lined up with the video by its sound.

**Clips, pictures and other files**

- Put in a clip (pushing the rest later), a cutaway (the voice goes on under it), a
  picture-in-picture, or a still picture with a slow push-in.
- Formats: YouTube, Shorts (1080×1920), square, 4:5, a small file under a size you name, or a
  master at high quality.
- Side files: captions (`.srt`, `.vtt`), chapters, a frame, a thumbnail, the sound alone.

**Not yet, or not at all**

- **Text watermarks** (words over the whole video at low opacity) aren't supported yet: an image
  watermark is.
- Removing or adding things in moving footage, changing what someone says, face swaps,
  upscaling and cutting a person out aren't offered. The agent says so and offers the nearest
  thing (blur, cover, crop, a cutaway).
- Framing follows a box the agent puts on a face; there's no automatic face finding.
- There's no music library: send the track you want.

<!-- source: runner/video/ops.ts (OPS); runner/video/ops2.ts; runner/video/camera.ts; runner/video/sketch.ts; runner/video/render.ts (PRESETS); runner/video/export.ts; internal/core/skills/video-edit.md -->

## The video in the chat

A delivered video shows as a card: its poster with a play button and its length, then the title
and "Video · version 3 · updated" (and "2 changes not sent" when you have notes waiting). Click
it, or **Open**, to watch it in the viewer; nothing plays in the chat itself. It's also in the
Artifacts list, as every version the agent delivers is a new version of the same video. A deleted
video's card says so and opens nothing.

<!-- screenshot needed: a video card in the chat, with the agent's sentences under it -->

## Watch it in the viewer

The viewer plays a 720p preview copy of the version (540p past 20 minutes), downloaded to the
app first, with exact frames: what you mark is the frame you see.

- **Desktop:** a large window over the app. The video on the left with its controls (play, one
  frame back and forward, the time, the scrubber with your notes as dots, speed 0.25× to 2× with
  the pitch kept, volume, fullscreen); the changes on the right. The header has the version
  stepper (‹ v3 / 3 ›), Download, Delete and a full-window switch.
- **Android:** a full screen of its own that turns with the phone. Double-tap the left or right
  side to go 5 s back or forward. The changes are under the video on a phone, beside it on a
  tablet, and in a sheet in landscape. Download, Versions and Delete are in the overflow menu.

Keys on the desktop (not while you type in the note field, except Esc and Ctrl+Enter):

| Key | Action |
|---|---|
| Space or K | Play or pause |
| ← / → | 5 s back / forward (with Shift: 1 s) |
| , / . | One frame back / forward |
| J / L | Slower / faster |
| Home / End | The start / the end |
| [ / ] | Previous / next note |
| P / A | Point / Area |
| I / O / X | Range start / end / clear |
| N | The note field |
| M | Mute |
| F | Fullscreen |
| Alt+← / Alt+→ | Previous / next version |
| Enter (in the field) | Add the note |
| Ctrl+Enter | Send the changes |
| Esc | Drop the mark, then the range, then leave fullscreen, then close |

Without a mouse: Tab to the video and press Enter to place the chosen mark in the middle, then
move it with the arrow keys (Shift with the arrows resizes an area). On Android with a screen
reader, the video's actions offer "Put a point in the middle" and "Mark an area in the middle".

<!-- source: Sh1d0w/switchboard:src/VideoViewer.qml (keys); Sh1d0w/switchboard:src/HelpOverlay.qml; Sh1d0w/switchboard:src/VideoTransport.qml; switchboard-android PARITY.md "Video review and big uploads" -->

<!-- screenshot needed: the desktop viewer with three notes, one with an area marked -->

## Review notes

A note is a moment and your words. A mark says **where**; your words say **what** to do.

1. Pause where something should change (the first key you type in the field pauses it too).
2. Optionally mark where:
   - **Point**: click on the video for one spot (on Android, tap the paused video).
   - **Area**: drag a rectangle around a region (a click with Area places a point).
   - **Range**: I and O on the desktop, or **Mark a range** and drag on the scrubber (on Android,
     the **Range** chip with **Start here** / **End here**), for a stretch of time.
3. Type what should change, in plain words: *"zoom in here while I talk about the pill"*, *"the
   caption says Mehdad, it's Mehrdad"*, *"cut this"*. Press Enter (or **Add**).

A mark is never drawn into the video as it is: if you want a circle there, say "circle this".
The change starts at your note's moment (or covers its range) unless your words name another
moment ("when I say deploy").

Notes **queue up** in the **Changes** list; edit, reorder or remove them (on Android, swipe to
remove, long-press to reorder). When you're done, press **Send 3 changes to …**: they go together,
as one message, to the chat that made the video (if it's gone or archived, to the chat you have
open), with a small `.sbnotes.json` file the agent's tool reads. `@` mentions in notes work as in
any message.

The agent goes through every note, makes the changes, looks at each place, and delivers the next
version. While the viewer is open a banner says "Version 4 is ready" with **Show**: nothing
switches under you. The new version opens with **What changed in version 4**: one line per note,
done, partly done (with why) or not done (with what it can do instead), and a time that jumps to
the change. If the agent has a question meanwhile, a banner says "The agent has a question".

- **Older versions:** the stepper keeps the playhead at the same moment, so you can flip between
  two versions. You add notes only on the newest one, but notes you queued on an older version
  can still be sent ("These notes are on version 2; the agent will match them to the newest").
- **Drafts are kept** on this device, through closing the viewer or the app. Notes you haven't
  sent stay on the device you wrote them on.

<!-- source: Sh1d0w/switchboard:src/VideoViewer.qml; Sh1d0w/switchboard:src/videoreview.cpp; Sh1d0w/switchboard:src/VideoChangesHeader.qml; switchboard-android PARITY.md "Video review and big uploads"; runner/video/notes.ts -->

## Download

The viewer's Download menu has:

- **Video**: the full-quality file. On an older version this row reads "Full-quality file no
  longer kept", and the **Preview copy** (the 720p or 540p copy the viewer plays) is offered
  instead.
- **Captions (.srt)**, when the video has a captions file.
- **This frame (.png)**.

**Only the newest version keeps its full-quality file.** When the agent delivers a new version,
the previous one's full-quality file is deleted for good; every version keeps its preview copy,
poster and captions, so you can still watch and compare them all. Download what you want to keep
before you send the next round of notes, or ask the agent to render that version again.

Deleting the video (or its chat) removes all its versions and files.

<!-- source: internal/core/video.go (retire); Sh1d0w/switchboard:src/VideoDownloadMenu.qml -->

## Limits

- A project's sources add up to at most 3 hours, and at most 50 files.
- The finished video is H.264 and AAC in MP4, up to 2160p and 60 fps.
- A notes file holds at most 50 notes of 2,000 characters each.
- A chat still on a runner from before this feature can't edit videos and says so: start a new
  chat for it.
- A delivered video is changed only by its agent delivering a new version: you can't edit it as
  a page.

<!-- source: runner/video/ingest.ts (MAX_SOURCE_SECONDS); runner/video/tool.ts (doNew); runner/video/render.ts (encFor); runner/video/notes.ts (MAX_NOTES); internal/core/tools.go ("video runs in your container"); internal/store/bigfiles.go (ErrVideoKind) -->
