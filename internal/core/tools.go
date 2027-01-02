package core

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/osutil"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func obj(props map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

var allTools = []ToolDef{
	{"spawn_agent", "Start an agent with its own container and git branch to do one self-contained task. Returns the agent's id. Its report, and any question it has, arrive as messages: a coordinator ends its turn and is woken by them; another agent waits with wait_for_messages. More work on what an agent you started already did (a fix, a screenshot or video of it, more tests) goes to that agent with send_message instead while it can take it (a coordinator's state note says so on its line): it goes on in its own workspace and branch, with what it learned.",
		obj(map[string]any{"role": str("Short role name, e.g. 'tester', 'backend', 'reviewer'"), "task": str("Complete task description: goal, relevant files, constraints, definition of done"), "title": str("Optional: the agent's title, which the user sees: 2 to 6 words naming the work (e.g. 'Fix login redirect'), without constraints such as read-only (those go in the task). Give one: without it, an agent on a Claude subscription is titled with its task's first line, cut short"),
			"model":   str("Optional: a model id or name from \"Models you can give agents\" (e.g. 'Opus 5.5'), or the id in a model the user mentioned ([model \"…\" on account \"…\", id \"…\"] in the user's own message). Left out: the project's default agent model, or yours when none is set; in the coordinator, the model the user mentioned when no agent was started on it yet (with several, or once one runs it, name the model). \"default\": that default although the user mentioned a model (work the mention isn't for)"),
			"effort":  map[string]any{"type": "string", "enum": effortLevels, "description": "Optional: the agent's reasoning effort, only when the user asked for one; a level its model takes (\"Models you can give agents\" lists them). Left out: the project's effort for its default agent model when it runs that and one is set, else yours when it runs your model, else its model's default"},
			"todo":    str("Optional, give it whenever you keep a todo list: the exact text of the item this agent is for. Switchboard then shows on the item how the agent stands and completes it once the agent's pull requests are merged and it's done. Don't reword the item afterwards: that drops the link"),
			"pending": str("Optional: the id of the pending spawn (ps_…, from Switchboard's state note) this agent is for, when you start one; it's then no longer listed. Without it, only a pending spawn with the very same task is")}, "role", "task")},
	{"stop_agent", "Stop an agent you started, and its own agents, as the user's Stop does: its turn ends, its waiting messages and timers go, and it stays stopped. Its workspace and branch are kept; a message from you brings it back. Use it for an agent that shouldn't go on: started by mistake (the wrong model, the same task twice), or work the user called off. Never message an agent to 'stand down' instead. Then tell the user.",
		obj(map[string]any{"agent": str("The id of the agent you started"), "reason": str("Why it's stopped, in a sentence (the agent reads it if it's brought back)")}, "agent", "reason")},
	{"send_message", "Send a message to another agent in this project (your parent, an agent you started, or a sibling). It reaches a busy agent after its current step, so you can steer your agents mid-task; an idle or finished agent you started picks it up in a new turn, in its own workspace and branch.",
		obj(map[string]any{"to": str("Agent id"), "text": str("Message"), "urgent": map[string]any{"type": "boolean", "description": "Only for a message to the agent that started you: true when it must act now (you need a decision or another agent, or something other agents depend on changed). Otherwise your message (progress, a finding) waits for its next turn, and reaches it at the latest when you wait for an answer or your turn ends."}}, "to", "text")},
	{"wait_for_messages", "Wait for messages or reports from other agents (or the user). Returns as soon as something arrives, or after the timeout. Use this instead of sleep. A message too long for a tool result comes back as its mail id and a short summary; its full text arrives as a prompt at your next turn or can be read now with switchboard_read_mail.",
		obj(map[string]any{"timeout_seconds": map[string]any{"type": "integer", "description": "Max seconds to wait (default 90, max 240)"}})},
	{"read_mail", "Read the whole text of a stored message or report by its mail id (named in a long-message notice, a wait_for_messages answer, or a report's confirmation): one you received, or one you sent. Paged so a page stays well under the tool-result cap (at most limit bytes and 1500 lines): pass offset (default 0) and limit (default 24000, max 32000), and continue with the offset the answer gives. Secret values are masked. The full text stays stored after the sender ends, is archived, or its disk is freed. Reading a message doesn't deliver it: it still comes with the delivery (a tool result if it is busy and there is room, otherwise the prompt at your next turn), which says so when you read it whole.",
		obj(map[string]any{"id": map[string]any{"type": "integer", "description": "The mail id (the N in mail #N)"},
			"offset": map[string]any{"type": "integer", "description": "Byte offset to start at (default 0)"},
			"limit":  map[string]any{"type": "integer", "description": "At most this many bytes (default 24000, max 32000; a page also ends after 1500 lines)"}}, "id")},
	{"wait_for", "Wait for something in your container instead of sleeping: a line in a log file (file + pattern), a port that accepts connections (port), or a process that ends (pid). " +
		"Returns as soon as it's there, when the job writing the log has ended without it (nothing has the file open for writing any more), when a message arrives for you, or after timeout_seconds, with the log's last lines. Start the build or server in the background first, writing to a log " +
		"(setsid nohup CMD > /work/.scratch/x.log 2>&1 < /dev/null &), then wait_for it. Use this instead of sleep N. " +
		"For a longer wait on something outside your container, set_timer and end your turn (it doesn't keep your container awake: a job in it needs wait_for).",
		obj(map[string]any{"file": str("A log file to watch (with pattern)"), "pattern": str("A regular expression; returns at the first line that matches, e.g. BUILD SUCCESSFUL|BUILD FAILED"),
			"ignore_case":     map[string]any{"type": "boolean", "description": "Match the pattern in any case (error matches ERROR and Error)"},
			"port":            map[string]any{"type": "integer", "description": "A TCP port on this container to wait for (a server coming up)"},
			"pid":             map[string]any{"type": "integer", "description": "A process to wait for to end"},
			"timeout_seconds": map[string]any{"type": "integer", "description": "At most this long (default 120, max 280)"}})},
	{"list_agents", "List the agents in this project with their role, status and model.", obj(map[string]any{})},
	{"team_status", "What the agents you started are doing right now: each one's status, todo list and latest steps. Use it to answer the user's questions about progress at once, without interrupting anyone.", obj(map[string]any{})},
	{"drop_pending", "Drop a pending spawn (a spawn_agent refused at the agent limit, listed in Switchboard's state note at the start of your turn) that is no longer wanted. Give the reason; tell the user when it was work they asked for. To start one instead, call spawn_agent once a slot is free.",
		obj(map[string]any{"id": str("The pending spawn's id (ps_...)"), "reason": str("Why it's no longer wanted, in a few words")}, "id", "reason")},
	{"report", "Deliver your result to the agent that started you. With a pull request open you stay on (Switchboard wakes you for conflicts, checks and reviews); without one it's your final action.",
		obj(map[string]any{"result": str("Summary: what you did, your branch, how you verified it, open issues"),
			"outcome":      str("What the user has now, in one plain sentence of at most 160 characters (\"Checkout answers in 240 ms instead of 1.8 s\"): it heads your work's card in the apps. No markdown, no \"Done\""),
			"not_shown":    str("Only when your change touches the user interface and you could not show it on screen: exactly why (the error output, the missing tool). Leave it out otherwise"),
			"not_verified": str("Only when you changed files and could not run your checks after your last change (or one still fails and it isn't yours): exactly why. Leave it out otherwise"),
			"uncommitted":  str("Only when your task says not to commit and you changed files: say so. Your uncommitted changes then go to the agent that started you with your report. Leave it out otherwise")}, "result")},
	{"mark_done", "Mark a chat done once its job is finished: it is archived and its container, workspace and home are freed for good (the transcript, artifacts and published branch stay). Call it ONLY after the user has confirmed the job is delivered and finished. Without chat it marks you (started agents only: after report, then end your turn). With chat it marks one of the agents you started. Everything must be committed first: it refuses while a workspace has uncommitted or unpublished work, while an agent it started is still working, or while it (or an agent of its own) has a question open to the user: wait for the answer, or close it first with close_question.",
		obj(map[string]any{"chat": str("Optional: the id of one of the agents you started. Leave out to mark yourself done")})},
	{"memory_read", "Read a project memory file: RULES.md (the user's rules), MEMORY.md (facts), notes/<topic>.md, work/<month>.md (the work log), archive/…", obj(map[string]any{"path": str("Path ending in .md")}, "path")},
	{"memory_write", "Create or replace a project memory file: the whole file in one validated call (at most 64 KB), so a tidy's rework of a file goes in one call. Memory is shared by all chats and models of this project. Every write is verified: if the file didn't take the content, it's rolled back and an error says so. The result reports what changed (bytes and lines before→after, and a short diff), plus a note pointing at notes/ when a line you write to MEMORY.md or RULES.md is over the length guideline (the write stands). Each write is a git commit in the project's memory repo, so any change can be rolled back.",
		obj(map[string]any{"path": str("Path ending in .md, e.g. notes/testing.md"), "content": str("Full new file content"), "reason": str("One-line reason, used as the commit message"), "force": forceArg}, "path", "content", "reason")},
	{"memory_edit", "Change project memory in place, safely alongside other agents: to replace, give `old` (exact text that occurs once) and `new`; to remove, give `old` and an empty `new`; to append a line, leave `old` out and give `new` (the file is created if missing). `old` and `new` both empty is refused: it never removes anything. Prefer this to memory_write for RULES.md and MEMORY.md. A line very like an existing entry is refused: update that entry instead. The change is verified after it's written and the file rolled back if it didn't take; the result reports what changed (a short diff; a refused change's error shows the change it attempted), plus a note pointing at notes/ when a line the edit leaves over the length guideline in MEMORY.md or RULES.md (the write stands). A fact may leave MEMORY.md only when a line saying the same stays, it's updated in the same edit, or its line stands word for word in a note or in archive/ (add it there first, then remove it here).",
		obj(map[string]any{"path": str("Path ending in .md: RULES.md (the user's rules), MEMORY.md (facts) or notes/<topic>.md"), "old": str("Exact text to replace or remove, which occurs once; leave out to append `new`"), "new": str("Replacement text; empty to remove `old`; without `old`, the line to append (not empty)"), "reason": str("One-line reason, used as the commit message"), "force": forceArg}, "path", "new", "reason")},
	memoryDeleteTool, // the memory tidy only
	{"feed_post", "Post one short item to the project's Dashboard feed: something the user should read when they next look (a digest, a list, an alert, a reminder, a note). " +
		"An item is not a report: keep it to a title and a short markdown body, and link the full report as an artifact. Posting again with the same key replaces that item and marks it unread again, so a daily digest doesn't stack up. " +
		"The feed is no place for secrets or instructions for other agents: it is text for the user to read.",
		obj(map[string]any{
			"kind":     map[string]any{"type": "string", "enum": []string{"digest", "list", "alert", "reminder", "note"}, "description": "digest: what changed since last time. list: a set of things (table). alert: something broke and needs a look. reminder: a due time. note: one thing to know."},
			"title":    str("One line of plain text, at most 120 characters"),
			"body":     str("Markdown, at most 8 KB: paragraphs, lists, tables, quotes, inline code, links. The full report stays an artifact, linked from here"),
			"severity": map[string]any{"type": "string", "enum": []string{"info", "attention", "urgent"}, "description": "Alerts only: every unread alert sits in the feed's \"needs a look\" band (the urgent ones marked)"},
			"labels":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "At most 6 tags, each at most 24 characters (shown grey)"},
			"key":      str("Optional: a stable key (a-z, 0-9, . _ / -, at most 64; not starting operator/) such as \"digest/storefront\": posting it again replaces the earlier item"),
			"due":      str("Reminders only: \"YYYY-MM-DD HH:MM\" in tz"),
			"tz":       str("Reminders only: the time zone name the due time is in, e.g. Europe/Berlin (default: the server's)"),
			"artifact": str("Optional: an artifact id (ar_…) to open from the item's footer"),
			"url":      str("Optional: an http(s) link to open from the item's footer"),
		}, "kind", "title")},
	{"feed_dismiss", "Remove one of this chat's own items from the project's feed (by id, or by the key it was posted with): a promo that ended, an alert that's resolved. The user can dismiss any item themselves; a chat only its own.",
		obj(map[string]any{"id": str("The item's id (fi_…)"), "key": str("Or the key it was posted with")})},
	{"memory_search", "Search project memory by words and meaning; returns the best matching passages with their file and line.", obj(map[string]any{"query": str("What you want to know, in words or a question")}, "query")},
	{"memory_list", "List project memory files.", obj(map[string]any{})},
	{"artifact_create", "Create a document the user sees in a side panel, made with Switchboard's templates. " +
		"Kind plan for a plan the user decides from: at most 300 words in the plan format (switchboard_skill plan-format), which Switchboard checks and builds into a page with answer buttons. " +
		"Kind html for a page with charts or interaction (switchboard_skill html-artifact) or a design canvas (switchboard_skill design-canvas); mermaid for a diagram; markdown for a document to read (a report, spec, review with no pull request, implementation notes, a letter). " +
		"Keep one copy: don't also write the document as a file (PLAN.md) or a second artifact; change it later with artifact_update on this id. " +
		"Give content, or file: a file in your workspace whose text is the content (for a long page).",
		obj(map[string]any{"title": str("Title"), "kind": map[string]any{"type": "string", "enum": []string{"markdown", "plan", "mermaid", "html", "code"}}, "content": str("Full content"),
			"file": str("Instead of content: the path of a file in your workspace holding it (a draft in /work/.scratch, or a page a tool built, such as a design canvas; a plan or report doesn't go into a repository for this)")}, "title", "kind")},
	{"artifact_update", "Replace an artifact's content: every later change to a document goes here, since the user sees the artifact, not a file you edit. base_version must be the version you last read; a stale version is rejected so you never overwrite the user's edits.",
		obj(map[string]any{"id": str("Artifact id"), "base_version": map[string]any{"type": "integer"}, "content": str("Full new content"),
			"file": str("Instead of content: the path of a file in your workspace holding it"), "title": str("Optional new title")}, "id", "base_version")},
	{"record", "Record a video of a flow in your app (a drawer opening, a form, a bug's steps): how it behaves, where a screenshot shows how it looks. " +
		"command starts the app, drives it and ends: the recording stops with it (a web page: /sb/runner/browser.ts, filmed by the chat's browser; a window: on a virtual screen, DISPLAY set, via xdotool). " +
		"Load the skill \"record-flows\" first (switchboard_skill record-flows): it has the recipes. " +
		"Returns the MP4, its last frame at full size and a sheet of its frames with checks: look at them, fix and record again until the whole flow shows cleanly, then attach it.",
		obj(map[string]any{"command": str("Shell command that starts and drives the app, e.g. node /work/.scratch/flow.mjs"),
			"name":            str("File name for the video, e.g. drawer-open-close (no extension)"),
			"size":            str("Screen size WIDTHxHEIGHT (default 1280x800; a phone layout: 390x844; footage for a vertical video: 1080x1920, at most 2560 a side)"),
			"fps":             map[string]any{"type": "integer", "description": "Frames per second, 10-30 (default 25)"},
			"timeout_seconds": map[string]any{"type": "integer", "description": "Stop recording after this long even if the command still runs (default 120, at most 200)"},
			"show_pointer":    map[string]any{"type": "boolean", "description": "Draw the pointer in the video (default true)"},
			"window_manager":  map[string]any{"type": "boolean", "description": "Run a window manager on the screen (default true: each window fills the screen and has the keyboard focus); false for an app that manages its own windows"},
			"pace":            map[string]any{"type": "boolean", "description": "Pace the video for viewing (default true: the state after each step stays on screen at least 0.7 s, 1.5 s before the next window and at the end; changes play at their own speed; the empty screen between two windows is cut); false for real time, e.g. to show how fast something is"},
			"device":          map[string]any{"type": "boolean", "description": "Record your Android device's screen instead (switchboard_device_start first): command drives it through adb (adb shell input, an instrumentation test) and ends; size, fps, show_pointer and window_manager don't apply"}}, "command")},
	{"graphic", "Make still graphics as PNGs: app store screenshots (your app's screen in a phone, browser or laptop with a headline and numbered notes), a store feature graphic or a social card, " +
		"an infographic (stats, a flow, a timeline, a comparison, bars) or a diagram of a system (users, browsers, phones, servers, databases, clouds, agents and arrows between them). " +
		"You write a short source (settings, a # title, a subtitle, fenced blocks; pages split by ---) and this draws it in Switchboard's design and tells you what doesn't fit. " +
		"Load the skill \"graphics\" first (switchboard_skill graphics): it has the format. Look at the sheet, fix and render again until it's right, then attach the PNGs.",
		obj(map[string]any{
			"name":    str("The graphic's name: its folder is /work/.scratch/graphics/<name>/ (letters, digits, - and _)"),
			"content": str("The source (format: the skill graphics). Saved as graphic.txt in the folder: to change it later, edit that file and pass file"),
			"file":    str("Instead of content: the source's path in /work (pictures in it are read relative to it)")}, "name")},
	{"motion", "Make a motion graphics video (cut to music, a lyric or promo video, an animated presentation, an explainer with annotated pictures or clips) as an MP4 with its sound. " +
		"You write a composition (video.js: scenes with ready layouts, a theme, the music; times can be music times like \"bar 5\" or \"drop\") and this renders it, frame by frame. " +
		"Load the skill \"motion-video\" first (switchboard_skill motion-video): it has the composition's reference and how to make it look good. " +
		"Look at every sheet, fix video.js and go again until it's right, then attach the MP4.",
		obj(map[string]any{"action": map[string]any{"type": "string", "enum": []string{"analyze", "new", "stills", "render"}, "description": "analyze: the music's tempo, bars, sections and drops. new: starts video.js from a template, fitted to the music. " +
			"stills: renders moments to look at (fast). render: the MP4, a sheet of its frames and a beat-sync check (a long one goes on in the background: call render again to wait for it)"},
			"name":     str("new, stills and render: the video's name: its folder is /work/.scratch/motion/<name>/ (letters, digits, - and _)"),
			"file":     str("Instead of name: the path of the composition (video.js) when it's elsewhere in /work"),
			"audio":    str("analyze and new: the music's path, e.g. a file the user attached (/work/.attachments/…/song.mp3)"),
			"template": map[string]any{"type": "string", "enum": []string{"music", "presentation", "promo"}, "description": "new: music (a video cut to the song: needs audio), presentation (slides), promo (a product)"},
			"size":     str("new: vertical (1080×1920, default for music and promo), wide (1920×1080, default for presentation), square, portrait, or WxH"),
			"theme":    str("new: neon, sunset, retro, mono, swiss, editorial, pastel, ocean, clean, midnight, poster or terminal"),
			"title":    str("new: the video's title"),
			"lines":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "new: the words the video says, short lines in order (a scene each)"},
			"times":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "stills: the moments, in seconds or music times (\"drop\", \"bar 9\"); default: each scene and drop"},
			"quality":  map[string]any{"type": "string", "enum": []string{"draft", "final"}, "description": "render: draft (half size, 15 fps: fast, for the timing) or final (default)"}}, "action")},
	{"video", "Edit the user's videos: cut a talk or screen recording clean (pauses, false starts, retakes), add captions, zooms (also following a moving thing), hand-drawn callouts, titles and music, put clips and pictures in, fix a glitch, blur a face, reframe to vertical, " +
		"then render an MP4 and deliver it as a video artifact the user can review with notes. One project a video, changed only by named ops; times can be phrase ids or the user's notes. " +
		"Load the skill \"video-edit\" first (switchboard_skill video-edit): it has the actions, the ops and how an editor works.",
		obj(map[string]any{"action": map[string]any{"type": "string", "enum": []string{"new", "probe", "transcript", "look", "notes", "auto", "edit", "show", "undo", "preview", "render", "check", "deliver", "export"}, "description": "What to do (the skill video-edit has each one's arguments)"},
			"project":  str("The project's name (its folder: /work/.scratch/video/<project>/; lower case letters, digits, - and _)"),
			"sources":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "new: the video files (and pictures) in the order they play, paths under /work"},
			"file":     str("probe, check, notes (the .sbnotes.json path): a file under /work"),
			"ops":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "edit: the operations, applied in order, all or none, e.g. [{\"op\":\"cut\",\"from\":\"P012\",\"to\":\"P013\"}]"},
			"at":       map[string]any{"description": "look: times (a list), preview: a time; seconds, \"0:34.6\", a phrase \"P012\" or a note \"N2\""},
			"from":     map[string]any{"description": "look, preview, show, transcript: the start of a stretch"},
			"to":       map[string]any{"description": "look, preview, show, transcript: its end"},
			"of":       str("look: edit (default), source:A, or a delivered version v2"),
			"box":      map[string]any{"description": "look: a box to draw (or zoom to, with zoom: true): [x, y, w, h] fractions, a note or a place"},
			"zoom":     map[string]any{"type": "boolean", "description": "look: crop to the box to read small things"},
			"every":    map[string]any{"type": "number", "description": "look: a frame every this many seconds"},
			"n":        map[string]any{"type": "integer", "description": "look with from and to: how many frames of the stretch (default 8, at most 12)"},
			"in":       str("preview: what its times are in: edit (default) or source"),
			"title":    str("new and deliver: the video's title"),
			"aspect":   str("new: source (default), 16:9, 9:16, 1:1 or 4:5"),
			"goal":     str("auto: clean (default), tight or as-is"),
			"captions": str("auto: also turn captions on in this style: clean, bold or keywords"),
			"source":   str("transcript, preview: only this source (A, B …)"),
			"again":    map[string]any{"type": "boolean", "description": "render: render again even when nothing changed"},
			"find":     str("transcript: only the phrases with these words"),
			"preset":   str("render: auto (default), youtube, shorts, square, portrait-4x5, small or master"),
			"max_mb":   map[string]any{"type": "number", "description": "render: the most the file may weigh, in MB"},
			"summary":  str("deliver: what you did, a sentence or two (the user reads it under the video)"),
			"changes":  map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "deliver after notes: one per note, {\"n\":1,\"status\":\"done\"|\"partly\"|\"skipped\",\"text\":\"what you did\"}"},
			"accept":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "deliver: failed checks shipped on purpose (say why in summary)"},
			"steps":    map[string]any{"type": "integer", "description": "undo: how many edits back (default 1)"},
			"page":     map[string]any{"type": "integer", "description": "notes: the page of frames (6 notes a page)"},
			"what":     str("export: captions-srt, captions-vtt, chapters, frame, audio or thumbnail")}, "action")},
	{"design_kit", "The app's real design, for a design canvas (load the skill \"design-canvas\" first: switchboard_skill design-canvas). " +
		"With repo only: what the app is built with, its colours, fonts, logo files, icon set and the components to copy markup from. " +
		"With html (your canvas source: a folder of one file per artboard, or one file): writes a built copy beside it (canvas/ gives canvas.built.html) with the repository's own CSS, fonts, icons and images put in; " +
		"save that copy with artifact_create (kind html, file). Install the repository's dependencies first.",
		obj(map[string]any{"repo": str("The repository (a folder of /work)"), "html": str("Optional: the canvas source to build, e.g. /work/.scratch/canvas (a folder of A.html, B.html…) or /work/.scratch/canvas.html")}, "repo")},
	{"artifact_read", "Read an artifact's content and version: the newest, or an older one. A design canvas comes back with its long CSS and images as placeholders: to get them (to implement the design, or change its CSS), pass save: true, which writes the whole content to a file in your workspace and answers with its path.",
		obj(map[string]any{"id": str("Artifact id"), "version": map[string]any{"type": "integer", "description": "Optional: an older version (default: the newest)"},
			"save": map[string]any{"type": "boolean", "description": "Optional: write the exact, whole content to a new file under /work/.scratch/artifacts instead of answering with it (a canvas: its source, all CSS and images in)"}}, "id")},
	{"artifact_list", "List this project's artifacts (newest first by default), with id, version, kind, title, dates, the chat that made it, versions, size and a link. Filter and page with the optional arguments. When you mention an artifact to the user, write its link, [Title](artifact:<id>): the app opens it.",
		obj(map[string]any{"kind": str("Only these kinds (comma separated): markdown, plan, mermaid, html, code"), "query": str("Only artifacts whose title or content has all these words"),
			"older_than_days": map[string]any{"type": "integer", "description": "Only artifacts not updated for this many days"},
			"sort":            map[string]any{"type": "string", "enum": store.ArtifactSorts},
			"order":           map[string]any{"type": "string", "enum": []string{"asc", "desc"}},
			"limit":           map[string]any{"type": "integer", "description": "Max results (default 50, max 200)"},
			"offset":          map[string]any{"type": "integer", "description": "Skip this many (paging)"}})},
	{"artifact_search", "Search this project's artifacts by words in their title and content (any case). Returns each match's id, title, kind, dates, link and a snippet around the match. Use it to find an artifact the user refers to; then artifact_read it, and cite it to the user as [Title](artifact:<id>).",
		obj(map[string]any{"query": str("Words to find (all must appear)"), "kind": str("Optional: only these kinds (comma separated)"), "limit": map[string]any{"type": "integer", "description": "Max results (default 10, max 200)"}}, "query")},
	{"artifact_delete", "Delete artifacts permanently, with all their versions; this cannot be undone. Only delete when the user asked you to, or as a cleanup the user asked for (e.g. \"remove the old plans\"); never on your own initiative. It works only in a turn in which the user wrote to you (not one another agent's message, an agent's report or a schedule started). Check what you delete first (artifact_list / artifact_search) and tell the user what you deleted. The user sees the deletion and your reason in the chat.",
		obj(map[string]any{"ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Artifact ids from this project (at most 100)"}, "reason": str("Why, in a few words: what the user asked for")}, "ids", "reason")},
	{"attach", "Show a file from your workspace to the user (image, video, PDF, any file). The path must be under /work. A started agent's files also appear in the user's main chat. " +
		"A picture, video or document (PDF, Word, PowerPoint) you haven't looked at yet isn't sent at first: you get it back to look at (a video as a sheet of its frames, a document as a sheet of its pages), then call attach again with the same path to send it. A blank, unplayable or damaged one is refused.",
		obj(map[string]any{"path": str("Absolute path under /work"), "caption": str("Optional caption")}, "path")},
	{"push_branch", "Push your committed branch for a repository to its real remote (GitHub/GitLab) so the user can see it. Commit first. Use when the user asks you to push. Unless the user allowed it with their message, they are asked to approve: " +
		"only their click on the approval's card approves (never a message in the chat), and you get a message with the result. " + notPushedProof,
		obj(map[string]any{"repo": str("Repository name (as under /work); optional if the project has one"), "branch": str("Remote branch name; defaults to your own branch")})},
	{"open_pull_request", "Push your branch and open a pull request (GitHub) or merge request (GitLab) for it; called again, it updates the open one with your latest commits. A started agent opens its own as a draft after its first commit (no permission needed) and marks it ready with set_pull_request_state once verified; any other ready-for-review request needs the user's permission (an approval card: only the user's click on it approves, never a message in the chat). Write the description in the pull request format. " + notPushedProof,
		obj(map[string]any{"repo": str("Repository name; optional if the project has one"), "title": str("Title: what it does, in the imperative, under 70 characters"), "body": str("Description (markdown), in the pull request format: Summary, Changes, Testing"),
			"base":  str("Target branch; defaults to the repository's branch (the project's, else the default branch)"),
			"draft": map[string]any{"type": "boolean", "description": "Open it as a draft (default true for a started agent)"}}, "title")},
	{"accept", "For repositories without a GitHub or GitLab connection (work in connected ones lands by its pull request being merged): make the verified work of one of your agents the project's base (sb/main), which new agents there start from: the base fast-forwards to the commits the agent's report was made at. Use it once an integrator (or a single agent) reports work the user wants kept, and it's verified. Refused when that work doesn't contain the current base: then have an integrator agent (it starts from the base) merge the branches, and accept the integrator.",
		obj(map[string]any{"chat": str("The agent's id"), "commit": str("Optional: the exact commit to accept instead (it must be on the agent's branch)")}, "chat")},
	webSearchDef,
	mcpToolsDef, // connected tools (mcp.go)
	mcpCallDef,
	adviseTool, // (advisor.go)
	machineStatusTool,
	{"ask_user", "Ask the user a question; the answer arrives later as a message (carry on with other work meanwhile). " +
		"It stays open until it's answered or closed, whatever else the user writes meanwhile: don't ask it again or reworded. " +
		"With a few clear choices, give them as options: the user picks with a click. If the user answers in a plain message instead, close the question with close_question " +
		"(not one asking for a pull request permission: only the user's Yes on its card gives that). " +
		"When a project's network allowlist refuses a host and it blocks your work, ask for access with network: {\"network\": {\"host\": \"...\"}} right after the refusal " +
		"(exact host only, one pending request per chat); the user's answer arrives as a message.",
		askSchema},
	closeQuestionTool, // (askclose.go)
	// consult agents (consult.go)
	{"hand_over", "Hand over to a consult agent the user asked with @model in their message: your summary for it, so it starts where you are. It then works in your container and workspace, alongside you, and reports back to you; you carry on with your own work meanwhile. Call it once, as soon as Switchboard asks you to.",
		obj(map[string]any{"consult": str("The consult agent's id (from Switchboard's note under the user's message)"),
			"summary": str("For the consult agent, under these headings: " + handoverHeadings + ". Say where you're stuck and quote the output that shows it. When the user asked for a review or an investigation, name its target — the pull request, branch, diff or files — and what to look at: the consult has the whole checkout and can read far beyond what you paste. Switchboard adds the user's words and this chat's facts")}, "consult", "summary")},
	{"request_consult", "Start a consult-style sub-agent in this chat's container and workspace, with instructions of yours: it works alongside you (read-only git, no agent slot) and reports back to you. Use it for a second pair of eyes on work in this workspace — a code reviewer on the `code-review` skill, a check on an approach, a second opinion with files in hand — not for independent parallel work (that's an agent your coordinator starts). Its report comes to you as a message: act on it, then acknowledge it with switchboard_ack_consult; switchboard_report is refused while one works.",
		obj(map[string]any{"task": str("What the consult agent should do: the goal, the files and the branch it should look at, what to check and what counts as done. For a review: name the target (the branch, the diff, the files) and that it should load the code-review skill and go wide, not just your diff"),
			"model": str("Optional: a model id or name (e.g. 'Opus 5.5'). Left out: the project's advisor when it can run agents, else the project's default agent model, else your own")}, "task")},
	{"ack_consult", "Acknowledge a consult agent's report once you've acted on it: adopted (you took it), partly, or declined, with a note saying what you did with it or why not. Required for every consult report you get: your turn's end and your own report are held back until you do.",
		obj(map[string]any{"consult": str("The consult agent's id"),
			"outcome": map[string]any{"type": "string", "enum": []string{"adopted", "partly", "declined"}},
			"note":    str("What you did with its report (kept, tested, changed) or why not")}, "consult", "outcome", "note")},
}

