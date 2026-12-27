package core

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Long mail never rides a tool result: OpenCode cuts the middle out of a generic tool result
// over 51,200 B / 2,000 lines (toolOutputMaxBytes, toolOutputMaxLines), after Switchboard's
// own hooks. Mail over inlineMailMax stays waiting for the next turn's prompt
// and a tool result carries only a notice with its mail id; read_mail serves the whole text,
// paged, from storage.
const (
	inlineMailMax   = 16 * 1024 // one message's body
	inlineMailTotal = 17 * 1024 // all inline mail's cost (store mailCost: body + run line + files + 256 B) in one handover
	inlineMailLines = 600       // all inline bodies' lines in one handover
	// a turn's prompt: at most this many messages, of at most this much mailCost (the first
	// always, whatever its size); the rest wait, listed in a notice (TakeMailBudget)
	promptMailMax   = toolOutputMaxBytes
	promptMailCount = 20
	// promptMailHardMax caps one message in a turn's prompt: over it the prompt carries the
	// first read_mail page and a pointer, so a multi-MB report can't fail the turn on context.
	promptMailHardMax = 128 * 1024
	noticeMaxBytes    = 4 * 1024 // the long-mail notice itself (entries + "… and N more")
	// noticeMaxEntries: mail listed in one notice (each one's preview is read from its body)
	noticeMaxEntries = 20
	mailReadDefault  = 24_000
	mailReadMax      = 32_000
	// mailReadMaxLines: a read_mail page's lines, well under OpenCode's 2,000 (with the
	// page's header, footer and frame, and a note the plugin may add after it)
	mailReadMaxLines  = 1_500
	mailNoticePreview = 240
)

func mailKindLabel(kind string) string {
	switch kind {
	case "agent":
		return "message"
	case "user":
		return "user message"
	case "report":
		return "report"
	case store.RelayMail:
		return "relay"
	case store.NoteMail, store.HeldMail:
		return "note"
	}
	return kind
}

// agentWritten: mail whose text an agent wrote, which a chat reads inside an <agent-message>
// frame (formatMailOnly frames the same kinds); the user's words and Switchboard's own go
// as they are.
func agentWritten(kind string) bool {
	switch kind {
	case "user", "answer", store.RelayMail, "system", prMailKind, store.NoteMail, store.OperatorMail:
		return false
	}
	return true
}

// agentFrameKind is the kind an agent's mail is framed with (formatMailOnly's).
func agentFrameKind(kind string) string {
	switch kind {
	case "report", "task":
		return kind
	}
	return "message"
}

// mailText is a stored message's text as Switchboard shows it outside the agent's prompt:
// read_mail, the mail routes of the API, a notice's preview. Secret values (the project's,
// and the server's credentials) are masked, as in events; offsets and sizes refer to this.
func (e *Engine) mailText(projectID, s string) string {
	if s == "" {
		return s
	}
	return e.ServerMask(projectID)(s)
}

// MaskedMail is m as the API serves it: body, run line and attachment names masked
// (mailText) with the project of the chat it's read through.
func (e *Engine) MaskedMail(projectID string, m store.Mail) store.Mail {
	mask := e.ServerMask(projectID)
	if m.Body != "" {
		m.Body = mask(m.Body)
	}
	if m.RunLine != "" {
		m.RunLine = mask(m.RunLine)
	}
	if len(m.Attachments) > 0 {
		atts := make([]store.Attachment, len(m.Attachments))
		copy(atts, m.Attachments)
		for i := range atts {
			atts[i].Name = mask(atts[i].Name)
		}
		m.Attachments = atts
	}
	return m
}

// noticeWorthy: deferred mail a notice points at: too long (body, lines or cost) for any
// tool result, or held behind such a message of its sender. (Mail left only for the shared
// budget of one handover comes with a later tool result.)
func noticeWorthy(mails []store.Mail) []store.Mail {
	var out []store.Mail
	for _, m := range mails {
		if m.Behind || mailBytes(m) > inlineMailMax || m.Cost > inlineMailTotal || m.Lines > inlineMailLines {
			out = append(out, m)
		}
	}
	return out
}

