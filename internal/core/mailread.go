package core

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Long mail never rides a tool result: OpenCode truncates generic tool results at 51,200 B /
// 2,000 lines, cutting mid-word and after Switchboard's own hooks. Mail over this bound stays
// pending for the next turn's prompt (no body cap) and a tool result carries only a notice
// with its mail id; read_mail serves the whole text, paged, from storage.
const (
	inlineMailMax     = 16 * 1024 // one message's body
	inlineMailTotal   = 17 * 1024 // all inline mail's cost (body + run line + frame) in one handover result
	inlineMailLines   = 600       // all inline bodies' lines in one handover result
	noticeMaxBytes    = 4 * 1024  // the long-mail notice itself (entries + "… and N more")
	noticeMaxEntries  = 20
	mailReadDefault   = 24_000
	mailReadMax       = 32_000
	mailNoticePreview = 240
)

func deferredMail(m store.Mail) bool { return len(m.Body) > inlineMailMax }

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

// longMailNotice is what a tool result says of mail too long to show there: how many are
// queued, that the full text comes at the next turn, and as many entries as fit noticeMaxBytes
// (at most noticeMaxEntries) with each one's stable mail id, sender, size and opening words.
// It returns the notice and the entries it actually listed: the caller marks only those
// notified, so a later notice lists the next batch and nothing is silently unreported.
func (e *Engine) longMailNotice(mails []store.Mail) (string, []store.Mail) {
	if len(mails) == 0 {
		return "", nil
	}
	one := len(mails) == 1
	noun := "messages"
	if one {
		noun = "message"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Switchboard] %d %s queued — the full text arrives as a prompt at your next turn; "+
		"to act on it now, read it whole in pages with switchboard_read_mail.", len(mails), noun)
	labels := map[string]string{}
	label := func(id string) string {
		if l, ok := labels[id]; ok {
			return l
		}
		l := e.agentLabel(id)
		labels[id] = l
		return l
	}
	const hiddenReserve = 220
	budget := noticeMaxBytes - hiddenReserve
	var shown []store.Mail
	for _, m := range mails {
		if len(shown) >= noticeMaxEntries {
			break
		}
		body := m.Body
		if body == "" && m.ID > 0 {
			if got, err := e.st.MailBody(m.ID); err == nil {
				body = got
			}
		}
		preview := oneLine(agentFrames.Replace(body), mailNoticePreview)
		if preview == "" {
			preview = "(empty)"
		}
		line := fmt.Sprintf("\n- mail #%d from %s (%s, %d bytes, %d lines): %q", m.ID, label(m.FromThread), mailKindLabel(m.Kind), len(body), MailLines(body), preview)
		if len(m.Attachments) > 0 {
			line += fmt.Sprintf(" (with %d attached file(s))", len(m.Attachments))
		}
		if b.Len()+len(line) > budget {
			break
		}
		b.WriteString(line)
		shown = append(shown, m)
	}
	if hidden := len(mails) - len(shown); hidden > 0 {
		fmt.Fprintf(&b, "\n- … and %d more queued (full text at your next turn; read one by its mail id with switchboard_read_mail, or list them with swbctl mail).", hidden)
	}
	return b.String(), shown
}

// MailLines counts a body's lines ("" has none).
func MailLines(s string) int { return store.MailLines(s) }

// SliceMail returns the chunk of body from offset (bytes), at most limit bytes, never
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
	end = start + limit
	if end >= total {
		return body[start:], start, total
	}
	for end > start && !utf8.RuneStart(body[end]) {
		end--
	}
	if end == start { // a limit smaller than the next character: take that whole character
		end = start + 1
		for end < total && !utf8.RuneStart(body[end]) {
			end++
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

func (e *Engine) readMailTool(t *store.Thread, id int64, offset, limit int) (string, error) {
	if id <= 0 {
		return "", fmt.Errorf("id is required: the mail id (mail #N) from a notice or confirmation")
	}
	m, err := e.st.MailByID(id)
	if errors.Is(err, store.ErrNotFound) {
		return "", fmt.Errorf("no message #%d for you (a mail id from a notice or confirmation for this chat, or one you sent)", id)
	}
	if err != nil {
		return "", err
	}
	if !e.mailAccessible(t, m) {
		return "", fmt.Errorf("no message #%d for you (a mail id from a notice or confirmation for this chat, or one you sent)", id)
	}
	chunk, start, end := SliceMail(m.Body, offset, limit)
	var b strings.Builder
	fmt.Fprintf(&b, "Mail #%d — %s from %s, %s ago (%d bytes, %d lines)", m.ID, mailKindLabel(m.Kind), e.agentLabel(m.FromThread), since(m.Created), len(m.Body), MailLines(m.Body))
	if len(m.Attachments) > 0 {
		names := make([]string, len(m.Attachments))
		for i, a := range m.Attachments {
			names[i] = a.Name
		}
		fmt.Fprintf(&b, "; attached: %s", strings.Join(names, ", "))
	}
	if start == 0 && m.RunLine != "" {
		fmt.Fprintf(&b, "\nSwitchboard's run line: %s", m.RunLine)
	}
	b.WriteString("\n\n")
	b.WriteString(chunk)
	if end == len(m.Body) {
		fmt.Fprintf(&b, "\n\n[end of message #%d: %d bytes]", m.ID, len(m.Body))
	} else {
		fmt.Fprintf(&b, "\n\n[showing bytes %d-%d of %d; call switchboard_read_mail with id=%d offset=%d for the rest]", start, end, len(m.Body), m.ID, end)
	}
	return b.String(), nil
}

// reportStored is report's confirmation: the report is stored and queued for its parent, not
// claimed to have been read whole (a long one is never put in a tool result).
func reportStored(parentID string, mailID int64, bodyBytes int) string {
	if bodyBytes > inlineMailMax {
		return fmt.Sprintf("Report stored as mail #%d and queued for %s. It is over %d bytes, so it is never put in a tool result: "+
			"%s gets a short notice when busy and the full text as a prompt at its next turn (it can also read it whole, paged, with switchboard_read_mail id=%d).",
			mailID, parentID, inlineMailMax, parentID, mailID)
	}
	return fmt.Sprintf("Report stored as mail #%d and queued for %s. The full text reaches it whole — after its current step if it is busy, otherwise at its next turn (it can also read it with switchboard_read_mail id=%d).",
		mailID, parentID, mailID)
}
