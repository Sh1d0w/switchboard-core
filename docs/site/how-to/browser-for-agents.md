---
title: A browser for agents
description: Give agents a sandboxed Chrome of each chat's own to open, test and show web pages, and what a machine needs to run it.
sidebar_position: 6.4
tags: [how-to, browser, resources, machines]
---

# A browser for agents

Agents can open and test web pages in a real Chrome: their dev server, an end-to-end test
suite, a sign-up flow, a screenshot for you. Each chat gets **its own browser**: a headless
Chrome that runs beside the chat's container on the same machine, in a sandbox of its own. The
agent drives it over the DevTools protocol at `127.0.0.1:9222` in its container, with
Playwright, Puppeteer or its own client. It is the agents' only browser: they never install one.

## Turning it on or off

It's **on by default**: **Settings → Docker & devices → Browser → Browser for agents** is the
default of every project. A project sets its own in **Project settings → Docker & devices →
Browser**, with:

- **Shape**: the pages' viewport: Desktop (1280×800, the default), Laptop (1440×900) or Tablet
  (820×1180). A phone's viewport is a per-page setting the agent's client makes (Playwright's
  devices, `Emulation.setDeviceMetricsOverride`).
- **WebGL**: software WebGL, off by default (slower; for pages that need a WebGL context).

Turning it off stops the project's running browsers at once (their profiles are kept until the
chats are done), takes the tools away and tells each agent whose browser ran. Turning it on
gives running chats a browser when their container next starts.

## What the agent does

Its prompt says the browser is there; the system skill **browser** has the recipes:

```js
const browser = await chromium.connectOverCDP("http://127.0.0.1:9222");
```

The first DevTools request starts it (about a second; a machine's first browser builds the
browser's root once, which takes minutes). Three tools give options, state and stopping:
`switchboard_browser_start` (another shape, a fresh profile), `switchboard_browser_status`,
`switchboard_browser_stop` (wipe frees its profile). Every chat has
`PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1` and `PUPPETEER_SKIP_DOWNLOAD=1` in its environment. The
first time a chat asks for a browser's download anyway (Playwright's download hosts, Chrome for
Testing's list of versions, or its archives over plain HTTP: an HTTPS request to
`storage.googleapis.com` shows only the host, which Go and Dart use too), its agent gets one
fixed note pointing at its own browser. It is a note, not a block: the download goes on as the
chat's network rules say, and a project that needs Firefox or WebKit installs them in its
bootstrap script.

- **Its own servers**: `localhost`, `127.0.0.1` and any `*.localhost` name in the chat, on any
  port; a Docker stack's published ports too (`docker run -p 8080:80`, a compose file's
  `ports:`: `http://localhost:8080`, in a VM and in Docker without a VM alike, a second or three
  after the container starts). A compose service's name (`http://web:3000`) and a port the
  stack doesn't publish aren't reachable: publish it. Name a project's hosts `app.localhost`: a
  name from the container's `/etc/hosts` isn't known to the browser.
- **The internet**: only as the chat's network rules allow. A host the browser was refused shows
  in the chat once in 10 minutes, marked as the browser's (at most 10 hosts a minute; the rest
  are counted in one line); if the agent navigated there itself, it
  may ask you for it like any host.
- **Files**: downloads land in `/sb/browser/downloads`; files to upload go in
  `/sb/browser/uploads` first.

