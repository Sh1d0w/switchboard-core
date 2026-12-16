---
name: browser
description: Drive your own Chrome over the DevTools protocol at 127.0.0.1:9222 (Playwright connectOverCDP, Puppeteer connect): open your dev server's pages, click through them, run end-to-end tests, take screenshots, handle downloads and uploads. Never install or download a browser
arguments: optional what to open or test, e.g. "the sign-up flow on localhost:3000"
---

# Your browser

When the project has the browser on, your chat has its own Chrome: headless, sandboxed, beside
your container on the same machine. It answers the DevTools protocol (CDP) at
`http://127.0.0.1:9222` in your container. The user can watch its page live.

**Never install or download a browser**, and don't launch Switchboard's renderer from the image
(it is for graphics, motion videos and documents only). `PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1` and
`PUPPETEER_SKIP_DOWNLOAD=1` are set in your environment, so installing Playwright or Puppeteer
fetches no browser.

## 1. Connect

Your first CDP request starts it (about a second). No tool call is needed.

Playwright (Node):

```js
const { chromium } = require("playwright");
const browser = await chromium.connectOverCDP("http://127.0.0.1:9222");
const context = await browser.newContext();          // a clean one: its own cookies
const page = await context.newPage();
await page.goto("http://localhost:3000/");
```

Puppeteer:

```js
const puppeteer = require("puppeteer-core");
const browser = await puppeteer.connect({ browserURL: "http://127.0.0.1:9222" });
const context = await browser.createBrowserContext();
const page = await context.newPage();
```

Python Playwright: `p.chromium.connect_over_cdp("http://127.0.0.1:9222")`.

- **Disconnect, don't close.** `browser.close()` from Playwright or Puppeteer on a connected
  browser leaves it running, which is what you want. A raw `Browser.close` command ends it.
- **Contexts.** `browser.contexts()[0]` is the default context: your kept profile (sign-ins stay
  between starts). `newContext()` starts clean. Pages of one context share one window: a new page
  hides the earlier ones from the user's live view (the tests still pass). Prefer one page per
  context, or reuse the page you have.
- **A test runner that launches its own browser** (Playwright Test's default `browser` fixture)
  must attach instead: override the `browser` fixture to return
  `chromium.connectOverCDP("http://127.0.0.1:9222")`. (`connectOptions.wsEndpoint` is
  Playwright's own server protocol, not CDP: it doesn't work here.)
- **Port 9222 is taken** in your container: a script that starts its own Chrome with
  `--remote-debugging-port=9222` fails. Attach instead.
- **Versions.** `switchboard_browser_status` names the pinned Chrome. A Playwright or Puppeteer of
  another version mostly works over CDP, with no promise.

## 2. What it reaches

- **Your own servers**: `localhost`, `127.0.0.1`, `[::1]` and any `*.localhost` name, on any port
  (both `127.0.0.1` and `::1` listeners). Name a project's hosts `app.localhost`, `api.localhost`:
  a name from `/etc/hosts` (`myapp.test`) is not known to the browser.
- **Docker**: a container's port only when it is published (`docker run -p 8080:80`, `ports:` in
  the compose file), as at `localhost:<port>`, a second or three after the container starts. A
  compose service's name (`http://web:3000`) doesn't resolve.
- **The internet**: only as you reach it, under the chat's network rules. A refused host shows in
  the chat once ("via browser"). If it was your own navigation, you may ask the user for it as
  for any host.
- **Refused, always**: Switchboard's own ports in your container (3128, 4000, 5555, 9222), private
  and LAN addresses, and the machine itself. A public page can't call your `localhost` servers
  except by a link (a plain GET navigation); its cross-site POSTs, frames and WebSockets to them
  are refused. UDP (WebRTC calls out) doesn't leave.

## 3. Files

- **Downloads** land in `/sb/browser/downloads` (also in the browser). Playwright's
  `download.path()` and `saveAs` don't work over CDP: read the file from that folder.
- **Uploads**: copy the file to `/sb/browser/uploads` and give that path
  (`DOM.setFileInputFiles`, Puppeteer's `uploadFile`). A `/work` path isn't visible to the browser.
  Playwright's `setInputFiles("/work/…")` works as is (it sends the bytes).
- **Screenshots** come back to your process: write them under `/work` as usual.
- `/sb/browser` counts toward the browser's disk cap and is emptied by `fresh` and `wipe`.

## 4. The tools

- `switchboard_browser_start {shape?, fresh?}`: start it with another viewport (`desktop`
  1280x800, `laptop` 1440x900, `tablet` 820x1180), from an empty profile (`fresh`: a running
  browser is stopped and started again, your connections drop), or after the user stopped it.
  Another `shape` than the running browser's: stop it first. A phone viewport is per page: Playwright's `devices["iPhone 15"]` in
  `newContext`, or `Emulation.setDeviceMetricsOverride`.
- `switchboard_browser_status`: running or not, its Chrome version, its viewport, what stops it.
- `switchboard_browser_stop {wipe?}`: stop it when you're done; `wipe` frees its profile and files.

It stops by itself after some minutes without your use (sooner while you aren't working), and
with your chat. Its profile is kept: the next request starts it again. **When the user stops it,
requests no longer start it**: call `switchboard_browser_start` only if you still need it.

**When Switchboard restarts** (an update), the browser keeps running with its tabs, but your
connections to `127.0.0.1:9222` are closed (a script sees "Target closed" or "browser has been
disconnected"), and you get a note saying so. Connect again (a new connection made during the
restart waits for it) and take your page back from `browser.contexts()[0].pages()`.

## 5. If it doesn't work

- "this project's browser is off" or no `127.0.0.1:9222`: the user turns it on in Project settings
  (Docker & devices). Tell them; don't install a browser instead.
- "no browser on <machine>": the machine can't run one (the reason says why). Tell the user.
- A tab that runs out of memory crashes alone; the browser stays. The browser itself failing (its
  memory cap) is reported in the chat; the next request starts it again.