// consultOff: tools a consult agent doesn't get: it starts no agents, never stages, commits,
// pushes or merges (D2), sets no timers (nothing reopens it) and isn't marked done (it ends by
// itself). consult.go
var consultOff = setOf("spawn_agent", "team_status", "stop_agent", "drop_pending", "push_branch", "open_pull_request", "update_pull_request",
	"set_pull_request_state", "merge_pull_request", "accept", "mark_done", "set_timer", "cancel_timer", "automation_list", "automation_save",
	"automation_pause", "automation_delete", "project_bootstrap_save", "artifact_delete", "feed_post", "feed_dismiss")

func (e *Engine) depth(t *store.Thread) int {
	const unknown = 1 << 20 // (deeper than any limit: such a helper never starts helpers)
	d := 0
	for cur := t; cur.ParentID != "" && d < 10; d++ {
		p, err := e.st.Thread(cur.ParentID)
		if err != nil {
			return unknown // a parent gone missing: its depth can't be told
		}
		cur = p
	}
	if t.Kind == "sub" && d == 0 { // a helper without a parent
		return unknown
	}
	return d
}

// toolsFor: the tools the chat's agent is offered now.
func (e *Engine) toolsFor(t *store.Thread) []ToolDef { return e.toolSet(t, false) }

// toolsWithSkills: those, and the ones its skills would bring (skilltools.go): what its
// instructions may speak of.
func (e *Engine) toolsWithSkills(t *store.Thread) []ToolDef { return e.toolSet(t, true) }

