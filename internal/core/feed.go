package core

import (
	"errors"
	"fmt"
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
// the chat record: an item can't claim to come from somewhere else.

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

// feedPostHour: when each chat last posted, for the hourly cap (in memory: a restart forgives
// at most an hour of posts, which the per-project cap still bounds).
var feedPostHour = struct {
	sync.Mutex
	m map[string][]time.Time
}{m: map[string][]time.Time{}}

// feedAllowed says whether this chat may post now, and records it when it may.
func feedAllowed(threadID string, at time.Time) bool {
	feedPostHour.Lock()
	defer feedPostHour.Unlock()
	cut := at.Add(-time.Hour)
	kept := feedPostHour.m[threadID][:0]
	for _, t := range feedPostHour.m[threadID] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= feedHourMax {
		feedPostHour.m[threadID] = kept
		return false
	}
	feedPostHour.m[threadID] = append(kept, at)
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

// feedPost validates one tool call and writes the item (or replaces the one its key names).
func (e *Engine) feedPost(t *store.Thread, a map[string]any) (string, error) {
	str := func(k string) string { v, _ := a[k].(string); return strings.TrimSpace(v) }
	it := &store.FeedItem{
		ProjectID: t.ProjectID,
		ThreadID:  t.ID,
		Source:    e.feedSource(t),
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
		return "", fmt.Errorf("kind must be one of digest, list, alert, reminder, note")
	}
	if it.Title == "" {
		return "", fmt.Errorf("a title is required (one line, plain text, at most %d characters)", feedTitleMax)
	}
	if utf8.RuneCountInString(it.Title) > feedTitleMax {
		return "", fmt.Errorf("the title is longer than %d characters: shorten it and put the detail in the body", feedTitleMax)
	}
	if strings.ContainsAny(it.Title, "\r\n") {
		return "", fmt.Errorf("the title is one line: put line breaks in the body")
	}
	if len(it.Body) > feedBodyMax {
		return "", fmt.Errorf("the body is over %d KB: write a short summary here and attach the full report as an artifact (artifact_create) and link it", feedBodyMax>>10)
	}
	if it.Key != "" && !feedKeyRe.MatchString(it.Key) {
		return "", fmt.Errorf("key must be at most %d characters of a-z, 0-9, '.', '_', '/' and '-': the same key replaces the earlier item", feedKeyMax)
	}
	if it.Severity == "" {
		it.Severity = "info"
	}
	if !feedSevs[it.Severity] {
		return "", fmt.Errorf("severity must be info, attention or urgent")
	}
	if it.Severity != "info" && it.Kind != "alert" {
		return "", fmt.Errorf("severity applies to alerts only: other kinds are always info")
	}
	if raw, ok := a["labels"]; ok && raw != nil {
		list, ok := raw.([]any)
		if !ok {
			return "", fmt.Errorf("labels must be a list of strings")
		}
		if len(list) > feedLabelsMax {
			return "", fmt.Errorf("at most %d labels", feedLabelsMax)
		}
		for _, v := range list {
			lab, _ := v.(string)
			lab = strings.TrimSpace(lab)
			if lab == "" {
				continue
			}
			if utf8.RuneCountInString(lab) > feedLabelLen {
				return "", fmt.Errorf("each label is at most %d characters", feedLabelLen)
			}
			it.Labels = append(it.Labels, lab)
		}
	}
	if due, ok := a["due"]; ok && due != nil && str("due") != "" {
		if it.Kind != "reminder" {
			return "", fmt.Errorf("due applies to reminders only")
		}
		ms, err := parseFeedDue(str("due"), it.TZ)
		if err != nil {
			return "", err
		}
		it.Due = ms
	}
	if it.Artifact != "" && !strings.HasPrefix(it.Artifact, "ar_") {
		return "", fmt.Errorf("artifact must be an artifact id (ar_…), or open it in the body as a link")
	}
	if it.URL != "" {
		u, err := url.Parse(it.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", fmt.Errorf("url must be an http or https address")
		}
	}
	if !feedAllowed(t.ID, time.Now()) {
		return "", fmt.Errorf("this chat has posted %d items in the last hour: put the next ones in one item (an update with the same key replaces it), or post again later", feedHourMax)
	}
	posted, err := e.st.PostFeedItem(it, feedCap)
	if errors.Is(err, store.ErrFeedFull) {
		return "", fmt.Errorf("the project's feed has %d items already: dismiss some (feed_dismiss) or wait for the sweep, then post again", feedCap)
	}
	if err != nil {
		return "", err
	}
	if !posted {
		return fmt.Sprintf("Unchanged: \"%s\" is already in the feed with that content, so nothing was written.", it.Title), nil
	}
	e.Emit(it.ProjectID, t.ID, "feed", map[string]any{"item": it}, true)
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
	yes := true
	it, err = e.st.PatchFeed(it.ID, nil, nil, &yes)
	if err != nil {
		return "", err
	}
	e.Emit(it.ProjectID, t.ID, "feed", map[string]any{"item": it}, true)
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