// mailBytes: a message's stored size, read (Body) or not (Bytes).
func mailBytes(m store.Mail) int {
	if m.Body != "" {
		return len(m.Body)
	}
	return m.Bytes
}

// mailNotice is what a tool result (or a turn's prompt) says of mail it doesn't carry: how
// many wait, when they come, and as many entries as fit noticeMaxBytes (at most
// noticeMaxEntries), each with its stable mail id, sender, size and opening words.
type mailNotice struct {
	head    string
	entries []string     // one line per listed mail, in order
	mails   []store.Mail // all of them (entries holds the first len(entries))
}

// noticeNextTurn: the mail waits for the next turn (a mid-turn notice); noticeLeftOver: a
// turn's prompt held what fit, and these wait after it.
const (
	noticeNextTurn = iota
	noticeLeftOver
)

func (e *Engine) newMailNotice(t *store.Thread, mails []store.Mail, when int) *mailNotice {
	if len(mails) == 0 {
		return nil
	}
	noun := "messages"
	if len(mails) == 1 {
		noun = "message"
	}
	n := &mailNotice{mails: mails}
	if when == noticeLeftOver {
		n.head = fmt.Sprintf("[Switchboard] %d more %s waiting: this prompt holds as much mail as fits. "+
			"They come with a later tool result (a long one: at your next turn); to read one now, use switchboard_read_mail with its id.", len(mails), noun)
	} else {
		n.head = fmt.Sprintf("[Switchboard] %d %s queued for your next turn: too long for a tool result (or behind a long one from the same sender, "+
			"kept in order) — the full text arrives as a prompt at your next turn. To read one now, use switchboard_read_mail with its id.", len(mails), noun)
	}
	for _, m := range mails {
		if fromUserMail(m) {
			n.head += " A permission the user's message gives applies once the message itself is delivered."
			break
		}
	}
	labels := map[string]string{}
	for i, m := range mails {
		if i >= noticeMaxEntries {
			break
		}
		l, ok := labels[m.FromThread]
		if !ok {
			l = e.agentLabel(m.FromThread)
			labels[m.FromThread] = l
		}
		line := fmt.Sprintf("\n- mail #%d from %s (%s, %d bytes): %q", m.ID, l, mailKindLabel(m.Kind), mailBytes(m), e.mailPreview(t, m))
		if len(m.Attachments) > 0 {
			line += fmt.Sprintf(" (with %d attached file(s))", len(m.Attachments))
		}
		n.entries = append(n.entries, line)
	}
	return n
}

func fromUserMail(m store.Mail) bool {
	return m.FromThread == "user" && (m.Kind == "user" || m.Kind == "answer")
}

// mailPreview: a message's opening words, masked, on one line. The whole body is masked
// before it is cut: a secret longer than the cut (or starting in the opening) must never
// show even its prefix, and ServerMask only replaces whole forms.
func (e *Engine) mailPreview(t *store.Thread, m store.Mail) string {
	const read, keep = 4096, 2048 // (characters kept; bytes kept of the masked opening when cut)
	body := m.Body
	if body == "" && m.ID > 0 {
		if full, err := e.st.MailByID(m.ID); err == nil {
			body = full.Body
		}
	}
	body = e.mailText(t.ProjectID, body)
	n := 0
	for i := range body { // (byte index of the (read+1)th rune, without copying the body)
		if n == read {
			body = body[:i]
			break
		}
		n++
	}
	if len(body) > keep {
		body = strings.ToValidUTF8(body[:keep], "")
	}
	p := oneLine(agentFrames.Replace(body), mailNoticePreview)
	if p == "" {
		p = "(empty)"
	}
	return p
}

