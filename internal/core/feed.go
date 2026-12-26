package core

import (
	"cmp"
	"errors"
	"fmt"
	"html"
	"log"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- the project's feed: a chat posts what the user should read ----------

// An item is short by design: five kinds, a plain-text title, a bounded markdown body, a link
// to the full report when there is one. It's posted from a chat's own tool call (the server
// runs the tool, so no credential enters a container), and its project and source come from
// the chat record: an item can't claim to come from somewhere else. Operator posts too
// (OperatorFeedPost), as "Operator", with no link of any kind and keys of its own.

const (
	feedTitleMax  = 120
	feedBodyMax   = 8 << 10
	feedLabelsMax = 6
	feedLabelLen  = 24
	feedKeyMax    = 64
	feedCap       = 200 // live, unpinned items per project (pinned ones are exempt)
	feedHourMax   = 30  // posts a chat may make in an hour
	feedReadDays  = 30  // a read or dismissed item is kept this long
	feedOpenDays  = 90  // an unread one this long (never silently thrown away sooner)
)

var (
	feedKinds = map[string]bool{"digest": true, "list": true, "alert": true, "reminder": true, "note": true}
	feedSevs  = map[string]bool{"info": true, "attention": true, "urgent": true}
	feedKeyRe = regexp.MustCompile(`^[a-z0-9._/-]{1,64}$`)
	feedDueRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}$`)
)

// feedPostHour: when each poster (a chat, an Operator conversation: feedPoster.capKey) last
// posted, for the hourly cap (in memory: a restart forgives at most an hour of posts, which the
// per-project cap still bounds).
var feedPostHour = struct {
	sync.Mutex
	m map[string][]time.Time
}{m: map[string][]time.Time{}}

// feedAllowed says whether this poster may post now, and records it when it may.
func feedAllowed(poster string, at time.Time) bool {
	feedPostHour.Lock()
	defer feedPostHour.Unlock()
	cut := at.Add(-time.Hour)
	kept := feedPostHour.m[poster][:0]
	for _, t := range feedPostHour.m[poster] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= feedHourMax {
		feedPostHour.m[poster] = kept
		return false
	}
	feedPostHour.m[poster] = append(kept, at)
	return true
}

// feedSource names where an item came from: its automation, or the chat that posted it.
func (e *Engine) feedSource(t *store.Thread) string {
	if t.Automation != "" {
		if a, err := e.st.Automation(t.Automation); err == nil && a.Name != "" {
			return a.Name
		}
	}
	if s := strings.TrimSpace(t.Title); s != "" {
		return s
	}
	if t.Kind == "orchestrator" {
		return "Coordinator"
	}
	if t.Role != "" {
		return strings.ToUpper(t.Role[:1]) + t.Role[1:]
	}
	return "Chat"
}

// feedPoster is who posts to a project's feed: a chat, from its tool call, or Operator. The
// project, source and kind of poster come from the server, never from what is posted.
type feedPoster struct {
	projectID string
	threadID  string // the chat ("" for Operator)
	source    string // what the Dashboard names it
	from      string // "" a chat; store.FromOperator
	capKey    string // whose posts the hourly cap counts (a chat, an Operator conversation)
	who       string // how a refusal names it ("this chat")
}

// chatPoster: a chat posting to its project's feed.
func (e *Engine) chatPoster(t *store.Thread) feedPoster {
	return feedPoster{projectID: t.ProjectID, threadID: t.ID, source: e.feedSource(t), capKey: t.ID, who: "this chat"}
}

// operatorKeys: the keys of Operator's items. Operator's keys are put in it, agents' may not
// be, so neither can ever replace the other's items.
const operatorKeys = "operator/"

// feedItem reads and checks one post's arguments; Operator's are held to more (feedLinkIn).
func (p feedPoster) feedItem(a map[string]any) (*store.FeedItem, error) {
	str := func(k string) string { v, _ := a[k].(string); return strings.TrimSpace(v) }
	it := &store.FeedItem{
		ProjectID: p.projectID,
		ThreadID:  p.threadID,
		Source:    p.source,
		From:      p.from,
		Kind:      strings.ToLower(str("kind")),
		Severity:  strings.ToLower(str("severity")),
		Title:     str("title"),
		Body:      strings.TrimSpace(str("body")),
		Key:       str("key"),
		TZ:        str("tz"),
		Artifact:  str("artifact"),
		URL:       str("url"),
	}
	if !feedKinds[it.Kind] {
		return nil, fmt.Errorf("kind must be one of digest, list, alert, reminder, note")
	}
	if it.Title == "" {
		return nil, fmt.Errorf("a title is required (one line, plain text, at most %d characters)", feedTitleMax)
	}
	if utf8.RuneCountInString(it.Title) > feedTitleMax {
		return nil, fmt.Errorf("the title is longer than %d characters: shorten it and put the detail in the body", feedTitleMax)
	}
	if strings.ContainsAny(it.Title, "\r\n") {
		return nil, fmt.Errorf("the title is one line: put line breaks in the body")
	}
	if len(it.Body) > feedBodyMax {
		return nil, fmt.Errorf("the body is over %d KB: write a short summary here and attach the full report as an artifact (artifact_create) and link it", feedBodyMax>>10)
	}
	keyMax := feedKeyMax
	if p.from == store.FromOperator {
		it.Key = strings.TrimPrefix(it.Key, operatorKeys)
		keyMax -= len(operatorKeys)
	}
	if it.Key != "" && (!feedKeyRe.MatchString(it.Key) || len(it.Key) > keyMax) {
		return nil, fmt.Errorf("key must be at most %d characters of a-z, 0-9, '.', '_', '/' and '-': the same key replaces the earlier item", keyMax)
	}
	switch {
	case p.from == store.FromOperator && it.Key != "":
		it.Key = operatorKeys + it.Key
	case strings.HasPrefix(it.Key, operatorKeys):
		return nil, fmt.Errorf("keys starting %q are Operator's: use another key", operatorKeys)
	}
	if it.Severity == "" {
		it.Severity = "info"
	}
	if !feedSevs[it.Severity] {
		return nil, fmt.Errorf("severity must be info, attention or urgent")
	}
	if it.Severity != "info" && it.Kind != "alert" {
		return nil, fmt.Errorf("severity applies to alerts only: other kinds are always info")
	}
	if raw, ok := a["labels"]; ok && raw != nil {
		list, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("labels must be a list of strings")
		}
		if len(list) > feedLabelsMax {
			return nil, fmt.Errorf("at most %d labels", feedLabelsMax)
		}
		for _, v := range list {
			lab, _ := v.(string)
			lab = strings.TrimSpace(lab)
			if lab == "" {
				continue
			}
			if utf8.RuneCountInString(lab) > feedLabelLen {
				return nil, fmt.Errorf("each label is at most %d characters", feedLabelLen)
			}
			it.Labels = append(it.Labels, lab)
		}
	}
	if due, ok := a["due"]; ok && due != nil && str("due") != "" {
		if it.Kind != "reminder" {
			return nil, fmt.Errorf("due applies to reminders only")
		}
		ms, err := parseFeedDue(str("due"), it.TZ)
		if err != nil {
			return nil, err
		}
		it.Due = ms
	}
	if p.from == store.FromOperator {
		if it.Artifact != "" || it.URL != "" {
			return nil, fmt.Errorf("Operator's feed items carry no url or artifact: they stay inside the app")
		}
		texts := map[string][]string{"title": {it.Title}, "body": {it.Body}, "labels": it.Labels}
		for _, name := range []string{"title", "body", "labels"} {
			for _, text := range texts[name] {
				if h := hiddenIn(text); h != "" || !utf8.ValidString(text) {
					return nil, fmt.Errorf("the %s holds a control or invisible character (%s): Operator's feed items are plain visible text", name, cmp.Or(h, "not UTF-8"))
				}
				if link := feedLinkIn(text); link != "" {
					return nil, fmt.Errorf("the %s holds %q, which could show as a link: Operator's feed items hold no URL, link, image, HTML tag, email address or domain name (write a file name like README.md without its dot)", name, link)
				}
			}
		}
	}
	if it.Artifact != "" && !strings.HasPrefix(it.Artifact, "ar_") {
		return nil, fmt.Errorf("artifact must be an artifact id (ar_…), or open it in the body as a link")
	}
	if it.URL != "" {
		u, err := url.Parse(it.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("url must be an http or https address")
		}
	}
	return it, nil
}

// postFeed writes a checked item for its poster, within the hourly and per-project caps, and
// tells every open Dashboard. posted is false when the key's item had that content already.
func (e *Engine) postFeed(p feedPoster, it *store.FeedItem) (posted bool, err error) {
	if !feedAllowed(p.capKey, time.Now()) {
		return false, fmt.Errorf("%s has posted %d items in the last hour: put the next ones in one item (an update with the same key replaces it), or post again later", p.who, feedHourMax)
	}
	posted, err = e.st.PostFeedItem(it, feedCap)
	switch {
	case errors.Is(err, store.ErrFeedFull):
		return false, fmt.Errorf("the project's feed has %d items already: dismiss some (feed_dismiss) or wait for the sweep, then post again", feedCap)
	case errors.Is(err, store.ErrFeedKeyTaken):
		return false, fmt.Errorf("the key %q names an item someone else posted: use another key", it.Key)
	case err != nil:
		return false, err
	}
	if posted {
		e.Emit(it.ProjectID, p.threadID, "feed", map[string]any{"item": it}, true)
	}
	return posted, nil
}

// feedPost validates one tool call and writes the item (or replaces the one its key names).
func (e *Engine) feedPost(t *store.Thread, a map[string]any) (string, error) {
	p := e.chatPoster(t)
	it, err := p.feedItem(a)
	if err != nil {
		return "", err
	}
	posted, err := e.postFeed(p, it)
	if err != nil {
		return "", err
	}
	if !posted {
		return fmt.Sprintf("Unchanged: \"%s\" is already in the feed with that content, so nothing was written.", it.Title), nil
	}
	kind := it.Kind
	if it.Severity != "info" {
		kind += ", " + it.Severity
	}
	out := fmt.Sprintf("Posted %s \"%s\" (%s) to %s's feed: it's on the Dashboard now.", it.ID, it.Title, kind, e.projectLabel(it.ProjectID))
	if it.Key != "" {
		out += fmt.Sprintf(" Posting with the key %q again replaces it and marks it unread.", it.Key)
	}
	return out, nil
}

// OperatorFeedPost posts an item to a project's feed for an Operator conversation, with the
// arguments of an agent's feed_post and stricter rules: no url or artifact, no link of any kind
// in its text (feedLinkIn), its key in Operator's own (operatorKeys), its source "Operator",
// and the hourly cap counted per conversation. Its title, body and labels are masked (the
// project's secrets, the server's credentials) and scrubbed. It returns the item as it is in the feed.
func (e *Engine) OperatorFeedPost(projectID, conversationID string, args map[string]any) (*store.FeedItem, error) {
	if conversationID == "" {
		return nil, fmt.Errorf("a post needs its conversation")
	}
	if _, err := e.st.Project(projectID); err != nil {
		return nil, err
	}
	p := feedPoster{projectID: projectID, source: "Operator", from: store.FromOperator, capKey: "operator:" + conversationID, who: "this conversation"}
	it, err := p.feedItem(args)
	if err != nil {
		return nil, err
	}
	mask := e.ServerMask(projectID)
	it.Title, it.Body = ScrubSecrets(mask(it.Title)), ScrubSecrets(mask(it.Body))
	for i, l := range it.Labels {
		it.Labels[i] = ScrubSecrets(mask(l))
	}
	if _, err := e.postFeed(p, it); err != nil {
		return nil, err
	}
	return it, nil
}

// OperatorFeedDismiss dismisses one of Operator's items in a project's feed, by its id (fi_…)
// or the key it was posted with; it returns the item as it is now. Agents' items aren't
// Operator's to dismiss.
func (e *Engine) OperatorFeedDismiss(projectID, idOrKey string) (*store.FeedItem, error) {
	idOrKey = strings.TrimSpace(idOrKey)
	if idOrKey == "" {
		return nil, fmt.Errorf("give the item's id (fi_…) or the key it was posted with")
	}
	it, err := e.st.FeedItemByID(idOrKey)
	if err != nil { // (not an id: a key, which may look like one)
		it, err = e.st.FeedItemByKey(projectID, operatorKeys+strings.TrimPrefix(idOrKey, operatorKeys))
	}
	if err != nil || it.ProjectID != projectID {
		return nil, fmt.Errorf("no such item in this project's feed")
	}
	if it.From != store.FromOperator {
		return nil, fmt.Errorf("Operator didn't post %s: it dismisses only its own items", it.ID)
	}
	return e.dismissFeedItem(it, "")
}

// dismissFeedItem dismisses an item its poster may dismiss, and tells every open Dashboard.
func (e *Engine) dismissFeedItem(it *store.FeedItem, threadID string) (*store.FeedItem, error) {
	yes := true
	it, err := e.st.PatchFeed(it.ID, nil, nil, &yes)
	if err != nil {
		return nil, err
	}
	e.Emit(it.ProjectID, threadID, "feed", map[string]any{"item": it}, true)
	return it, nil
}

// feedLinks: what a renderer could show as a link, in any app: a URL, a markdown link, image or
// reference, an autolink or HTML tag, an email address, a domain name (a dot, then a label of
// two letters or more: example.com, foo.io/bar, README.md) or an IPv4 address. The feed's
// renderer makes links clickable, older apps' too, so Operator's text is refused at the server.
var feedLinks = []*lazyRE{
	lazyRegexp(`(?i)\b[a-z][a-z0-9+.\-]*://\S*`),
	lazyRegexp(`(?i)\b(?:mailto|javascript|data|file|tel|sms|vbscript):\S+`),
	lazyRegexp(`(?i)\bwww\.\S*`),
	lazyRegexp(`!?\[[^\]]*\]\s*[(\[]`),
	lazyRegexp(`\]\s*[(\[]\S*`),                        // (a link whose text holds brackets of its own)
	lazyRegexp(`(?m)^[\s>*+\-\d.)]*\[[^\]]+\]:\s*\S+`), // (a reference's definition, in a quote or a list too)
	lazyRegexp(`(?m)^[\s>*+\-\d.)]*\[.*\]:\s*\S+`),     // (one whose label holds brackets)
	lazyRegexp(`<[A-Za-z!/?][^<>]*>|<[^<>\s]+[:@.][^<>\s]*>`),
	lazyRegexp(`[\p{L}\p{N}_%+\-]+(?:\.[\p{L}\p{N}_%+\-]+)*@[\p{L}\p{N}\-]+(?:\.[\p{L}\p{N}\-]+)+`),
	lazyRegexp(`[\p{L}\p{N}][\p{L}\p{N}_\-]*(?:\.[\p{L}\p{N}_\-]+)*\.\p{L}[\p{L}\p{N}\-]*\p{L}`),
	lazyRegexp(`\b\d{1,3}(?:\.\d{1,3}){3}\b`),
}

