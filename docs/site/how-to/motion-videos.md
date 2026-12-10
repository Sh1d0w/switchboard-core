---
title: Motion graphics videos
description: Ask an agent for a video cut to your music, an animated presentation, a promo or an explainer; what it makes, how it stays on the beat, and how to ask for changes.
sidebar_position: 7
tags: [how-to, video, agents]
---

# Motion graphics videos

Agents can make videos: a vertical video for a song with big words landing on the beat, a lyric
video, a presentation that animates slide by slide, a product promo, an explainer with arrows
and circles on your screenshots. Ask in your own words and attach the music or pictures; you
don't have to name a skill or a tool. The video comes back in the chat, where it plays with its
sound, and you can ask for changes in the same conversation.

## Asking for one

- *"Make a cool vertical video for this track for TikTok, big bold text on the beat, make it pop
  at the drop. Title it NIGHT DRIVE."* (with the MP3 attached)
- *"Turn these five points into a 30-second animated presentation, 16:9, clean look."*
- *"A 20 s promo for our app with this screenshot: point at the new search bar."*

Say the format if it matters (vertical for TikTok, Reels and Shorts; wide for YouTube or a
screen; square), the words you want on screen, the colours or mood, and how long. Without music
the video is silent: the agents have no music library, so attach a track for a music video.

## What the agent does

It loads the `motion-video` skill, then uses the `motion` tool in its container:

1. **Listens** to the music with an analysis: the tempo, where each beat and bar falls, the
   sections and the drops. It can't hear, so this is how it knows the music.
2. **Starts from a template** fitted to the song: a scene every two bars, a build into the
   drop, the biggest moment on it, an end card to the last note.
3. **Writes your video**: your words in each scene, the layouts (kinetic words, titles,
   statements, lists, numbers counting up, charts, quotes, pictures and clips with annotations,
   a visualizer, an end card), the theme and colours.
4. **Looks** at stills of each scene, fixes what's wrong, renders the video, and looks at frames
   from the video itself with a check of how many of its hits land on a beat.
5. **Sends** the MP4 and tells you what happens when (the drop, the sections).

A 45-second 1080×1920 video takes about a minute and a half to render.

## Showing off an app

Ask for a video of your app or website (*"a slick video showing off our todo app, cut to this
track"*) and the agent films the real thing: it starts the app in its container with realistic
data, records each flow (typing a task, ticking it off) on a 1080×1920 screen with the page
zoomed to its phone layout, so the app fills the frame, sharp. It then cuts those clips to the
music: each step in a phone or browser window floating on the background, cropped to the part of
the screen that matters, with a short line above it, the camera flying in on the detail as it
happens, and the app's name and the end card in between. It shows only what the app really
does.

## Staying on the beat

Every time in a video can be a music time: "bar 5", "the drop", "two beats after the drop".
Cuts fall on bars, words on beats, and the impacts (a word slamming in, a flash, a shake) are
timed to land on the beat rather than start on it. The music is cut once to a WAV that's both
analysed and put in the video, so what you see and hear line up: a test renders a white flash on
every beat and checks each flash against the beats found in the finished file's own sound
(within 50 ms).

## Asking for changes

Ask in the chat: *"make the title bigger"*, *"put 'HANDS UP' at the drop"*, *"blue instead of
pink"*, *"slower at the start"*. The agent edits the same composition
(`/work/.scratch/motion/<name>/video.js` in its workspace), renders again and sends the new
video. The workspace, and so the composition, lasts as long as that agent's chat; a video you
want to keep editing much later, ask it to commit the composition to one of your repositories.

## Limits

- Up to 10 minutes of video; the file is kept under about 40 MB, so it's quick to send and
  play. To edit footage you filmed, see [Edit videos with an agent](edit-videos.md).
- Fonts: Inter, Montserrat, Lato, Open Sans, Manrope, Sora, Bebas Neue, League Spartan,
  Comfortaa, JetBrains Mono, Courier Prime, colour emoji, the Helvetica, condensed Helvetica,
  Avant Garde, Palatino and Century Schoolbook clones and DejaVu are in the image; a font file
  you attach can be used too.
- A clip's own sound isn't used; the music is the soundtrack.