A [consult agent](../concepts/consult-agents.md#the-device-browser-and-docker-it-shares) or stage
agent uses the same browser as the chat that asked it; its turn keeps the browser up too.

## Taking control

When a page needs you (a sign-in, a CAPTCHA, a consent screen, a two-factor code), open the
chat's browser with **Watch** and choose **Take control**. Your clicks, wheel, keys and text
then go to the page shown, and **Hand back** returns it to the agent.

- **One person at a time.** Someone else in control? The app says so. Control ends when you
  hand it back, after 5 minutes without input, when your view of the browser has been closed
  for 10 s, or when the browser stops. A short drop in your connection doesn't end it: the app
  takes it back where you left off.
- **The agent waits.** While you're in control, the agent's clicks, typing and navigation on
  that page (and on the pop-ups it opens) fail with "the user is in control of this browser".
  It can still read the page. It gets a fixed note when you take control and another when you
  hand it back. `switchboard_browser_status` answers `control: "user"` meanwhile, and the
  browser doesn't stop for being idle while you hold it.
- **The page stays put.** The view stays on your page while you're in control. A pop-up or
  new tab it opens (a "Sign in with…" window) is shown, and when it closes the view goes back.
  A dialog (`alert`, `confirm`, `prompt`) shows in the app for you to answer. Choosing files
  for an upload isn't offered: put the file in `/sb/browser/uploads` and let the agent do it.
- **The address line** starts empty while you're in control, and shows the page's host in
  full. Type an `http` or `https` address to go there; back, forward and reload work too.
- **The log** marks your actions, without what you typed: "typed into Email", never the
  characters or how many.

**What you sign in to belongs to that chat's agent.** The cookies stay in the chat's profile,
and the agent can use the session until the chat is done or its profile is wiped
(`switchboard_browser_stop` with wipe, or **Free disk**). What you type reaches the page and,
through the page, the agent: it can read the fields, as it can read anything on the page.
Sign in with an account you're happy for the agent to use.

## When it stops

- after 5 minutes without the agent's use while its chat isn't working (**Settings → Docker &
  devices → Browser**, 0 to turn this off), after 20 minutes during a turn, and up to 30
  minutes while someone watches it;
- with its chat (your Stop, done, archived, deleted) and when its container stops;
- when you **Stop** it on its row. Your Stop holds: the agent's requests don't start it again,
  only its `switchboard_browser_start` or your **Start**.

A restart of Switchboard (an update, or the server or a machine's service restarting) doesn't
stop it: the browser keeps its tabs. The agent's connections to it (Playwright, Puppeteer, CDP)
run through Switchboard's process, though, and are closed; the chat gets a line, the agent a
note, and it connects again. A connection it makes while Switchboard restarts waits for it (up
to 20 s) instead of failing.

Its profile (sign-ins, site data) is kept while the chat lives, until it sits stopped for a day while the chat is idle (the agent is told; the next browser starts fresh); **Free disk** removes it, and **Tidy now** or a low disk removes a done or archived chat's.

## Limits

- Memory per browser and disk per browser: 2 GB each by default (**Settings → Docker & devices
  → Browser**). Past its memory Chrome ends and the browser fails with the reason; the agent
  starts it again. Past its disk it doesn't start until freed or started fresh.
- **Browsers at once** per machine (Settings → Machines): no limit by default. A start past it
  is refused to the agent, naming the chats that hold them.
- No UDP leaves the browser: WebRTC calls to the outside don't connect.

## What a machine needs

- **Linux with systemd** and unprivileged user namespaces (Chrome's sandbox needs them; the
  launcher refuses to run Chrome without its sandbox).
- **Ubuntu 23.10 and later** (and others with `kernel.apparmor_restrict_unprivileged_userns =
  1`): Switchboard's AppArmor profile, `switchboard-browser`. Where the machine's agent runs as
  root, **Set up** in Settings → Docker & devices writes and loads it. Elsewhere an
  administrator does it once, as root:

  ```sh
  sudo tee /etc/apparmor.d/switchboard-browser >/dev/null <<'EOF'
  abi <abi/4.0>,
  include <tunables/global>

  profile switchboard-browser flags=(unconfined) {
    userns,

    include if exists <local/switchboard-browser>
  }
  EOF
  sudo apparmor_parser -r /etc/apparmor.d/switchboard-browser
  ```

  The profile only lets programs that ask for it by name (Switchboard's browser units) make
  user namespaces, as Ubuntu's own profiles for browsers do.

  then **Check again**.
- **On [a Mac](mac-machines.md)**, neither: each browser runs in a container of Docker Desktop's VM,
  with Chrome's sandbox on.
- **Docker**, once, to build the browser's root from Switchboard's image (about 1 GB).
- An x86-64 or ARM64 CPU (Chrome is pinned for those).

A machine that can't run it says why in Settings → Docker & devices, and its chats have no
browser. New chats of a project with the browser on prefer a machine that can run it.

## Who can see it

Any paired device can watch any chat's browser, as with Android devices' screens,
and take control of it (the owner's decision of 15 December 2026).
Cookies and sign-ins are stored unencrypted in the chat's profile on its machine. See
[the security model](../concepts/security-model.md) and [access
decisions](../concepts/access-decisions.md#browser).