// text is the notice with at most most entries, within noticeMaxBytes; it returns the mail
// it listed (the caller marks only those pointed at, so a later notice lists the next
// batch and nothing is silently unreported).
func (n *mailNotice) text(most int) (string, []store.Mail) {
	if n == nil {
		return "", nil
	}
	const hiddenReserve = 220
	var b strings.Builder
	b.WriteString(n.head)
	var shown []store.Mail
	for i, line := range n.entries {
		if i >= most || b.Len()+len(line) > noticeMaxBytes-hiddenReserve {
			break
		}
		b.WriteString(line)
		shown = append(shown, n.mails[i])
	}
	if hidden := len(n.mails) - len(shown); hidden > 0 {
		fmt.Fprintf(&b, "\n- … and %d more waiting (a later notice lists them; read one by its mail id with switchboard_read_mail).", hidden)
	}
	return b.String(), shown
}

// longMailNotice is a mid-turn notice in full: its text and the mail it listed.
func (e *Engine) longMailNotice(t *store.Thread, mails []store.Mail) (string, []store.Mail) {
	return e.newMailNotice(t, mails, noticeNextTurn).text(noticeMaxEntries)
}

// MailLines counts a body's lines ("" has none).
func MailLines(s string) int { return store.MailLines(s) }

// SliceMail returns the chunk of body from offset (bytes), at most limit bytes and
// mailReadMaxLines lines (a page of short lines ends after its last whole line), never
// splitting a UTF-8 character; start and end are where it actually starts and ends.
func SliceMail(body string, offset, limit int) (chunk string, start, end int) {
	total := len(body)
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	start = offset
	for start < total && !utf8.RuneStart(body[start]) {
		start++
	}
	if limit <= 0 {
		limit = mailReadDefault
	}
	if limit > mailReadMax {
		limit = mailReadMax
	}
	end = min(start+limit, total)
	if end < total {
		for end > start && !utf8.RuneStart(body[end]) {
			end--
		}
		if end == start { // a limit smaller than the next character: take that whole character
			end = start + 1
			for end < total && !utf8.RuneStart(body[end]) {
				end++
			}
		}
	}
	// the line bound: a page holds at most mailReadMaxLines lines, the last one whole
	nl := 0
	for i := start; i < end; i++ {
		if body[i] != '\n' {
			continue
		}
		nl++
		if nl == mailReadMaxLines && i+1 < end {
			end = i + 1
			break
		}
	}
	return body[start:end], start, end
}

// mailAccessible: the chat may read mail addressed to it (whatever became of the sender), or
// mail it sent in its own project.
func (e *Engine) mailAccessible(t *store.Thread, m store.Mail) bool {
	if m.ThreadID == t.ID {
		return true
	}
	if m.FromThread != t.ID {
		return false
	}
	if m.ThreadID == "user" || m.ThreadID == "system" {
		return true
	}
	if th, err := e.st.Thread(m.ThreadID); err == nil && th.ProjectID != t.ProjectID {
		return false
	}
	return true
}

