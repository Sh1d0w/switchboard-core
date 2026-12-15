// Package chatweb runs agents' browser: a sandboxed Chrome for Testing per chat, in a
// transient systemd unit of its own beside the chat's container on the chat's machine, as
// internal/chatdev runs Android devices (and sharing internal/sidecar with it). The unit's
// whole filesystem is a read-only root built once per machine (images/browser plus the pinned
// Chrome, browser.lock); the chat's profile, cache, shared folder and sockets are bound into
// it. The launcher (`swbctl browser launch`) is the unit's main process: it starts Chrome,
// refuses to go on unless Chrome's own sandbox is active, serves its control and debugging
// sockets, and stops it by its own clock. Measurements quoted in comments are the browser
// spikes' (browser-spikes/RESULTS.md, S1 to S5, 2026-12-15).
package chatweb