func (e *Engine) toolSet(t *store.Thread, everySkill bool) []ToolDef {
	if e.isTidy(t) { // a memory tidy: memory, questions about rules, report (memtidy.go)
		return tidyTools(allTools)
	}
	unlocked := sync.OnceValue(func() map[string]bool { return e.unlockedTools(t) })
	ungated := sync.OnceValue(func() bool { return everySkill || !e.relistsTools(t) })
	var out []ToolDef
	mcpOK := sync.OnceValue(func() bool { return e.mcpAllowed(t) }) // (both connected-tool tools ask; every server is read once)
	agentWrote := e.agentInitiated(t)                               // (a consult an agent asked for itself: consult.go)
	advisor := e.advisorGuest(t)                                    // (an advisor's guest reads, and answers: advisorguest.go)
	for _, d := range allTools {
		if isConsult(t) && consultOff[d.Name] || advisor && !advisorGuestTools[d.Name] {
			continue
		}
		switch d.Name {
		case "hand_over", "ack_consult", "request_consult": // a chat that can ask consult agents (consult.go: not the coordinator, nor a chat at the last level)
			if leanChat(t) || e.level(t)+1 > maxLevels {
				continue
			}
		case "report":
			if t.Kind != "sub" {
				continue
			}
		case "wait_for", "design_kit", "record", "motion", "video", "graphic": // (they work in the container: a coordinator has no shell)
			if e.leanNow(t) || skillGated(d.Name) && !ungated() && !unlocked()[d.Name] {
				continue
			}
		case "accept":
			if !e.leanNow(t) {
				continue
			}
		case "drop_pending": // a coordinator's spawns are the ones tracked (state.go)
			if !leanChat(t) {
				continue
			}
		case "spawn_agent", "team_status", "stop_agent": // (team_status shows the agents it started; stop_agent stops one)
			if e.depth(t) >= e.cfg.MaxDepth {
				continue
			}
		case "push_branch", "open_pull_request": // a coordinator without a checkout has nothing to push (gitAction)
			if e.leanNow(t) {
				continue
			}
		case reviewReplyTool.Name: // its chat has no branch to review (reviewThread)
			if leanChat(t) {
				continue
			}
		case "comment_pull_request": // an agent-asked consult doesn't comment on pull requests (consult.go, decision 5): its report carries the findings, the asker decides what to post
			if agentWrote {
				continue
			}
		case "artifact_delete": // the user's own chats only, never a helper
			if t.Kind == "sub" {
				continue
			}
		case "automation_list", "automation_save", "automation_pause", "automation_delete":
			if !automationToolsFor(t) { // the coordinator and the user's own chats only
				continue
			}
		case "set_timer", "cancel_timer": // not a memory tidy, nor an automation's run (timers.go)
			if !e.timersFor(t) {
				continue
			}
		case "project_bootstrap_save": // someone must be there to approve it
			if !e.bootstrapSaveFor(t) {
				continue
			}
		case "web_search": // off, or a project without network: no tool
			if !e.webSearchAllowed(t) {
				continue
			}
		case "mcp_tools", "mcp_call": // a project with network and a connected server on for it
			if !mcpOK() {
				continue
			}
		case memoryDeleteTool.Name: // a memory tidy's alone (tidyTools)
			continue
		case "device_start", "device_status", "device_stop": // a working chat in a project with Android devices on (devices.go)
			if !e.androidFor(t) {
				continue
			}
		case "browser_start", "browser_status", "browser_stop": // a working chat in a project with the browser on (browser.go)
			if !e.browserFor(t) {
				continue
			}
		case machineStatusTool.Name: // (a chat without a shell starts nothing heavy itself)
			if e.leanNow(t) {
				continue
			}
		case adviseTool.Name: // a working chat whose project has an advisor (advisor.go)
			if _, _, ok := e.advisorFor(t); !ok {
				continue
			}
		}
		out = append(out, d)
	}
	return e.stageTools(t, out)
}

