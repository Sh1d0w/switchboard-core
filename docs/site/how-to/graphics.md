---
title: Graphics and diagrams
description: Ask an agent for app store screenshots, a feature graphic, a social card, an infographic or a diagram of a system; what it makes, how it checks them, and how to ask for changes.
sidebar_position: 7.5
tags: [how-to, graphics, agents]
---

# Graphics and diagrams

Agents can make still graphics: a set of app store screenshots with your real screens in a phone
frame, a Play Store feature graphic, a card for a blog post or social media, an infographic of
numbers and steps, or a diagram of a system with users, browsers, servers and databases. Ask in
your own words; you don't have to name a skill or a tool. The PNGs come back in the chat.

![Three phone screenshots for a store listing: a headline over the real screen in a phone frame, numbered notes pointing at parts of it, and a page with a diagram and numbers](../assets/graphics-store.png)

## Asking for one

- *"Make 5 Play Store screenshots and the feature graphic for the Android app."*
- *"A square infographic for the blog post: how a checkout request flows, and the p95 going from
  1.8 s to 240 ms."*
- *"A diagram of our architecture for the README."*

Say where it goes (a store, a post, a slide) if the size matters, which screens or features to
show, the brand colour, and whether it should be dark or light.

## What the agent does

It loads the `graphics` skill, then:

1. **Takes the real screens** when the graphic shows the app: it runs the app in its container
   and screenshots it at a phone's or a browser's size (the `record` tool). It doesn't mock
   screens up.
2. **Writes a short source**: a headline, a subtitle, the picture and the device it sits in,
   notes that point at places on the screen, badges, or blocks of numbers, steps, a timeline, a
   comparison, bars or a diagram. The design is Switchboard's: nine themes, a gradient on the
   words that matter, soft glows, phone, browser, laptop and window frames, Lucide icons.
3. **Draws it** with the `graphic` tool and gets a sheet of the pages back with what doesn't
   fit: a headline over three lines, blocks shrunk too small to read, a blurry or missing
   picture, notes that overlap, anything past the edge. It fixes those and looks again.
4. **Sends** the PNGs.

![A 1024×500 feature graphic: the headline and badges on the left, the app's chat in a phone on the right](../assets/graphics-feature.png)

## Diagrams

A diagram is a list of things and the arrows between them. Users, browsers, phones, laptops,
servers, databases, clouds and agents are drawn as pictures of themselves, anything else as a
box with an icon; the arrows are labelled, dashed for a way back or an aside. The same diagram
block works in a [plan](../concepts/artifacts.md#plans), so a plan's architecture section is
drawn too.

## Asking for changes

Ask in the chat: *"shorter headlines"*, *"use our green, #12a150"*, *"swap the second and third"*,
*"point at the search bar"*. The agent edits the same source
(`/work/.scratch/graphics/<name>/graphic.txt` in its workspace) and draws it again.

## Sizes

- Phone screenshots: 1080×1920 (Google Play), or any size such as 1290×2796 (App Store 6.7").
- Play Store feature graphic: 1024×500; tablet: 1600×2560.
- Social and blog: 1200×630, 1080×1080, 1080×1350, 1080×1920.
- Slides and wide infographics: 1920×1080.

<!-- source: internal/core/skills/graphics.md, runner/graphic/tool.ts, runner/graphic/engine.js, runner/graphic/blocks.js -->