// feedLinkIn returns the first thing in s that could show as a link, or "". It reads s as it
// is written and as a renderer shows it (feedRendered): `evil\.com`, `evil&#46;com` and
// `evil.**com**` are all shown, and then linked, as evil.com.
func feedLinkIn(s string) string {
	texts := []string{s}
	if r := feedRendered(s); r != s {
		texts = append(texts, r)
	}
	for _, text := range texts {
		for _, re := range feedLinks {
			if m := re.FindString(text); m != "" {
				return m
			}
		}
	}
	return ""
}

// feedRendered is roughly the text a markdown renderer shows for s, for feedLinkIn: character
// references decoded, backslash escapes and the marks of emphasis and code taken out, and the
// characters a host name reads as a dot or an ASCII character (the full stops and full-width
// forms of East Asian text) as those. It leans to joining text: what it joins into a link's
// shape is refused, which costs a rewording.
func feedRendered(s string) string {
	s = html.UnescapeString(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\\' || r == '*' || r == '_' || r == '`' || r == '~':
		case r == '。' || r == '｡' || r == '．' || r == '․' || r == '﹒':
			b.WriteByte('.')
		case r >= 0xFF01 && r <= 0xFF5E: // (full-width ASCII)
			b.WriteRune(r - 0xFEE0)
		case hiddenRune(r) && r != '\n' && r != '\t': // (a soft hyphen or joiner a reference decoded to)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// parseFeedDue reads "YYYY-MM-DD HH:MM" in the item's zone (the server's when none is given).
func parseFeedDue(due, tz string) (int64, error) {
	loc := time.Local
	if tz != "" {
		l, err := time.LoadLocation(tz)
		if err != nil {
			return 0, fmt.Errorf("tz %q isn't a time zone name (e.g. Europe/Berlin)", tz)
		}
		loc = l
	}
	if !feedDueRe.MatchString(due) {
		return 0, fmt.Errorf("due must be \"YYYY-MM-DD HH:MM\", e.g. 2026-12-14 17:00")
	}
	t, err := time.ParseInLocation("2006-01-02 15:04", due, loc)
	if err != nil {
		return 0, fmt.Errorf("due must be \"YYYY-MM-DD HH:MM\", e.g. 2026-12-14 17:00")
	}
	return t.UnixMilli(), nil
}

func (e *Engine) projectLabel(projectID string) string {
	if p, err := e.st.Project(projectID); err == nil && p.Name != "" {
		return p.Name
	}
	return "the project"
}

// feedDismiss removes one of the chat's own items (by id, or by the key it posted it with).
func (e *Engine) feedDismiss(t *store.Thread, a map[string]any) (string, error) {
	str := func(k string) string { v, _ := a[k].(string); return strings.TrimSpace(v) }
	var it *store.FeedItem
	var err error
	switch {
	case str("id") != "":
		it, err = e.st.FeedItemByID(str("id"))
	case str("key") != "":
		it, err = e.st.FeedItemByKey(t.ProjectID, str("key"))
	default:
		return "", fmt.Errorf("give the item's id (fi_…) or the key it was posted with")
	}
	if err != nil {
		return "", fmt.Errorf("no such item in this project's feed")
	}
	if it.ProjectID != t.ProjectID || !e.feedOwns(t, it) {
		return "", fmt.Errorf("this chat didn't post %s: a chat may dismiss only the items it published", it.ID)
	}
	if it, err = e.dismissFeedItem(it, t.ID); err != nil {
		return "", err
	}
	return fmt.Sprintf("Dismissed \"%s\" from the feed.", it.Title), nil
}

// feedOwns: a chat may dismiss what it posted, or what another run of the same automation
// posted (each run is a thread of its own: the next one clears up the last one's).
func (e *Engine) feedOwns(t *store.Thread, it *store.FeedItem) bool {
	if it.ThreadID == t.ID {
		return true
	}
	if t.Automation == "" || it.ThreadID == "" {
		return false
	}
	other, err := e.st.Thread(it.ThreadID)
	return err == nil && other.Automation == t.Automation
}

// FeedChanged tells every open Dashboard about a change a client made (read, pinned,
// dismissed, read-all): ephemeral, patched by id (api/feed.go).
func (e *Engine) FeedChanged(projectID, typ string, payload any) {
	if projectID == "" { // every project's
		ps, err := e.st.Projects()
		if err != nil {
			log.Printf("feed: telling the projects: %v", err)
		}
		for i := range ps {
			e.workChanged(ps[i].ID, typ)
		}
	}
	e.Emit(projectID, "", typ, payload, true)
}

// sweepFeed prunes what has aged out of every project's feed. Constants only in v1 (a
// Settings → Feed control is a follow-up).
func (e *Engine) sweepFeed() {
	now := time.Now()
	n, err := e.st.PruneFeed(now.AddDate(0, 0, -feedReadDays).UnixMilli(), now.AddDate(0, 0, -feedOpenDays).UnixMilli())
	if err != nil {
		log.Printf("feed: pruning: %v", err)
		return
	}
	if n > 0 {
		log.Printf("feed: pruned %d items older than %d/%d days", n, feedReadDays, feedOpenDays)
	}
}