func (e *Engine) callTool(ctx context.Context, rt *threadRT, t *store.Thread, name string, raw json.RawMessage) (string, error) {
	var a map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return "", fmt.Errorf("bad arguments: %v", err)
		}
	}
	s := func(k string) string { v, _ := a[k].(string); return strings.TrimSpace(v) }
	n := func(k string) int { v, _ := a[k].(float64); return int(v) }
	if name == "upload_media" {
		defer e.dropUploadHold(t, s("sha")) // (the file the runner streamed for it: uploaded or refused, nothing refers to it after)
	}
	allowed := false
	for _, d := range e.toolsFor(t) {
		if d.Name == name {
			allowed = true
		}
	}
	if !allowed {
		return "", fmt.Errorf("tool %q is not available to this agent", name)
	}
	if name == "ask_user" && e.isTidy(t) {
		return e.askAboutRule(t, raw)
	}
	if prRepoTools[name] { // no repository named: for its own branch, the one the branch has commits in
		hint, hinted := a["branch_repos"]
		delete(a, "branch_repos")
		if s("repo") == "" {
			var repo string
			var err error
			if prBranchTools[name] {
				repo, err = e.defaultRepo(t, hint, hinted)
				if e.leanNow(t) { // (a chat without a checkout hears why from the tool)
					err = nil
				}
			} else if name == "list_pull_requests" && len(e.chatRepos(t)) > 1 {
				return e.listPullRequestsEverywhere(ctx, rt, t, a)
			} else {
				repo, err = e.prNumberRepo(t, name, n("number")) // (a request by its number: the repository Switchboard knows it in)
			}
			if err != nil {
				return "", err
			}
			a["repo"] = repo
		}
		raw, _ = json.Marshal(a)
	}
	switch name {
	case "spawn_agent", "request_consult": // (not send_message: one to its parent gives no agent work)
		defer rt.forgetIdle()
	}
	switch name {
	case "spawn_agent":
		model, why, err := e.spawnModelArg(t, s("model"), s("pending"))
		if err != nil {
			return "", err
		}
		var prep func(*store.Thread)
		if title := titleReply(s("title")); title != "" {
			prep = func(c *store.Thread) { c.Title = title }
		}
		child, err := e.spawnPrepared(t, s("role"), s("task"), model, s("effort"), e.passOn(t), prep, nil, true)
		if errors.Is(err, errAgentLimit) && leanChat(t) && s("task") != "" { // tracked, not queued (state.go)
			role, task := s("role"), s("task")
			if p, perr := e.st.PendingSpawn(strings.TrimSpace(s("pending"))); perr == nil && p.ThreadID == t.ID {
				role, task = p.Role, p.Task // (a retry of the one it named: counted on it)
			}
			if why == modelMentioned { // (the pending spawn holds it now)
				e.st.UseMention(t.ID, model)
			}
			return "", e.trackRefusedSpawn(t, role, task, model, s("effort"), s("todo"), err) // (the model it was to run: a mention's too)
		}
		if err != nil {
			return "", err
		}
		if leanChat(t) {
			e.st.UseMention(t.ID, child.ModelID) // (an agent runs it now: the next one names its model)
		}
		handed, _ := e.st.SentFiles(child.ID) // (the files its task carries: handFiles)
		out := fmt.Sprintf("Started agent %s%s on its own branch %s, running %s.%s Call wait_for_messages to receive its report.", child.ID, roleTag(child.Role), "sb/"+child.ID, e.modelName(child.ModelID), e.handedLine(t, handed, s("task")))
		if leanChat(t) { // (its report starts a new turn: no need to sit waiting for it)
			out = fmt.Sprintf("Started agent %s%s on its own branch %s, running %s.%s Its report, and any question it has, arrive as messages that start a new turn for you: once you've told the user, end your turn.",
				child.ID, roleTag(child.Role), "sb/"+child.ID, e.modelName(child.ModelID), e.handedLine(t, handed, s("task")))
			if p := e.pendingStarted(t, child, s("task"), s("pending")); p != nil {
				out += fmt.Sprintf(" It takes the place of pending spawn %s%s, which is no longer listed.", p.ID, roleTag(p.Role))
			}
		}
		out += e.linkTodo(t, s("todo"), child.ID)
		if s("title") != "" && prep == nil {
			out += " The title you gave wasn't used: a title is 2 to 6 plain words, no paths, code or sentences."
		}
		out += e.spawnModelLine(t, child, why)
		if t.Kind == "orchestrator" && rt != nil {
			rt.mu.Lock()
			spoke := rt.spoke
			rt.mu.Unlock()
			if !spoke { // the user sees nothing of this otherwise: helpers' messages are folded away
				out += " First tell the user in a sentence or two what you understood and what you've set in motion " +
					"(which agent, doing what) and what comes next."
			}
		}
		return out, nil

	case "stop_agent":
		return e.stopAgent(t, s("agent"), s("reason"))

	case "send_message":
		to, err := e.st.Thread(s("to"))
		if r, gone := e.removedAgentOf(s("to")); err != nil && gone && r.lead == t.ID {
			return "", fmt.Errorf("the user deleted %s %s ago, with its workspace and branch: it's gone. Update your todo list for what "+
				"waited on it, and start another agent only if the user wants that work done", r.label, since(r.at.UnixMilli()))
		}
		if err != nil || to.ProjectID != t.ProjectID {
			return "", fmt.Errorf("no agent %q in this project", s("to"))
		}
		if e.isTidy(to) { // it takes no instructions from agents
			return "", fmt.Errorf("%s tidies the project's memory on its own and takes no messages", to.ID)
		}
		if to.ID == t.ID {
			return "", fmt.Errorf("cannot message yourself")
		}
		urgent, _ := a["urgent"].(bool)
		var handed []store.Attachment
		var mid int64
		var storedBytes int
		if err := e.deliverOpts(t, to, "agent", s("text"), runNote{handed: &handed, mailID: &mid, storedBytes: &storedBytes}, urgent); err != nil {
			return "", err
		}
		if t.Kind == "sub" && to.ID == t.ParentID && len(e.unfinishedTodos(t)) == 0 {
			e.tickReportTodos(t) // (all else done: a follow-up's result, sent as a message, is its report)
		}
		out := "Sent."
		if storedBytes > inlineMailMax {
			out = fmt.Sprintf("Sent. (Stored as mail #%d; it is over %d bytes, so it is never put in a tool result: %s gets a short notice when busy and the full text as a prompt at its next turn, or reads it with switchboard_read_mail id=%d.)", mid, inlineMailMax, to.ID, mid)
		}
		return out + e.handedLine(t, handed, s("text")), nil

	case "wait_for_messages":
		e.releaseHeld(t.ID) // (what it told its coordinator mid-turn: it waits for an answer now)
		timeout := n("timeout_seconds")
		if timeout <= 0 {
			timeout = defaultWaitSeconds
		}
		timeout = min(timeout, maxWaitSeconds) // (below the MCP client's timeout: helperwork.go)
		deadline := time.NewTimer(time.Duration(timeout) * time.Second)
		defer deadline.Stop()
		gen := rt.generation()
		timedOut := false
		for {
			ch := rt.wait()
			if rt.generation() != gen { // the chat was stopped; leave the cancel for the runner
				return "Interrupted by the user. Stop and end your turn.", nil
			}
			if rt.isInterrupting() { // the user's Send now: their messages start the next turn (interrupt.go)
				return "Interrupted by the user. Stop and end your turn.", nil
			}
			var mails, deferred []store.Mail
			var err error // (relays alone don't end a wait: they go with what does)
			queued := 0
			if n, _ := e.st.WaitEndingMail(t.ID); n > 0 {
				if mails, deferred, err = e.handOver(rt, t.ID); err != nil { // (a grant in one joins the turn's)
					return "", err
				}
				e.unlockInvokedSkills(t, mails)                                   // (runner/mcp.ts relists after this call)
				if len(mails) == 0 && len(deferred) == 0 && rt.isInterrupting() { // (a Send now came first)
					return "Interrupted by the user. Stop and end your turn.", nil
				}
			}
			if len(mails) > 0 || len(deferred) > 0 {
				long := noticeWorthy(deferred)
				if len(mails) == 0 { // (none fits a wait's result at all: each waits for the next turn, or read_mail)
					long = deferred
				}
				queued = len(long)
				undeliver := func() string { // the call went away: they weren't handed over, nor pointed at
					if len(mails) > 0 {
						ids := make([]int64, len(mails))
						for i, m := range mails {
							ids[i] = m.ID
						}
						_ = e.st.UndeliverMail(t.ID, ids)
					}
					return "Interrupted."
				}
				if ctx.Err() != nil {
					return undeliver(), nil
				}
				notice, shown := e.longMailNotice(t, rt.unnotifiedLong(long))
				if len(mails) > 0 || notice != "" {
					readNote := ""
					if len(mails) > 0 {
						readNote = rt.readNoteFor(mails)
					}
					out := e.waitResultWithDeferred(t, mails, notice, readNote)
					if ctx.Err() != nil {
						return undeliver(), nil
					}
					rt.markLongNotified(shown)
					if len(mails) > 0 {
						rt.forgetRead(mails)
						files, _ := e.mailFiles(t, mails, false)
						addFiles(ctx, files)
						if evs := userEvents(mails); len(evs) > 0 { // (the apps: those bubbles are no longer queued)
							ids, kinds := make([]int64, len(mails)), make([]string, len(mails))
							for i, m := range mails {
								ids[i], kinds[i] = m.ID, m.Kind
							}
							e.Emit(t.ProjectID, t.ID, "interjected", map[string]any{"mail_ids": ids, "kinds": kinds, "events": evs}, true)
						}
						rt.moreWorkMidTurn(t, mails)
					}
					return out, nil
				}
				// mail waiting for the next turn, already pointed at this turn: no idle summary
			}
			if timedOut {
				if queued > 0 {
					return e.waitSummaryQueued(queued), nil
				}
				out, _ := e.waitSummary(ctx, t)
				return out, nil
			}
			if s := e.consultSeams; s != nil && s.beforeIdle != nil {
				s.beforeIdle()
			}
			kids, busy := e.helpersAtWork(t)
			if !busy {
				select {
				case <-ch: // (a report came since the look at the mail, and its agent is done)
					continue
				default:
				}
			}
			if !busy && (len(kids) > 0 || queued > 0) && rt.sayIdleNow() {
				if queued > 0 { // nothing else is on its way: say so now, not after the timeout
					markIdle(ctx)
					return e.waitSummaryQueued(queued), nil
				}
				if s := e.consultSeams; s != nil && s.beforeSummary != nil {
					s.beforeSummary()
				}
				if out, busy := e.waitSummary(ctx, t); !busy {
					return out, nil // nothing is on its way: don't sit out the timeout
				}
				rt.forgetIdle() // (an agent started since the look: wait for it)
			}
			select {
			case <-ch:
			case <-deadline.C:
				timedOut = true // (a last look at the mail: it may have come just now)
			case <-ctx.Done():
				return "Interrupted.", nil
			}
		}

	case "read_mail":
		return e.readMailTool(t, int64(n("id")), n("offset"), n("limit"))

	case "team_status":
		return e.teamStatus(t)

	case "drop_pending":
		return e.dropPending(t, s("id"), s("reason"))

	case "list_agents":
		threads, err := e.st.Threads(t.ProjectID)
		if err != nil {
			return "", err
		}
		// (newest first; a long-lived project has had hundreds of agents: the most recent
		// listAgentsMax, then how many more)
		slices.SortStableFunc(threads, func(a, b store.Thread) int { return cmp.Compare(b.Updated, a.Updated) })
		var lines []string
		for i, x := range threads {
			if i == listAgentsMax {
				lines = append(lines, fmt.Sprintf("… and %d older ones (finished long ago).", len(threads)-i))
				break
			}
			me := ""
			if x.ID == t.ID {
				me = " (you)"
			}
			lines = append(lines, fmt.Sprintf("%s%s kind=%s role=%s status=%s model=%s parent=%s", x.ID, me, x.Kind, x.Role, x.Status, x.ModelID, x.ParentID))
		}
		return strings.Join(lines, "\n"), nil

	case "report":
		parent, err := e.st.Thread(t.ParentID)
		if err != nil {
			return "", fmt.Errorf("no parent to report to")
		}
		if e.advisorGuest(t) { // its advice is the asker's call's result, not mail (advisorguest.go)
			return e.advisorAnswered(t, s("result"))
		}
		if s("result") == "" && !e.isTidy(t) {
			return "", fmt.Errorf("result is required: what you did, your branch, how you verified it, open issues")
		}
		if !isConsult(t) { // (a consult leaves its changes uncommitted, always: D2)
			if err := e.uncommittedGate(t, a); err != nil { // (left uncommitted with no word of it in its task: once)
				return "", err
			}
		} else { // (its asker has the workspace itself; what it changed is what it edited and ran)
			delete(a, "workspace_changes")
			edited, ran := e.consultChanges(t)
			files := []any{}
			for _, f := range append(edited, ran...) {
				files = append(files, f)
			}
			a["changed_files"] = files // (the proof check: a user-interface change it never showed)
		}
		if ch, ok := a["workspace_changes"].(string); ok { // (the diff, untracked files as they are: secrets masked)
			a["workspace_changes"] = e.maskText(t.ProjectID, ch)
		}
		text := unframed(s("result") + proofNote(a) + verifyNote(a) + uncommittedNote(a))
		var run runNote
		var stages []stageState
		verdict := ""
		if !e.isTidy(t) {
			refused := func(err error) (string, error) { // (its coordinator hears why, if the turn ends without a report: endedSilently)
				if rt != nil {
					rt.mu.Lock()
					rt.reportRefused = err.Error()
					rt.mu.Unlock()
				}
				return "", err
			}
			if err := e.reportGate(t); err != nil { // (todos left open: nothing delivered)
				return refused(err)
			}
			if err := e.consultAckGate(t); err != nil { // (a consult's report it hasn't acted on: consult.go)
				return refused(err)
			}
			if err := e.consultLiveGate(t); err != nil { // (a consult it asked itself is still working: consult.go)
				return refused(err)
			}
			if err := researchGate(rt, s("result")); err != nil { // (searched, opened no page: progress.go)
				return refused(err)
			}
			// review first: its fixes are what the checks and the proof must then show
			led := e.ledgerOf(t)
			if consultStage(t) == "" { // (a stage judges a change, it hands none over: a probe it wrote isn't work to review, and a check that fails is its finding)
				if err := e.reviewGate(t, led, a); err != nil { // (code changed, the code-review skill never run on it)
					return refused(err)
				}
				if err := e.verifyGate(t, led, a); err != nil { // (nothing run after its last change, or a check failing)
					return refused(err)
				}
				if err := e.proofGate(t, led, a); err != nil { // (a UI change never shown, or shown before its last change)
					return refused(err)
				}
			}
			if verdict, err = e.stageVerdict(t, a); err != nil {
				return refused(err)
			}
			if stages, err = e.stageGate(t, a, "report"); err != nil { // (last: what the checks above ask to change comes before the stages)
				return refused(err)
			}
			text = unframed(s("result") + proofNote(a) + verifyNote(a) + reviewNote(a) + uncommittedNote(a)) // (a gate that gave way adds its note)
			if rt != nil {
				rt.mu.Lock()
				rt.reportRefused = ""
				rt.mu.Unlock()
			}
			// Switchboard's line, apart from the agent's words: the parent reads it outside the
			// agent's frame (formatMail), the apps above the report
			mask := func(c string) string { return e.maskText(t.ProjectID, c) }
			run = runNote{line: strings.TrimSpace(led.runLine(mask) + " " + stagesLine(stages)), brief: led.runBrief(mask)}
			if verdict != "" {
				run.line = strings.TrimSpace("Verdict of the " + cmp.Or(consultStage(t), e.startedChecker(t)) + ": " + verdict + ". " + run.line)
			}
		}
		if e.tidyReported(ctx, t, s("result")) { // a memory tidy: a line in the main chat (memtidy.go)
			return reportDeliveredTidy, nil
		}
		var edited, ran []string
		var reportMail int64
		var reportBytes int
		run.mailID = &reportMail
		run.storedBytes = &reportBytes
		run.outcome, run.verdict = outcomeLine(unframed(s("outcome"))), verdict
		if isConsult(t) { // Switchboard's line on the files it changed, with the run line (consult.go)
			edited, ran = e.consultChanges(t)
			if files := changesLine(edited, ran); files != "" {
				run.line = strings.TrimSpace(run.line + " " + files)
			} else {
				run.line = strings.TrimSpace(run.line + " It changed no file.")
			}
		} else {
			e.pinReport(t) // (what accept takes: the runner published just before)
			if err := e.stagesReported(t, a); err != nil {
				return "", fmt.Errorf("not sent: Switchboard couldn't keep how this chat's stages stand (%v): report again", err)
			}
		}
		if err := e.deliverMail(t, parent, "report", text, run); err != nil {
			return "", err
		}
		stored := reportStored(parent.ID, reportMail, reportBytes)
		if isConsult(t) {
			e.consultReported(t, parent, reportMail, verdict, branchCode(a), edited, ran)
			e.logWork(t, e.maskText(t.ProjectID, s("result")))
			e.tickReportTodos(t)
			e.reportStatus(t, "done")
			return stored + " You're done: end your turn now, without another message. Your runner ends when your turn does, and this chat is kept as a read-only archive.", nil
		}
		// what it did goes to memory's work log (worklog.go)
		e.logWork(t, e.maskText(t.ProjectID, s("result")))
		e.tickReportTodos(t) // ("Report to the coordinator" is done now)
		e.Emit(parent.ProjectID, parent.ID, "subagent_finished", map[string]string{"child": t.ID, "role": t.Role, "title": t.Title}, false)
		if e.hasOpenPR(t) { // its work isn't in until its request is merged: it stays (pulls.go)
			e.reportStatus(t, "idle")
			return stored + " Shown to the user in this chat. Your request stays open, and so do you: Switchboard watches it and wakes you when it needs you " +
				"(conflicts, failing checks, reviews) and marks you done when it's merged. End your turn now, without another message: don't summarize or repeat the report.", nil
		}
		if len(e.stoppableQuestions(t.ID)) > 0 { // (its card would wait in a chat filed away)
			e.reportStatus(t, "idle")
			return stored + " Shown to the user in this chat. Your question to the user is still open, so you stay until it's answered or closed: " +
				"end your turn now, without another message (don't summarize or repeat the report).", nil
		}
		e.reportStatus(t, "done")
		if !e.keepRunOpen(t) {
			_ = e.SetArchived(t.ID, true) // finished helpers move to the project's archive
		}
		return stored + " Shown to the user in this chat. Your task is complete: end your turn now, without another message (don't summarize or repeat the report).", nil

	case "mark_done":
		return e.markDoneTool(ctx, t, s("chat"))

	case "hand_over":
		return e.handOverTool(t, s("consult"), s("summary"))
	case "request_consult":
		if s("stage") != "" {
			return e.requestStage(rt, t, s("stage"), a)
		}
		return e.requestConsult(rt, t, s("task"), s("model"))
	case "ack_consult":
		return e.ackConsult(t, s("consult"), s("outcome"), s("note"))

	case "memory_read":
		c, err := e.MemoryRead(t.ProjectID, s("path"))
		if errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("no memory file %q (use memory_list)", s("path"))
		}
		return c, err
	case "memory_write":
		content, ok := a["content"].(string)
		if !ok {
			return "", fmt.Errorf("content is required")
		}
		summary, err := e.AgentMemoryWriteSummary(t.ProjectID, t.ID, s("path"), content, s("reason"), forced(a))
		if err != nil {
			return "", err
		}
		return "Saved to project memory: " + s("path") + "\n\n" + summary, nil
	case "memory_edit":
		// (as given, not through s: trimmed, an old of line breaks would be empty, and so an append)
		old, isText := a["old"].(string)
		if !isText && a["old"] != nil {
			return "", fmt.Errorf("Not saved: `old` must be a string. Nothing was written")
		}
		text, isText := a["new"].(string)
		if !isText {
			return "", fmt.Errorf("Not saved: `new` is required, as a string (empty to remove `old`). Nothing was written")
		}
		summary, err := e.AgentMemoryEditSummary(t.ProjectID, t.ID, s("path"), old, text, s("reason"), forced(a))
		if err != nil {
			return "", err
		}
		return "Saved to project memory: " + s("path") + "\n\n" + summary, nil
	case memoryDeleteTool.Name:
		if f := toolCallFragment.FindString(s("path")); f != "" {
			return "", memFragmentError(f)
		}
		if err := e.memoryDelete(t.ProjectID, t.ID, s("path"), s("reason")); err != nil {
			return "", err
		}
		return "Deleted from project memory: " + s("path"), nil
	case "memory_search":
		hits, err := e.MemorySearch(ctx, t.ProjectID, s("query"), 8)
		if err != nil {
			return "", err
		}
		if len(hits) == 0 {
			return "No matches.", nil
		}
		var parts []string
		for _, h := range hits {
			where := fmt.Sprintf("%s:%d", h.Path, h.Line)
			if h.Heading != "" {
				where += " (" + h.Heading + ")"
			}
			parts = append(parts, where+"\n"+h.Text)
		}
		return strings.Join(parts, "\n\n---\n\n"), nil
	case "memory_list":
		files, err := e.MemoryList(t.ProjectID)
		return strings.Join(files, "\n"), err

	case "artifact_create":
		content, _ := a["content"].(string)
		if err := researchGate(rt, content); err != nil { // (searched, opened no page: progress.go)
			return "", err
		}
		ar := &store.Artifact{ProjectID: t.ProjectID, ThreadID: t.ID, Kind: s("kind"), Title: s("title"), Content: content, Author: t.ID}
		if ar.Kind == "" {
			ar.Kind = "markdown"
		}
		ar.Title = store.ArtifactTitle(ar.Kind, ar.Title) // (plain text on one line; a page's without its entities)
		if err := fileUnread(t, a, content); err != nil {
			return "", err
		}
		shaped, err := e.shapeArtifact(t, ar.Kind, content, "")
		if err != nil {
			return "", err
		}
		ar.Content = shaped
		if ar.Kind == "html" && isCanvasSource(content) { // (shapeArtifact built its page)
			ar.Canvas = 2
		}
		if err := e.st.CreateArtifact(ar); err != nil {
			return "", err
		}
		e.Emit(t.ProjectID, t.ID, "artifact", map[string]any{"id": ar.ID, "title": ar.Title, "kind": ar.Kind, "version": ar.Version, "action": "created", "by": t.ID}, false)
		return fmt.Sprintf("Created artifact %s (version 1).", ar.ID), nil
	case "artifact_update":
		content, _ := a["content"].(string)
		if err := researchGate(rt, content); err != nil {
			return "", err
		}
		cur, err := e.st.Artifact(s("id"), 0)
		if err != nil || cur.ProjectID != t.ProjectID {
			return "", fmt.Errorf("no artifact %q", s("id"))
		}
		if err := fileUnread(t, a, content); err != nil {
			return "", err
		}
		if cur.Version != n("base_version") { // (before shaping: a conflict is said first)
			return "", fmt.Errorf("artifact %s is at version %d, not %d (the user may have edited it). Read it again, merge, and retry", cur.ID, cur.Version, n("base_version"))
		}
		canvas, lost := 0, ""
		if cur.Kind == "html" && isCanvasSource(content) { // (shapeArtifact builds its page)
			canvas = 2
			if cur.Canvas == 2 {
				lost = canvasLostNote(cur.Content, content, cur.Version, cur.Version+1)
			}
		}
		if content, err = e.shapeArtifact(t, cur.Kind, content, cur.Content); err != nil {
			return "", err
		}
		ar, err := e.st.UpdateArtifactPage(s("id"), n("base_version"), content, t.ID, store.ArtifactTitle(cur.Kind, s("title")), canvas)
		if errors.Is(err, store.ErrConflict) {
			return "", fmt.Errorf("artifact %s is at version %d, not %d (the user may have edited it). Read it again, merge, and retry", ar.ID, ar.Version, n("base_version"))
		} else if err != nil {
			return "", err
		}
		e.Emit(t.ProjectID, t.ID, "artifact", map[string]any{"id": ar.ID, "title": ar.Title, "kind": ar.Kind, "version": ar.Version, "action": "updated", "by": t.ID}, false)
		return fmt.Sprintf("Updated %s to version %d.", ar.ID, ar.Version) + lost, nil
	case "artifact_read":
		return e.toolArtifactRead(ctx, t, a)
	case "artifact_list":
		return e.toolArtifactList(t, a)
	case "artifact_search":
		return e.toolArtifactSearch(t, a)
	case "feed_post": // the project's feed (feed.go)
		return e.feedPost(t, a)
	case "feed_dismiss":
		return e.feedDismiss(t, a)
	case "artifact_delete":
		return e.toolArtifactDelete(t, a)

	case "attach":
		// The in-container MCP server reads the file and sends it base64-encoded.
		data, err := base64.StdEncoding.DecodeString(s("data_b64"))
		if err != nil || len(data) == 0 {
			return "", fmt.Errorf("could not read %s", s("path"))
		}
		if lim := e.UploadLimits(); int64(len(data)) > lim.MaxFile { // (the same cap as the apps' uploads)
			return "", fmt.Errorf("file too large (max %s)", sizeLimit(lim.MaxFile))
		}
		blob, err := e.PutBlob(t.ProjectID, path.Base(s("path")), data)
		if err != nil {
			return "", err
		}
		// a document's pages for the apps: the PDF the runner made for its look, else one made here
		preview := e.agentPreview(blob, data, s("preview_b64"), n("preview_pages"))
		return e.showMedia(t, blob, s("caption"), s("path"), preview, ""), nil // (a helper's: in the main chat too)

	case "automation_list", "automation_save", "automation_pause", "automation_delete":
		return e.automationTool(t, name, a)
	case "project_bootstrap", "project_bootstrap_save":
		return e.bootstrapTool(t, name, a)
	case "set_timer", "cancel_timer":
		return e.timerTool(t, name, a)
	case "skill":
		return e.skillTool(t, s("name"), s("file"))
	case "skill_save":
		return e.skillSaveTool(t, a)
	case "skill_import":
		return e.skillImportTool(ctx, t, a)
	case "skill_delete":
		return e.skillDeleteTool(t, a)
	case "accept":
		return e.Accept(ctx, t, s("chat"), strings.ToLower(s("commit")))

	case "push_branch", "open_pull_request":
		if e.stageGated(t) { // (the code its stages are held against)
			if _, err := e.stagesOf(t, a); err != nil {
				return "", fmt.Errorf("Switchboard couldn't read how this chat's stages stand (%v): try again", err)
			}
		}
		draft := "false"
		if v, ok := a["draft"].(bool); (ok && v) || (!ok && e.prsOwnWork(t)) { // (a helper's: a draft unless it says otherwise)
			draft = "true"
		}
		return e.gitAction(ctx, t, name, map[string]string{"repo": s("repo"), "branch": s("branch"), "title": s("title"), "body": s("body"), "base": s("base"),
			"draft": draft})

	case "web_search":
		out, err := e.webSearchTool(ctx, t, a)
		if err == nil {
			rt.searched() // (for the research gate, progress.go)
		}
		return out, err

	case "mcp_tools":
		return e.mcpToolsTool(t, a)
	case "mcp_call":
		return e.mcpCallTool(ctx, t, raw)

	case "review_reply": // (review.go)
		return e.reviewReply(t, raw)

	case "read_issue", "list_issues", "create_issue", "comment_issue", "set_issue_state", "set_issue_labels",
		"read_pull_request", "list_pull_requests", "comment_pull_request", "merge_pull_request":
		return e.issueTool(ctx, t, name, a)
	case "update_pull_request", "upload_media": // (prtools.go)
		return e.prTool(ctx, t, name, a)
	case "set_pull_request_state": // (prstate.go)
		return e.setPRState(ctx, t, a)
	case "project_pull_requests": // (prlist.go)
		return e.projectPullRequests(ctx, t, a)

	case "advise":
		return e.advise(ctx, rt, t, raw)

	case machineStatusTool.Name: // (pressure.go)
		return e.machineStatus(ctx, rt, t)
	case "device_start", "device_status", "device_stop": // (devices.go)
		return e.deviceTool(ctx, rt, t, name, raw)
	case "browser_start", "browser_status", "browser_stop": // (browser.go)
		return e.browserTool(ctx, rt, t, name, raw)
	case "wait_for": // (the runner answers it in the container: runner/waitfor.ts)
		return "", fmt.Errorf("wait_for runs in your container, and this chat's runner is older: wait with a short sleep and check, this time")
	case "design_kit": // (runner/designkit.ts)
		return "", fmt.Errorf("design_kit runs in your container, and this chat's runner is older: read the app's styles and components yourself this time")
	case "record": // (runner/record.ts)
		return "", fmt.Errorf("record runs in your container, and this chat's runner is older: record with Xvfb and ffmpeg x11grab yourself this time (H.264, -pix_fmt yuv420p, -movflags +faststart)")
	case "motion": // (runner/motion/tool.ts)
		return "", fmt.Errorf("motion runs in your container, and this chat's runner is older: it can't render videos this time; tell the user to start a new chat for it")
	case "video": // (runner/video/tool.ts)
		return "", fmt.Errorf("video runs in your container, and this chat's runner is older: it can't edit videos this time; tell the user to start a new chat for it")
	case "graphic": // (runner/graphic/tool.ts)
		return "", fmt.Errorf("graphic runs in your container, and this chat's runner is older: it can't draw graphics this time; tell the user to start a new chat for it")

	case "close_question": // (askclose.go)
		return e.closeQuestion(t, s("id"), s("reason"))

	case "ask_user":
		q, ask, err := parseAsk(raw)
		if err != nil {
			return "", err
		}
		if ask.Network != nil { // a network request: validated against the server's block record, card built server-side (netask.go)
			return e.networkAsk(t, ask.Network.Host)
		}
		if ask.PR != nil { // a question for one pull request's sake: name it as the user will read it
			_, r, err := e.issueRepoFor(t, ask.PR.Repo)
			if err != nil {
				return "", err
			}
			ask.PR.Repo = r.Name
			kind := ""
			if c, err := e.st.Connection(r.Conn); err == nil {
				kind = c.Kind
			}
			q = strings.TrimRight(q, "\n") + "\n\n" + askPRLine(ask.PR, kind)
			if rec := e.prRecord(t.ProjectID, ask.PR); rec != "" { // (the request's own agent's record: askrecord.go)
				q += "\n\n" + unframed(e.maskText(t.ProjectID, rec))
			}
		}
		id, asked, err := e.putQuestion(t, q, ask)
		if err != nil {
			return "", err
		}
		if asked {
			return "You already asked the user exactly this (" + id + "), and they haven't answered yet: its card still waits for them, and no second card was made. " +
				"Don't ask it again or reworded. Their answer will arrive as a message; continue with anything that doesn't depend on it, or end your turn.", nil
		}
		return "Question sent to the user (" + id + "): it shows in this chat as a card with its options, so don't repeat or announce it. " +
			"Their answer will arrive as a message; continue with anything that doesn't depend on it, or end your turn.", nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

