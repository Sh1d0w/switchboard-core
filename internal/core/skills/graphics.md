---
name: graphics
description: Make still graphics as PNGs: app store screenshots (a screen in a phone, browser or laptop with a headline and numbered notes), a store feature graphic, a social or blog card, a poster, an infographic (stats, a flow, a timeline, a comparison, bars) or a diagram of a system (users, browsers, phones, servers, databases, clouds, agents and arrows). Draws them with switchboard_graphic in a finished design
arguments: optional what to make, e.g. "5 Play Store screenshots from these screens"
---

# Make graphics

`switchboard_graphic` draws graphics from a short **source** you write: settings, a title, a
subtitle and fenced blocks. The design (layout, type, colours, glows, device frames, icons,
arrows) is done for you and looks finished; your job is **the words, the pictures and the
choice of pieces**. Don't draw graphics in HTML, SVG or a plotting library: they come out
plain. Notes the user added after `/graphics` come first.

No `switchboard_graphic` among your tools (a project's coordinator has no shell): start an
agent for the graphics and tell it to load this skill; it takes the screens and draws them.

## 1. Steps

1. **What it's for, and its size.** Store screenshots: `size: phone` (1080×1920). Play Store
   feature graphic: `size: feature` (1024×500). Social card: `og` (1200×630). Square post:
   `square`. A slide or a wide infographic: `wide` (1920×1080). Portrait post: `portrait`. Or
   `WxH`.
2. **Pictures of the real thing.** A store screenshot shows the real app: take its screens first
   (the `record-flows` skill: a `screenshot` at the device's size, scale 2, in the chat's
   browser) and put them under `/work`. Never mock a screen up in HTML. Graphics are drawn
   offline by Switchboard's renderer (the tool's own, not yours to run: your browser is the
   chat's): pictures come from `/work`, never from a URL.
3. **Write the source** and render: `switchboard_graphic` with `name` and `content`. It saves
   the source as `/work/.scratch/graphics/<name>/graphic.txt`; to change it, edit that file and
   call again with `file`.
4. **Look at the sheet** it returns and read its problems. Fix every one (shorter words, fewer
   items, another layout) and render again until there are none and the sheet looks right.
5. **Attach** the PNGs (`switchboard_attach`, one call each).

## 2. The source

Pages are split by a line `---`. In a page:

```
size: phone
theme: midnight
brand: Acme
logo: /work/assets/logo.png
kicker: Plans the work
# It plans the work and **starts the agents**.
One message to the coordinator; it splits the job and runs agents in parallel.
image: /work/.scratch/shots/chat.png
note: top-right | Two PRs opened by agents
note: bottom-left | Ask anything, any model
```

| Line | What it does |
| --- | --- |
| `# Title` | The headline. 3–8 words. `**two words**` in it are drawn in the accent gradient: the words that matter. |
| a plain line | The subtitle: one short sentence. |
| `kicker:` | A small pill above the title: the section or the feature, 1–3 words. |
| `image:` | A picture under `/work` (PNG, JPEG, WebP, SVG), shown in a device. |
| `device:` | `phone`, `browser`, `laptop`, `window` or `plain` (no frame). Default: phone for a tall picture, browser for a wide one. |
| `url:` | The address in a browser frame. |
| `note:` | A numbered label with an arrow to a place on the picture: `place \| text`; place is `top-left`, `top`, `top-right`, `left`, `center`, `right`, `bottom-left`, `bottom` or `bottom-right` (where on the screen the thing is). 1–3 a page, 2–6 words each. |
| `badges:` | Short chips under the subtitle: `Self-hosted · No accounts · Open source`. |
| `theme:` | `midnight`, `aurora`, `sunset`, `carbon` (dark); `ocean`, `paper`, `mint`, `candy`, `mono` (light). |
| `accent:` | `#hex`: the brand colour (else the theme's); the glows and the headline's gradient take it too. |
| `font:` | `sora`, `inter`, `manrope`, `montserrat`, `lato`, `bebas`, `league spartan`, `comfortaa`. |
| `brand:`, `logo:` | The product's name and logo, on the page. |
| `layout:` | Usually leave it out. `card` (headline over a device), `banner` (text left, picture right), `poster` (headline over blocks), `center`. |
| `align: center` | Centres the headline. |
| `footer:` | A small line at the bottom. |

`size`, `theme`, `accent`, `font`, `brand`, `logo` and `device` carry over to the next pages:
set them once on the first page.

### Blocks: infographics and diagrams

Fenced blocks (as in a plan) draw infographics; one item a line, fields split by `|`:

- ```` ```stats ````: `value | label | change` — 2–4 numbers (`-87%` on a time is good news).
- ```` ```flow ````: `Lane: step -> step -> step`; `a | b` are two steps side by side; mark a
  step `(new)`, `(done)`, `(now)`, `(removed)`; `step :: detail` adds a line under it.
- ```` ```steps ````: `title | detail | who or state` — numbered steps.
- ```` ```timeline ````: `when | what | who`; end `what` with `(done)` or `(now)`.
- ```` ```compare ````: first line `| Before | After`, then `aspect | one | other`.
- ```` ```bars ````: `label | value | note`.
- ```` ```layers ````: `layer | part, part, part` — a stack, top to bottom.
- ```` ```cards ````: `title | one sentence | state`.
- ```` ```diagram ````: a system. Things as `kind: Name :: detail`, then arrows
  `A -> B : label` (`-->` dashed, `<->` both ways). Kinds draw as pictures: `user`, `users`,
  `browser` (its detail is the address), `phone`, `laptop`, `server`, `database`, `cloud`,
  `agent`; anything else is a box with an icon picked from its name. 3–8 things; the arrows go
  inside the fence and name things as written after their kind. Keep an arrow's label to one
  to three words: labels are kept off the things, and one with no room is reported.
- `:name:` at a line's start picks its icon (`:rocket: Launch`): rocket, users, server,
  database, smartphone, globe, shield-check, credit-card, bug, workflow, chart-column, clock,
  calendar, flag, target, mail, bell, lightbulb, package, code, lock, zap, sparkles, bot.

```diagram
user: You
agent: Coordinator
agent: Reviewer
server: Your server :: self-hosted
You -> Coordinator : one message
Coordinator -> Reviewer : review
Coordinator -> Your server : PR #214
Reviewer --> Coordinator : fixes
```

A page with blocks and no picture is an infographic: a title, one subtitle and **one or two**
blocks. More goes on another page.

## 3. What makes it good

- **One idea a page.** A store screenshot sells one feature: its headline says what the user
  gets ("Approve from anywhere"), not what the screen is ("Settings screen").
- **Short words.** The title is read in a second at thumbnail size: 3–8 words. Subtitles one
  line or two. Labels 1–4 words.
- **A set looks like a set.** Store screenshots: the same theme, accent, font and device on
  every page; one feature each; the best one first.
- **Real pictures, sharp.** Take screens at the device's size or larger; the tool says when one
  is blurry.
- **Notes point at real things** on the screen: place each where its thing is.
- **Contrast.** A dark app's screens read best on a dark theme with a bright accent; a light
  app's on a light theme.
- Never invent numbers, reviews, logos or ratings. Use the product's real name and logo.

## 4. Store sizes

- Google Play: phone screenshots 1080×1920 (`phone`), 2–8; feature graphic 1024×500
  (`feature`: the headline beside the app's best screen, so give it an `image:`); tablet
  1600×2560 (`tablet`).
- App Store: 1290×2796 for 6.7" (`size: 1290x2796`).
- Social: `og` 1200×630, `square` 1080×1080, `portrait` 1080×1350, `story` 1080×1920.