// readMailTool is switchboard_read_mail: a page of a stored message, masked (mailText). It is
// Switchboard's answer, in the chat's keyed frame; an agent's text in it is in an
// <agent-message> frame of its own (as in a prompt), with the page's header and footer
// outside it, so the text can't end its frame early or pass off a page of its own.
func (e *Engine) readMailTool(t *store.Thread, id int64, offset, limit int) (string, error) {
	if id <= 0 {
		return "", fmt.Errorf("id is required: the mail id (mail #N) from a notice or confirmation")
	}
	notFound := fmt.Errorf("no message #%d for you (a mail id from a notice or confirmation for this chat, or one you sent)", id)
	m, err := e.st.MailByID(id)
	if errors.Is(err, store.ErrNotFound) {
		return "", notFound
	}
	if err != nil {
		return "", err
	}
	if !e.mailAccessible(t, m) {
		return "", notFound
	}
	if m.Delivered == -1 { // (the user's Stop withdrew it, or Switchboard dropped it)
		return "", fmt.Errorf("message #%d was withdrawn before it was delivered (the user stopped the chat, or it no longer applies): there is nothing to act on", id)
	}
	body := e.mailText(t.ProjectID, m.Body)
	chunk, start, end := SliceMail(body, offset, limit)
	var b strings.Builder
	fmt.Fprintf(&b, "Mail #%d — %s from %s, %s ago (%d bytes, %d lines)", m.ID, mailKindLabel(m.Kind), e.agentLabel(m.FromThread), since(m.Created), len(body), MailLines(body))
	if len(m.Attachments) > 0 {
		names := make([]string, len(m.Attachments))
		for i, a := range m.Attachments {
			names[i] = fmt.Sprintf("%q", oneLine(e.mailText(t.ProjectID, a.Name), 120))
		}
		fmt.Fprintf(&b, "; attached: %s", strings.Join(names, ", "))
	}
	if start == 0 && m.RunLine != "" {
		b.WriteString("\n" + runLineNote(oneLine(e.mailText(t.ProjectID, m.RunLine), 2000)))
	}
	b.WriteString("\n\n")
	if m.Kind == store.OperatorMail {
		b.WriteString(operatorMessage(chunk, m.Grant))
	} else if agentWritten(m.Kind) {
		b.WriteString(agentMessage(e.agentLabel(m.FromThread), agentFrameKind(m.Kind), chunk))
	} else {
		b.WriteString(chunk)
	}
	if end == len(body) {
		fmt.Fprintf(&b, "\n\n[end of message #%d: %d bytes]", m.ID, len(body))
	} else {
		fmt.Fprintf(&b, "\n\n[showing bytes %d-%d of %d; call switchboard_read_mail with id=%d offset=%d for the rest]", start, end, len(body), m.ID, end)
	}
	if m.ThreadID == t.ID && m.Delivered == 0 { // (waiting for this chat: its next prompt says it was read)
		if rt := e.liveRuntime(t.ID); rt != nil {
			rt.mailRead(m.ID, start, end, len(body))
		}
	}
	return strings.TrimLeft(e.noteFrame(t.ID, b.String()), "\n"), nil
}

// promptTrimMail caps a message too big for any prompt to its first read_mail page plus a
// pointer (the full text stays in storage, read with switchboard_read_mail).
func promptTrimMail(m store.Mail) store.Mail {
	if len(m.Body) <= promptMailHardMax {
		return m
	}
	page, _, end := SliceMail(m.Body, 0, mailReadMax)
	m.Body = fmt.Sprintf("[Switchboard] This message is %d bytes — over the %d-byte prompt limit. Its first page is below; read the rest with switchboard_read_mail id=%d offset=%d.\n\n%s\n\n[showing bytes 0-%d of %d; call switchboard_read_mail with id=%d offset=%d for the rest]",
		len(m.Body), promptMailHardMax, m.ID, end, page, end, len(m.Body), m.ID, end)
	return m
}

// reportStored is report's confirmation: the report is stored and queued for its parent, not
// claimed to have been read whole (a long one is never put in a tool result).
func reportStored(parentID string, mailID int64, bodyBytes int) string {
	if bodyBytes > inlineMailMax {
		return fmt.Sprintf("Report stored as mail #%d and queued for %s. It is over %d bytes, so it is never put in a tool result: "+
			"%s gets a short notice when busy and the full text as a prompt at its next turn (it can also read it whole, paged, with switchboard_read_mail id=%d).",
			mailID, parentID, inlineMailMax, parentID, mailID)
	}
	return fmt.Sprintf("Report stored as mail #%d and queued for %s. The full text reaches it whole — with a tool result if it is busy and there's room, otherwise at its next turn (it can also read it with switchboard_read_mail id=%d).",
		mailID, parentID, mailID)
}