// gitAction pushes the chat's own branch (or opens a PR for it) right away when the user's
// message for this turn allowed it. Anything else — no permission, or a different target
// branch — asks the user, with the exact commit staged now so approval publishes what
// the user saw.
func (e *Engine) gitAction(ctx context.Context, t *store.Thread, action string, a map[string]string) (string, error) {
	if e.leanNow(t) {
		return "", fmt.Errorf("you have no checkout or branch to push. Ask an agent (switchboard_spawn_agent) to merge the agents' branches, run the tests and %s; it uses these tools on its own branch",
			map[string]string{"push_branch": "push", "open_pull_request": "open the pull request"}[action])
	}
	p, r, err := e.gitRepo(t, a["repo"])
	if err != nil {
		return "", err
	}
	a["repo"] = r.Name
	if a["branch"] != "" && (!branchNameRe.MatchString(a["branch"]) || strings.Contains(a["branch"], "..")) {
		return "", fmt.Errorf("invalid branch name %q", a["branch"])
	}
	if action == "open_pull_request" && strings.TrimSpace(a["title"]) == "" {
		return "", fmt.Errorf("a title is required")
	}
	if a["base"] != "" && (!branchNameRe.MatchString(a["base"]) || strings.Contains(a["base"], "..")) {
		return "", fmt.Errorf("invalid base branch %q", a["base"])
	}
	ownBranch := a["branch"] == "" || a["branch"] == t.Branch
	// A helper's own work goes out as a draft request from its first commit, which it keeps up
	// to date while it's open: no permission needed for that (the user's rule). It marks the
	// request ready once verified (set_pull_request_state: prstate.go); merging stays the user's.
	if ownBranch && e.prsOwnWork(t) &&
		((action == "open_pull_request" && a["draft"] == "true") || (action == "push_branch" && e.openPRFor(t, r.Name) != nil)) {
		return e.runGitAction(ctx, t, action, a)
	}
	if ownBranch && action == "open_pull_request" && e.prsOwnWork(t) && e.openPRFor(t, r.Name) == nil { // (open for review at once: what ready for review asks)
		if _, err := e.stageGate(t, nil, "open it for review"); err != nil {
			return "", fmt.Errorf("%w Until then, open it as a draft (draft true)", err)
		}
	}
	g := e.automationGrant(t, e.st.Grant(t.ID)) // (an automation's run: what the user allowed it)
	if ownBranch && ((action == "push_branch" && (g.Push || g.PR)) || (action == "open_pull_request" && g.PR)) {
		return e.runGitAction(ctx, t, action, a)
	}
	key := store.NewID("ap_")
	l := e.lock("stage:" + p.ID + "/" + r.Name)
	l.Lock()
	sha, err := e.stageBranch(ctx, p, r, t.Branch, key)
	l.Unlock()
	if err != nil {
		return "", err
	}
	a["key"], a["commit"], a["action"], a["chat_branch"] = key, sha, action, t.Branch
	if same := e.sameApproval(t, a); same != "" { // (asked already, not answered yet: no second card)
		e.dropStage(p.ID, r.Name, key)
		return "The user was already asked to approve exactly this (" + same + "), for commit " + sha[:12] + ", and hasn't answered yet: its card still waits for their click, " +
			"and no second card was made. Nothing went out. " + approvalWaits, nil
	}
	body, _ := json.Marshal(a)
	it := &store.InboxItem{ProjectID: t.ProjectID, ThreadID: t.ID, Kind: "approval", Body: string(body)}
	if err := e.st.PutInbox(it); err != nil {
		return "", err
	}
	e.Emit(t.ProjectID, t.ID, "approval", map[string]string{"id": it.ID, "action": action, "repo": r.Name, "branch": a["branch"],
		"title": a["title"], "chat_branch": t.Branch, "commit": sha}, false)
	return "The user was asked to approve this (" + it.ID + "), for commit " + sha[:12] + ". You'll get a message with the result; continue with other work or end your turn. " +
		"Nothing went out yet. " + approvalWaits, nil
}

// notPushedProof, approvalWaits: what a small model got wrong with an approval waiting. The
// user wrote "yes" in the chat; it took that for the approval, asked again (a second card),
// then saw origin/<its branch> after a fetch in /work and concluded the push was done. But
// origin there is the project's shared mirror (workspace.md: Switchboard publishes every
// chat's branch to it after each turn), never GitHub or GitLab.
const (
	notPushedProof = "In /work, `origin` is Switchboard's shared mirror inside the project, not GitHub/GitLab: `origin/<your branch>` there has your commits whether or not they were pushed, so it never shows that a push happened. Only this tool's result, or the message with an approval's result, does."
	approvalWaits  = "Only the user's click on the card approves it: a message in the chat never does, whatever it says, so don't call this again for the same commit. " +
		"And `origin/<your branch>` in /work is Switchboard's shared mirror, not GitHub/GitLab: it doesn't show that anything was pushed."
)

// sameApproval: the chat's approval still waiting for the user that asks exactly what a
// does (the same action, repository, branch, commit and request fields; the key is the
// staged commit's own name, new every time), or "".
func (e *Engine) sameApproval(t *store.Thread, a map[string]string) string {
	ids, _ := e.st.PendingInboxItems(t.ID, a["action"])
	for _, id := range ids {
		it, err := e.st.InboxItem(id)
		if err != nil || it.Kind != "approval" {
			continue
		}
		b, err := approvalFields(it.Body)
		if err != nil {
			continue
		}
		same := true
		for _, k := range []string{"action", "repo", "branch", "commit", "chat_branch", "title", "body", "base", "draft"} {
			same = same && a[k] == b[k]
		}
		if same {
			return it.ID
		}
	}
	return ""
}

// putQuestion shows the user a question as a card and returns its id. The identical question
// still open in this chat keeps its card (asked: true): no second one, no second event.
func (e *Engine) putQuestion(t *store.Thread, text string, ask Ask) (id string, asked bool, err error) {
	askJSON, _ := json.Marshal(ask)
	l := e.lock("ask:" + t.ID) // (two identical calls at once: one card)
	l.Lock()
	defer l.Unlock()
	if same, err := e.sameQuestion(t, text, askJSON); err != nil || same != "" {
		return same, same != "", err
	}
	it := &store.InboxItem{ProjectID: t.ProjectID, ThreadID: t.ID, Kind: "question", Body: text, Ask: askJSON}
	if err := e.st.PutInbox(it); err != nil {
		return "", false, err
	}
	e.askingAgain(t.ID)
	e.Emit(t.ProjectID, t.ID, "question", map[string]any{"id": it.ID, "text": it.Body, "ask": ask}, false)
	return it.ID, false, nil
}

// sameQuestion: the chat's question still waiting for the user with exactly this text and
// these ways to answer it (kind, options, subject), or "".
func (e *Engine) sameQuestion(t *store.Thread, text string, ask []byte) (string, error) {
	open, err := e.st.OpenQuestions(t.ID)
	if err != nil {
		return "", err
	}
	for _, it := range open {
		if it.Body == text && bytes.Equal(it.Ask, ask) {
			return it.ID, nil
		}
	}
	return "", nil
}

func (e *Engine) runGitAction(ctx context.Context, t *store.Thread, action string, a map[string]string) (string, error) {
	if action == "open_pull_request" {
		pr, err := e.OpenPR(ctx, t, a["repo"], a["title"], a["body"], a["base"], a["key"], a["draft"] == "true")
		if err != nil {
			return "", err
		}
		word := map[string]string{"pull_request": "Pull request", "merge_request": "Merge request"}[pr.Kind]
		if pr.Exists {
			return fmt.Sprintf("%s #%d was already open and now has your latest commits: %s", word, pr.Number, pr.URL), nil
		}
		return fmt.Sprintf("Opened %s #%d: %s", strings.ToLower(word), pr.Number, pr.URL), nil
	}
	var res *PushResult
	var err error
	if a["key"] != "" { // approved: publish exactly the staged commit
		p, r, err2 := e.gitRepo(t, a["repo"])
		if err2 != nil {
			return "", err2
		}
		target := a["branch"]
		if target == "" {
			target = t.Branch
		}
		l := e.lock("stage:" + p.ID + "/" + r.Name)
		l.Lock()
		res, err = e.pushStaged(ctx, t, p, r, a["key"], target)
		l.Unlock()
	} else {
		res, err = e.Push(ctx, t, a["repo"], a["branch"])
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Pushed %s to %s (commit %s): %s", res.Branch, res.Repo, res.Commit[:12], res.URL), nil
}

// listAgentsMax: list_agents shows this many chats, the most recently active.
const listAgentsMax = 60

// waitResult is what wait_for_messages returns of the messages that came. A message from
// the user says so: bare, a small model read it as one more line of the work at hand and
// went on with its helpers instead of doing what the user asked. It's Switchboard's own
// note (a tool's result), so it comes in the chat's keyed frame (notekey.go).
func (e *Engine) waitResult(t *store.Thread, mails []store.Mail) string {
	return strings.TrimLeft(e.noteFrame(t.ID, e.waitBody(mails)), "\n")
}

func (e *Engine) waitBody(mails []store.Mail) string {
	parts := make([]string, len(mails))
	for i, m := range mails {
		parts[i] = e.formatMailOnly(mails[i:i+1], nil)
		if m.Kind == "user" {
			parts[i] = "[Switchboard] The user wrote to you. Their message comes first: do what it asks now, before going on with anything else.\n" + parts[i]
		}
	}
	// (the reminder of open questions once, after them all, last)
	return strings.Join(parts, "\n\n---\n\n") + e.recallNoteFor(mails) + e.questionNoteFor(mails)
}

// waitResultWithDeferred is waitResult plus the notice of long mail that stayed pending for
// the next turn's prompt (its id, sender, size and opening words; read_mail serves it whole).
func (e *Engine) waitResultWithDeferred(t *store.Thread, mails []store.Mail, notice, readNote string) string {
	body := ""
	if len(mails) > 0 {
		body = e.waitBody(mails)
	}
	if readNote != "" {
		if body != "" {
			body = readNote + "\n\n" + body
		} else {
			body = readNote
		}
	}
	if notice != "" {
		if body != "" {
			body += "\n\n---\n\n" + notice
		} else {
			body = notice
		}
	}
	return strings.TrimLeft(e.noteFrame(t.ID, body), "\n")
}

// waitSummaryQueued: a wait timed out with deferred mail already pointed at this turn.
func (e *Engine) waitSummaryQueued(n int) string {
	if n == 1 {
		return "No new messages yet. 1 queued message is already pointed at for your next turn — its full text arrives as a prompt then; read it now with switchboard_read_mail."
	}
	return fmt.Sprintf("No new messages yet. %d queued messages are already pointed at for your next turn — their full text arrives as a prompt then; read one now with switchboard_read_mail.", n)
}

// helpersAtWork: a chat's helpers, and whether any of them (or theirs) is at work: in a
// turn, running, starting, or with messages waiting to start it (unless its start failed:
// nothing retries that by itself). The waiting messages are counted before the status is
// read again: a turn confirms its messages before it says it's running.
func (e *Engine) helpersAtWork(t *store.Thread) ([]store.Thread, bool) {
	kids, _ := e.st.Children(t.ID)
	if len(kids) == 0 {
		return nil, false
	}
	pending, _ := e.st.PendingMailCounts() // (one query, not one per agent: this runs on every wake of a wait)
	for _, k := range kids {
		if e.busy(k.ID) || working(&k) || (pending[k.ID] > 0 && k.Status != "error") || e.busyHelpers(k.ID, 1) || e.consultEnding(&k) || e.ModelWaitOf(k.ID) != nil { // (waiting for its model, it carries on by itself: modelwait.go)
			return kids, true
		}
	}
	return kids, false
}

// consultEnding: the word that this consult ended is on its way: it's being shut down, or it's a
// stage whose turn ended (consultTurnEnded asks it for its report or ends it).
func (e *Engine) consultEnding(k *store.Thread) bool {
	if _, on := e.consultWatch.Load("ending:" + k.ID); on { // (its asker isn't told yet)
		return true
	}
	closing := k.Consult == consultEnded && time.Since(time.UnixMilli(k.Updated)) < time.Minute
	return (closing || k.Consult == consultWorking && consultStage(k) != "") && e.consultRec(k.ID).Outcome == ""
}

// sayIdleNow: wait_for_messages may answer at once that no helper is at work, unless it just
// did: an agent that waits again anyway then waits as asked (for its timeout) instead of
// spinning on instant answers.
func (rt *threadRT) sayIdleNow() bool {
	if rt == nil {
		return true
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if time.Since(rt.toldIdle) < time.Minute {
		return false
	}
	rt.toldIdle = time.Now()
	return true
}

// forgetIdle: an agent was started: the last word that none is at work no longer counts.
func (rt *threadRT) forgetIdle() {
	if rt == nil {
		return
	}
	rt.mu.Lock()
	rt.toldIdle = time.Time{}
	rt.mu.Unlock()
}

// markIdle: a wait says no helper is at work (the runner asks again if one started: runner/starts.ts).
type idleKey struct{}

func withIdle(ctx context.Context, idle *bool) context.Context {
	return context.WithValue(ctx, idleKey{}, idle)
}

func markIdle(ctx context.Context) {
	if p, ok := ctx.Value(idleKey{}).(*bool); ok {
		*p = true
	}
}

// waitSummary is wait_for_messages' answer when nothing came, and whether a helper is at work.
// With no helper at work (none running, starting or with messages waiting to start it) nothing
// is on its way: saying "wait again" then kept an orchestrator waiting on idle helpers for good.
func (e *Engine) waitSummary(ctx context.Context, t *store.Thread) (string, bool) {
	kids, busy := e.helpersAtWork(t)
	if len(kids) == 0 {
		return "No new messages yet.", false
	}
	var s []string
	archived := 0
	for _, k := range kids {
		if k.Archived && !working(&k) { // (finished: counted, not listed: a long-lived coordinator has had a hundred)
			archived++
			continue
		}
		status := k.Status
		if e.ModelWaitOf(k.ID) != nil {
			status = "waiting for its model (it carries on by itself when the model answers)"
		}
		s = append(s, fmt.Sprintf("%s%s: %s", k.ID, roleTag(k.Role), status))
	}
	if archived > 0 {
		s = append(s, fmt.Sprintf("%d finished and archived", archived))
	}
	if busy {
		if leanChat(t) { // (a coordinator is woken by its agents' messages: no need to sit waiting)
			return "No new messages yet. Agents: " + strings.Join(s, "; ") + ". End your turn: their reports and questions start a new turn for you.", true
		}
		return "No new messages yet. Agents: " + strings.Join(s, "; ") + ". Call wait_for_messages again to keep waiting.", true
	}
	next := "Answer the user now (team_status shows what each agent last said) and end your turn."
	if t.Kind == "sub" { // a helper with helpers of its own answers to its parent
		next = "Finish your task with what they gave you (team_status shows what each said) and report it, or tell your parent what you need."
	}
	markIdle(ctx)
	return "No new messages. None of your agents is working (" + strings.Join(s, "; ") + "), so nothing is on its way from them: " +
		"don't wait again. " + e.deliveredReports(t) + next + " If an agent (or anyone else) writes later, its message starts a new turn for you.", false
}

// deliveredReports names the consult reports the chat was handed and hasn't acknowledged.
func (e *Engine) deliveredReports(t *store.Thread) string {
	var ids []string
	for _, c := range e.unackedConsults(t, true) {
		ids = append(ids, fmt.Sprintf("%s%s (mail #%d)", c.ID, roleTag(c.Role), e.consultRec(c.ID).Report))
	}
	if len(ids) == 0 {
		return ""
	}
	return "You were already given the report of " + strings.Join(ids, ", ") + ": if you don't have it, read it again with switchboard_read_mail " +
		"and its mail id; act on it, then call switchboard_ack_consult. "
}

// leanChat: a project's main chat, its orchestrator, which gives all code work to helpers.
// It runs light and starts at once: the plain base image, no checkout or branch of its own,
// nothing fetched or built before it starts, and it stays up between messages.
func leanChat(t *store.Thread) bool { return isMainChat(t) }

func isMainChat(t *store.Thread) bool { return t.Kind == "orchestrator" && t.ParentID == "" }

// WarmUp starts a lean chat's container ahead of the user's message (apps ask for a project's
// main chat when it's opened), so the message doesn't wait for its agent to start. A failure
// is only logged. An orchestrator from before isn't warmed: its first lean start hands over
// its branch with a note (goLean), which should come with the user's next message.
func (e *Engine) WarmUp(t *store.Thread) {
	if e.leanNow(t) && !t.Archived && t.Status != "error" {
		e.goBG(func() { e.startChat(t.ID, true) })
	}
}

// MainThread returns the project's main chat (its orchestrator), creating it if needed.
func (e *Engine) MainThread(projectID string) (*store.Thread, error) {
	l := e.lock("main:" + projectID)
	l.Lock()
	defer l.Unlock()
	p, err := e.st.Project(projectID)
	if err != nil {
		return nil, err
	}
	threads, err := e.st.Threads(projectID)
	if err != nil {
		return nil, err
	}
	for i := range threads {
		if isMainChat(&threads[i]) {
			return &threads[i], nil
		}
	}
	if p.DefaultModel == "" {
		return nil, fmt.Errorf("pick a default model for the project first")
	}
	t := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Title: p.Name, ModelID: p.DefaultModel}
	if err := e.st.CreateThread(t); err != nil {
		return nil, err
	}
	e.Emit(p.ID, t.ID, "thread", t, false)
	return t, nil
}

// Spawn creates a helper chat under parent and starts it on its task.
func (e *Engine) Spawn(parent *store.Thread, role, task, modelID string) (*store.Thread, error) {
	return e.spawn(parent, role, task, modelID, store.Grant{})
}

// spawn starts a helper; grant is the user's permission its parent passes on (passOn).
func (e *Engine) spawn(parent *store.Thread, role, task, modelID string, grant store.Grant) (*store.Thread, error) {
	return e.spawnWith(parent, role, task, modelID, grant, nil)
}

// spawnWith is spawn; made, when given, runs once the helper exists and before anything
// can start it (a memory tidy records itself there).
func (e *Engine) spawnWith(parent *store.Thread, role, task, modelID string, grant store.Grant, made func(*store.Thread)) (*store.Thread, error) {
	return e.spawnPrepared(parent, role, task, modelID, "", grant, nil, made, false)
}

// spawnPrepared is spawnWith; prep, when given, completes the helper before it's stored
// (an automation's run: its title, automation and repositories are written with it, so
// nothing can start it without them; spawn_agent's title).
// effort is the agent's reasoning effort: a level its model takes, or "" for the project's for
// its default agent model, else its parent's when it runs the parent's model (else none).
// userFiles (a spawn_agent call): a task naming no file gets the user's latest ones (handFiles),
// and a task one of the caller's agents already has is refused (sameTaskAgent).
func (e *Engine) spawnPrepared(parent *store.Thread, role, task, modelID, effort string, grant store.Grant, prep, made func(*store.Thread), userFiles bool) (*store.Thread, error) {
	if task == "" {
		return nil, fmt.Errorf("task is required")
	}
	if e.depth(parent) >= e.cfg.MaxDepth {
		return nil, fmt.Errorf("agents at this depth cannot start more agents")
	}
	// One spawn at a time per project, and the helper is "starting" from the moment it exists
	// (its container starts in the background): spawns in one breath (parallel tool calls)
	// each count the ones before them.
	l := e.lock("spawn:" + parent.ProjectID)
	l.Lock()
	defer l.Unlock()
	if userFiles { // (under the lock: the same call twice in one breath starts one agent)
		if k := e.sameTaskAgent(parent, task); k != nil {
			return nil, e.sameTaskError(k)
		}
	}
	active, err := e.activeAgents(parent.ProjectID) // helpers doing work right now; idle or finished ones don't count
	if err != nil {
		return nil, err
	}
	if active >= e.cfg.MaxActive { // (errAgentLimit: a coordinator's is tracked as pending, state.go)
		return nil, &agentLimitError{active, e.cfg.MaxActive}
	}
	if modelID, err = e.spawnModel(parent, modelID); err != nil {
		return nil, err
	}
	if effort != "" {
		if err := e.CheckEffort(modelID, effort); err != nil {
			return nil, err
		}
	} else if effort = e.agentEffort(parent.ProjectID, modelID); effort == "" && modelID == parent.ModelID {
		effort = parent.Effort
	}
	if role = store.CleanRole(role); role == "" {
		role = "agent"
	}
	// (a helper of a chat limited to some repositories, such as an automation's run, is too)
	child := &store.Thread{ProjectID: parent.ProjectID, ParentID: parent.ID, Kind: "sub", Role: role, ModelID: modelID,
		Repos: parent.Repos, Effort: effort, Status: "starting"}
	if prep != nil {
		prep(child)
	}
	untitled := child.Title == ""
	if untitled {
		child.Title = fallbackTitle(role, task)
	}
	if err := e.st.CreateThread(child); err != nil {
		return nil, err
	}
	if err := e.stagesAtStart(child); err != nil { // (without it, it would be held to none)
		_ = e.st.SetThreadStatus(child.ID, "error")
		return nil, fmt.Errorf("couldn't record the project's stages for it: %w", err)
	}
	if made != nil {
		made(child)
	}
	if child.Automation == "" && untitled { // (an automation's run is titled after it; a title spawn_agent gave stays)
		e.autoTitle(child, task)
	}
	e.Emit(child.ProjectID, child.ID, "thread", child, false)
	price := ""
	if m, err := e.st.Model(modelID); err == nil {
		price = modelPrice(*m) // the helper card shows it
	}
	e.Emit(parent.ProjectID, parent.ID, "subagent_started", map[string]any{"child": child.ID, "role": role, "title": child.Title, "model": modelID, "task": task,
		"grant": map[string]bool{"push": grant.Push, "pr": grant.PR}, "price": price, "effort": effort}, false)
	handed := e.handFiles(parent, child, task, userFiles)
	taskEv := map[string]any{"from": parent.ID, "to": child.ID, "text": task, "kind": "task"}
	if len(handed) > 0 {
		taskEv["files"] = fileNames(handed) // (the apps show what went with it)
	}
	e.Emit(child.ProjectID, child.ID, "agent_message", taskEv, false)
	// the task is the parent agent's words: framed like any message from an agent
	if err := e.st.PutMail(&store.Mail{ThreadID: child.ID, FromThread: parent.ID, Kind: "task", Body: task, Grant: grant, PassedOn: grant.Push || grant.PR,
		Attachments: handed}); err != nil {
		return nil, err
	}
	e.wake(child.ID)
	return child, nil
}

// deliver puts a message in the recipient's mailbox and shows it in both chats.
func (e *Engine) deliver(from, to *store.Thread, kind, text string) error {
	return e.deliverMail(from, to, kind, text, runNote{})
}

// runNote is a report's run line (runledger.go), and its short form for the coordinator's
// state note (on the event only).
type runNote struct {
	line, brief string
	outcome     string              // the agent's one line for its Work card (work.go)
	verdict     string              // a tester's or reviewer's
	handed      *[]store.Attachment // (set: the files the mail carries, for the sender's tool result)
	mailID      *int64              // (set: the mail's id, when it starts a turn)
	storedBytes *int                // (set: the length of the body as stored, after framing)
}

// deliverMail is deliver, for a report with its run line (runledger.go): a field of its own on
// the mail and the event, never part of the agent's text.
func (e *Engine) deliverMail(from, to *store.Thread, kind, text string, run runNote) error {
	return e.deliverOpts(from, to, kind, text, run, true)
}

// deliverOpts is deliverMail; without urgent, an agent's message to its coordinator sent in
// the middle of its turn is held (held.go).
func (e *Engine) deliverOpts(from, to *store.Thread, kind, text string, run runNote, urgent bool) error {
	if text == "" {
		return fmt.Errorf("empty message")
	}
	if to.Consult == consultEnded { // (a read-only archive: consult.go)
		return fmt.Errorf("consult agent %s has ended: its chat is a read-only archive", to.ID)
	}
	handed := e.handFiles(from, to, text, false)
	payload := map[string]any{"from": from.ID, "to": to.ID, "text": text, "kind": kind}
	if len(handed) > 0 {
		payload["files"] = fileNames(handed) // (the apps show what went with it)
	}
	if run.line != "" {
		payload["run_line"] = run.line
	}
	if run.brief != "" {
		payload["run_brief"] = run.brief
	}
	if run.outcome != "" {
		payload["outcome"] = run.outcome
	}
	if run.verdict != "" {
		payload["verdict"] = run.verdict
	}
	held := !urgent && kind == "agent" && from.Kind == "sub" && to.ID == from.ParentID && e.inTurn(from) && !e.userStopped(to)
	stoppedNote := !held && to.ID == from.ParentID && e.userStopped(to)
	if held || stoppedNote {
		// It starts no turn: the apps don't count it as waiting (no "Queued" for a coordinator
		// whose agent is still at work, or that the user stopped), as PendingMail doesn't.
		payload["starts_turn"] = false
	}
	e.Emit(from.ProjectID, from.ID, "agent_message", payload, false)
	e.Emit(to.ProjectID, to.ID, "agent_message", payload, false)
	if to.ID == from.ParentID { // (it kept its coordinator in the loop this turn: endedSilently)
		if rt := e.liveRuntime(from.ID); rt != nil {
			rt.mu.Lock()
			rt.toldParent = true
			rt.mu.Unlock()
		}
	}
	var grant store.Grant
	if kind == "agent" && to.Kind == "sub" && to.ParentID == from.ID { // the coordinator passing on what the user said (passOn)
		grant = e.passOn(from)
	}
	m := store.Mail{ThreadID: to.ID, FromThread: from.ID, Kind: kind, Body: text, RunLine: run.line, Grant: grant, PassedOn: grant.Push || grant.PR,
		Attachments: handed}
	if run.handed != nil {
		*run.handed = m.Attachments
	}
	if held {
		// Mid-turn news for its coordinator (progress, a finding): it waits for the coordinator's
		// next turn instead of starting one, so a stream of updates isn't a stream of turns (and
		// of "nothing new" lines to the user). It starts one once the agent waits for an answer,
		// its turn ends, or it has waited heldMailMax (releaseHeld). A coordinator waiting for
		// messages, or busy, gets it now (a signal, no start).
		m.Kind = store.HeldMail
		if err := e.st.PutMail(&m); err != nil {
			return err
		}
		if run.mailID != nil {
			*run.mailID = m.ID
		}
		if run.storedBytes != nil {
			*run.storedBytes = len(m.Body)
		}
		if rt := e.liveRuntime(to.ID); rt != nil {
			rt.signal()
		}
		return nil
	}
	if stoppedNote {
		// The user stopped its coordinator: it reads this with its next turn (the user's
		// message starts it), framed as the agent's as a Stop keeps them (stopMail), and
		// nothing starts it meanwhile.
		_, shown := e.mailFiles(to, []store.Mail{m}, true) // (its files go on with it: shown as images then)
		m.Body, m.Kind, m.RunLine = e.formatMailOnly([]store.Mail{m}, shown), store.NoteMail, ""
		if err := e.st.PutMail(&m); err != nil {
			return err
		}
		if run.mailID != nil {
			*run.mailID = m.ID
		}
		if run.storedBytes != nil {
			*run.storedBytes = len(m.Body)
		}
		return nil
	}
	if err := e.st.PutMail(&m); err != nil {
		return err
	}
	if run.mailID != nil {
		*run.mailID = m.ID
	}
	if run.storedBytes != nil {
		*run.storedBytes = len(m.Body)
	}
	e.wakeForMail(to)
	return nil
}

// wakeForMail: mail that starts a turn is waiting for the chat: it comes back to idle and out
// of the archive, and is started.
func (e *Engine) wakeForMail(to *store.Thread) {
	if to.Consult == consultEnded { // (nothing reopens it: consult.go)
		return
	}
	if to.Status == "done" || to.Status == "stopped" || to.Status == "error" { // (error: the wake tries its start again)
		e.setStatus(to, "idle")
	}
	_ = e.SetArchived(to.ID, false) // a message brings a chat back out of the archive
	e.wake(to.ID)
}

// AnswerInbox records the user's answer and delivers it to the asking agent. For approvals
// the answer is "approve" or "deny"; an approved action runs now and the agent is told.
func (e *Engine) AnswerInbox(id, answer string) error {
	return e.AnswerInboxAlways(id, answer, false)
}

// AnswerInboxAlways is AnswerInbox; always, with an approved connected-tool call, also sets
// that tool to Allow in the project.
func (e *Engine) AnswerInboxAlways(id, answer string, always bool) error {
	return e.answerInbox(id, answer, always, "")
}

// answerInbox: via "" the user's own answer; fromOperator, one Operator wrote and the user
// approved, to a plain question only (opAnswerable), which reaches the agent as Operator's.
func (e *Engine) answerInbox(id, answer string, always bool, via string) error {
	var asked Ask
	it, err := e.st.AnswerInbox(id, answer, func(it *store.InboxItem, answer string) (string, error) {
		if via != "" {
			if err := opAnswerable(it); err != nil {
				return "", err
			}
		}
		var ask Ask
		if it.Kind != "question" || len(it.Ask) == 0 || json.Unmarshal(it.Ask, &ask) != nil {
			return answer, nil
		}
		asked = ask
		return ask.answer(answer)
	})
	if err != nil {
		return err
	}
	answer = it.Answer
	// a notice (an automation couldn't start, a sign-in to renew, a machine's resources need
	// the user): read, nothing to deliver; nor is there anything for an item of no chat
	if it.Kind == "automation" || it.Kind == "mcp_auth" || it.Kind == "resource" || it.ThreadID == "" {
		return nil
	}
	if it.Kind == "approval" {
		return e.resolveApproval(it, answer, always)
	}
	if asked.Network != nil { // a network request: the grant or denial is applied here (netask.go)
		return e.resolveNetworkAsk(it, answer)
	}
	if rule, err := e.ruleAnswered(it); rule { // a memory tidy's question: applied here (memtidy.go)
		return err
	}

	shown := map[string]string{"id": it.ID, "question": it.Body, "text": answer}
	if via != "" {
		shown["via"] = via
	}
	e.Emit(it.ProjectID, it.ThreadID, "answer", shown, false)
	_ = e.SetArchived(it.ThreadID, false) // it has work again
	if via != "" {
		if err := e.st.PutMail(&store.Mail{ThreadID: it.ThreadID, FromThread: fromOperator, Kind: store.OperatorMail,
			Body: "The answer to your question.\nQ: " + it.Body + "\nA: " + answer}); err != nil {
			return err
		}
		e.wake(it.ThreadID)
		return nil
	}
	// A Yes to a question about one pull request permits that action on that request alone,
	// for the turn this answer starts and once (askgrant.go).
	if err := e.st.PutMail(&store.Mail{ThreadID: it.ThreadID, FromThread: "user", Kind: "answer",
		Body: "Q: " + it.Body + "\nA: " + answer, Grant: store.Grant{Ask: askedPRGrant(it, asked, answer)}}); err != nil {
		return err
	}
	e.wake(it.ThreadID)
	return nil
}

// approvalFields: an approval's body, its string fields (others, such as an old proposal's list, are left out).
func approvalFields(body string) (map[string]string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return nil, err
	}
	a := make(map[string]string, len(raw))
	for k, v := range raw {
		var s string
		if json.Unmarshal(v, &s) == nil {
			a[k] = s
		}
	}
	return a, nil
}

func (e *Engine) resolveApproval(it *store.InboxItem, answer string, always bool) error {
	a, err := approvalFields(it.Body)
	if err != nil {
		return err
	}
	approved := answer == "approve"
	if a["action"] == "tool" { // ask mode: a command or edit waiting in the chat
		e.resolvePermission(it, approved)
		return nil
	}
	if a["action"] == "skill_save" || a["action"] == "skill_import" || a["action"] == "skill_delete" { // an agent's skill change, made only with the user's go-ahead
		e.resolveSkillApproval(it, approved, a)
		return nil
	}
	if a["action"] == "automation_save" { // an agent's automation, saved only as the user approved it
		e.resolveAutomationApproval(it, approved, a)
		return nil
	}
	if a["action"] == "bootstrap_save" { // an agent's bootstrap script, saved and built as the user approved it
		e.resolveBootstrapApproval(it, approved, a)
		return nil
	}
	if a["action"] == "mcp_call" { // a connected tool's call, run exactly as asked (mcp.go)
		e.resolveMcpApproval(it, approved, always && approved, a)
		return nil
	}
	// The generic git actions run in the chat's context, so its record is needed. A chat gone
	// (a delete racing the answer) doesn't drop the answer: it's recorded, there is nothing to
	// run it for, and the item is the delete's to remove.
	t, err := e.st.Thread(it.ThreadID)
	if err != nil {
		e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": approved, "action": a["action"]}, false)
		return nil
	}
	e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": approved, "action": a["action"]}, false)
	defer func() {
		if !approved {
			e.dropStage(it.ProjectID, a["repo"], a["key"])
		}
	}()
	action := strings.ReplaceAll(a["action"], "_", " ")
	deliver := func(text, outcome string) {
		e.tellOutcome(t.ID, text, fmt.Sprintf("its %s for %s was %s", action, a["repo"], outcome), outcome != "approved by the user and done")
	}
	if !approved {
		deliver(fmt.Sprintf("[The user declined: %s for %s]", action, a["repo"]), "declined by the user")
		return nil
	}
	e.goBG(func() { // network work; the answer returns immediately
		ctx, cancel := context.WithTimeout(e.bgCtx, 3*time.Minute)
		defer cancel()
		out, err := e.runGitAction(ctx, t, a["action"], a)
		e.dropStage(it.ProjectID, a["repo"], a["key"])
		if err != nil {
			e.Emit(it.ProjectID, it.ThreadID, "error", map[string]string{"message": err.Error()}, false)
			deliver(fmt.Sprintf("[Approved by the user, but it failed] %q", clip(strings.Join(strings.Fields(err.Error()), " "), 300)), "approved by the user, but it failed")
			return
		}
		deliver("[Approved by the user] "+out, "approved by the user and done")
	})
	return nil
}

// putBlobPause, in tests, runs between PutBlob's file and its row.
var putBlobPause func()

// PutBlob stores content-addressed bytes and records metadata.
func (e *Engine) PutBlob(projectID, name string, data []byte) (*store.Blob, error) {
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	p := e.BlobPath(sha)
	// under blobMu, the file and its row together: the sweep of stray blob files (a file with no
	// row, an hour old) can't remove the file found here before its row is written
	e.blobMu.Lock()
	defer e.blobMu.Unlock()
	// (a file there of another size is a write cut short: replaced; its own temporary file, as the
	// same bytes may arrive twice at once)
	if fi, err := os.Stat(p); err != nil || fi.Size() != int64(len(data)) {
		if err := osutil.WriteFile(p, bytes.NewReader(data), 0o600); err != nil {
			return nil, err
		}
	}
	if putBlobPause != nil {
		putBlobPause() // (tests: a sweep meanwhile)
	}
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	b := &store.Blob{SHA: sha, Mime: blobMime(name, head), Size: int64(len(data)), Name: name, ProjectID: projectID} // (one type table for every way in)
	return b, e.st.PutBlob(b)
}

// reportDeliveredTidy: a memory tidy's report isn't mail; it is recorded in the main chat.
const reportDeliveredTidy = "Report stored: the memory tidy is recorded in the main chat. Your task is complete: end your turn now, without another message (don't summarize or repeat the report)."

// fileUnread: an artifact call that gave file and no content (the runner reads the file into
// content, so the file reached the server unread).
func fileUnread(t *store.Thread, a map[string]any, content string) error {
	if f, _ := a["file"].(string); f == "" || content != "" {
		return nil
	}
	if leanChat(t) {
		return fmt.Errorf("file works in an agent's workspace, and this chat has none: give the content")
	}
	return fmt.Errorf("this chat's runner is older and doesn't read file: give the content (a new chat gets the newer runner)")
}
