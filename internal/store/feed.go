package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// ---------- the project's feed: what agents and automations posted for the user ----------

// A feed item is one short thing worth reading on the Dashboard (a digest, a list, an alert, a
// reminder, a note). A chat posts it with a host-side tool (core/feed.go), so the item is
// project-scoped by the chat that wrote it. An item posted again with the same key replaces
// the earlier one and goes unread again, which is how a daily digest doesn't stack up.

const feedSchema = `
CREATE TABLE IF NOT EXISTS feed_items(
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, thread_id TEXT NOT NULL DEFAULT '',
  source TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL, severity TEXT NOT NULL DEFAULT 'info',
  title TEXT NOT NULL, body TEXT NOT NULL DEFAULT '', labels TEXT NOT NULL DEFAULT '[]',
  item_key TEXT NOT NULL DEFAULT '', due INTEGER NOT NULL DEFAULT 0, tz TEXT NOT NULL DEFAULT '',
  artifact TEXT NOT NULL DEFAULT '', url TEXT NOT NULL DEFAULT '',
  read INTEGER NOT NULL DEFAULT 0, pinned INTEGER NOT NULL DEFAULT 0, dismissed INTEGER NOT NULL DEFAULT 0,
  rev INTEGER NOT NULL DEFAULT 1, created INTEGER NOT NULL, updated INTEGER NOT NULL,
  settled INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX IF NOT EXISTS feed_items_key ON feed_items(project_id, item_key) WHERE item_key <> '';
CREATE INDEX IF NOT EXISTS feed_items_list ON feed_items(project_id, dismissed, updated DESC, id DESC);
`

// ErrFeedFull: the project's feed is at its cap (replacing an item it already has still fits).
var ErrFeedFull = errors.New("feed full")

// ErrFeedKeyTaken: the key names an item of another kind of poster (an agent's, Operator's),
// which a post never replaces.
var ErrFeedKeyTaken = errors.New("feed key taken by another poster")

// FromOperator is a feed item's From when Operator posted it.
const FromOperator = "operator"

// FeedItem is one item of a project's feed.
type FeedItem struct {
	ID        string   `json:"id"`
	ProjectID string   `json:"project_id"`
	ThreadID  string   `json:"thread_id,omitempty"` // the chat that posted it ("" once that chat is gone)
	Source    string   `json:"source"`              // the automation's or chat's name, filled by the server
	From      string   `json:"from,omitempty"`      // who posted it: "" an agent, FromOperator Operator
	Kind      string   `json:"kind"`                // digest | list | alert | reminder | note
	Severity  string   `json:"severity"`            // info | attention | urgent (alerts only)
	Title     string   `json:"title"`               // plain text, one line
	Body      string   `json:"body"`                // markdown
	Labels    []string `json:"labels,omitempty"`
	Key       string   `json:"key,omitempty"` // the dedupe key: same key, same item
	Due       int64    `json:"due,omitempty"` // ms (reminders)
	TZ        string   `json:"tz,omitempty"`
	Artifact  string   `json:"artifact,omitempty"`
	URL       string   `json:"url,omitempty"`
	Read      bool     `json:"read"`
	Pinned    bool     `json:"pinned"`
	Dismissed bool     `json:"dismissed"`
	Rev       int      `json:"rev"` // bumped by every change, so a late event can't win
	Created   int64    `json:"created"`
	// Updated: when its content last changed (a replacement moves it up the list); reading,
	// pinning and dismissing leave it where it is.
	Updated int64 `json:"updated"`
	// Settled: when the reader last changed read, pinned or dismissed, the clock retention runs
	// on (so reading an old item gives it its own window). Never sent: the server's own.
	Settled int64 `json:"-"`
}

const feedCols = `id,project_id,thread_id,source,kind,severity,title,body,labels,item_key,due,tz,artifact,url,read,pinned,dismissed,rev,created,updated,settled,from_kind`

func scanFeed(sc interface{ Scan(...any) error }) (*FeedItem, error) {
	var f FeedItem
	var labels string
	var read, pinned, dismissed int
	if err := sc.Scan(&f.ID, &f.ProjectID, &f.ThreadID, &f.Source, &f.Kind, &f.Severity, &f.Title, &f.Body,
		&labels, &f.Key, &f.Due, &f.TZ, &f.Artifact, &f.URL, &read, &pinned, &dismissed, &f.Rev, &f.Created, &f.Updated, &f.Settled, &f.From); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(labels), &f.Labels)
	f.Read, f.Pinned, f.Dismissed = read == 1, pinned == 1, dismissed == 1
	return &f, nil
}

func feedLabels(f *FeedItem) string {
	if len(f.Labels) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(f.Labels)
	return string(b)
}

// FeedItemByID reads one item (ErrNotFound: none).
func (s *Store) FeedItemByID(id string) (*FeedItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return feedOne(s.db.QueryRow(`SELECT `+feedCols+` FROM feed_items WHERE id=?`, id))
}

// FeedItemByKey reads a project's item with this key (ErrNotFound: none).
func (s *Store) FeedItemByKey(projectID, key string) (*FeedItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return feedOne(s.db.QueryRow(`SELECT `+feedCols+` FROM feed_items WHERE project_id=? AND item_key=?`, projectID, key))
}

func feedOne(sc interface{ Scan(...any) error }) (*FeedItem, error) {
	it, err := scanFeed(sc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return it, err
}

// PostFeedItem writes an item: a new one, or the one its key names, replaced (same id, kept
// pin, unread and not dismissed again, rev bumped, moved up the list). A new item over the
// project's cap is refused with ErrFeedFull; pinned items and replacements don't count. A key
// naming another kind of poster's item (From) is refused with ErrFeedKeyTaken.
// posted is false when the key's item was unchanged (nothing written).
func (s *Store) PostFeedItem(f *FeedItem, cap int) (posted bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	t := now()
	if f.Key != "" {
		old, err := feedOne(tx.QueryRow(`SELECT `+feedCols+` FROM feed_items WHERE project_id=? AND item_key=?`, f.ProjectID, f.Key))
		if err == nil && old.From != f.From {
			return false, ErrFeedKeyTaken
		}
		if err == nil {
			if sameFeedContent(old, f) && !old.Dismissed && !old.Read { // an idempotent retry: nothing to show or tell
				*f = *old
				return false, nil
			}
			// The same content posted again after it was read or dismissed is news again (a
			// failure that recurred), and the poster owns it from now on: an automation's next
			// run may replace or dismiss what its earlier run left.
			if _, err := tx.Exec(`UPDATE feed_items SET thread_id=?,source=?,kind=?,severity=?,title=?,body=?,labels=?,due=?,tz=?,
				artifact=?,url=?,read=0,dismissed=0,rev=rev+1,updated=?,settled=? WHERE id=?`,
				f.ThreadID, f.Source, f.Kind, f.Severity, f.Title, f.Body, feedLabels(f), f.Due, f.TZ, f.Artifact, f.URL, t, t, old.ID); err != nil {
				return false, err
			}
			res := *old
			res.ThreadID = f.ThreadID
			res.Source, res.Kind, res.Severity, res.Title, res.Body, res.Labels = f.Source, f.Kind, f.Severity, f.Title, f.Body, f.Labels
			res.Due, res.TZ, res.Artifact, res.URL = f.Due, f.TZ, f.Artifact, f.URL
			res.Read, res.Dismissed, res.Rev, res.Updated, res.Settled = false, false, old.Rev+1, t, t
			*f = res
			return true, tx.Commit()
		}
		if !errors.Is(err, ErrNotFound) {
			return false, err
		}
	}
	if !f.Pinned {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM feed_items WHERE project_id=? AND pinned=0 AND dismissed=0`, f.ProjectID).Scan(&n); err == nil && n >= cap {
			return false, ErrFeedFull
		}
	}
	f.ID, f.Rev = NewID("fi_"), 1
	f.Created, f.Updated = t, t
	if f.Severity == "" {
		f.Severity = "info"
	}
	if _, err := tx.Exec(`INSERT INTO feed_items(`+feedCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		f.ID, f.ProjectID, f.ThreadID, f.Source, f.Kind, f.Severity, f.Title, f.Body, feedLabels(f), f.Key, f.Due, f.TZ,
		f.Artifact, f.URL, 0, boolInt(nil, f.Pinned), 0, f.Rev, f.Created, f.Updated, t, f.From); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// sameFeedContent: the fields a replacement would change (the pin, read state and key are the
// reader's, not the poster's).
func sameFeedContent(a, b *FeedItem) bool {
	return a.Kind == b.Kind && a.Severity == b.Severity && a.Title == b.Title && a.Body == b.Body &&
		a.Due == b.Due && a.TZ == b.TZ && a.Artifact == b.Artifact && a.URL == b.URL &&
		strings.Join(a.Labels, "\x00") == strings.Join(b.Labels, "\x00")
}

// FeedFilter narrows a feed page.
type FeedFilter struct {
	Project string   // "" every project
	Kinds   []string // none: every kind
	Unread  bool     // only items not read yet
	Before  string   // the previous page's next cursor ("" the first page)
	Limit   int
}

// ListFeed reads one page of the feed, newest content first. The cursor is opaque (`next` of
// the previous page) and pages never overlap, even when items share a millisecond.
func (s *Store) ListFeed(f FeedFilter) (items []FeedItem, next string, err error) {
	if f.Limit <= 0 {
		f.Limit = 50
	} else if f.Limit > 100 {
		f.Limit = 100
	}
	where := []string{"dismissed=0"}
	var args []any
	if f.Project != "" {
		where = append(where, "project_id=?")
		args = append(args, f.Project)
	}
	if f.Unread {
		where = append(where, "read=0")
	}
	if len(f.Kinds) > 0 {
		where = append(where, "kind IN ("+strings.TrimSuffix(strings.Repeat("?,", len(f.Kinds)), ",")+")")
		for _, k := range f.Kinds {
			args = append(args, k)
		}
	}
	if ms, rid, ok := parseFeedCursor(f.Before); ok {
		where = append(where, "(updated<? OR (updated=? AND rowid<?))")
		args = append(args, ms, ms, rid)
	}
	args = append(args, f.Limit+1)
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT rowid,`+feedCols+` FROM feed_items WHERE `+strings.Join(where, " AND ")+
		` ORDER BY updated DESC, rowid DESC LIMIT ?`, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var rowIDs []int64
	for rows.Next() {
		var rid int64
		it, err := scanFeed(prefixed{rows, &rid})
		if err != nil {
			return nil, "", err
		}
		items = append(items, *it)
		rowIDs = append(rowIDs, rid)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(items) > f.Limit {
		items = items[:f.Limit]
		rowIDs = rowIDs[:f.Limit]
		next = feedCursor(items[len(items)-1].Updated, rowIDs[len(rowIDs)-1])
	}
	return items, next, nil
}

func feedCursor(updated, rowID int64) string {
	return strconv.FormatInt(updated, 10) + "|" + strconv.FormatInt(rowID, 10)
}

// prefixed scans a row's rowid before the item's own columns (the list's tiebreak).
type prefixed struct {
	rows interface{ Scan(...any) error }
	rid  *int64
}

func (p prefixed) Scan(dest ...any) error {
	return p.rows.Scan(append([]any{p.rid}, dest...)...)
}

func parseFeedCursor(c string) (int64, int64, bool) {
	if c == "" {
		return 0, 0, false
	}
	ms, rid, ok := strings.Cut(c, "|")
	if !ok {
		return 0, 0, false // (an opaque cursor from a client that only knows milliseconds: not worth guessing)
	}
	n, err := strconv.ParseInt(ms, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	r, err := strconv.ParseInt(rid, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return n, r, true
}

// CountFeed: how many live items are unread, and how many of those are unread alerts.
func (s *Store) CountFeed(projectID string) (unread, openAlerts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := `SELECT COUNT(*), COALESCE(SUM(kind='alert'),0) FROM feed_items WHERE dismissed=0 AND read=0`
	args := []any{}
	if projectID != "" {
		q += ` AND project_id=?`
		args = append(args, projectID)
	}
	_ = s.db.QueryRow(q, args...).Scan(&unread, &openAlerts)
	return unread, openAlerts
}

// PatchFeed changes what the reader owns on one item: read, pinned and/or dismissed. It
// returns the item as it is now (ErrNotFound: no such item).
func (s *Store) PatchFeed(id string, read, pinned, dismissed *bool) (*FeedItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	it, err := feedOne(tx.QueryRow(`SELECT `+feedCols+` FROM feed_items WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	it.Rev++
	it.Settled = now() // (retention runs from here: reading or unpinning an old item gives it its own window)
	if _, err := tx.Exec(`UPDATE feed_items SET read=?,pinned=?,dismissed=?,rev=?,settled=? WHERE id=?`,
		boolInt(read, it.Read), boolInt(pinned, it.Pinned), boolInt(dismissed, it.Dismissed), it.Rev, it.Settled, id); err != nil {
		return nil, err
	}
	if read != nil {
		it.Read = *read
	}
	if pinned != nil {
		it.Pinned = *pinned
	}
	if dismissed != nil {
		it.Dismissed = *dismissed
	}
	return it, tx.Commit()
}

func boolInt(v *bool, cur bool) int {
	if v != nil {
		cur = *v
	}
	if cur {
		return 1
	}
	return 0
}

// ReadAllFeed marks every unread item read (one project, or all of them with ""), and returns
// how many changed.
func (s *Store) ReadAllFeed(projectID string) (changed int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := `UPDATE feed_items SET read=1, rev=rev+1 WHERE read=0 AND dismissed=0`
	args := []any{}
	if projectID != "" {
		q += ` AND project_id=?`
		args = append(args, projectID)
	}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// PruneFeed deletes what has aged out: read or dismissed items past readAfter, unread ones
// past unreadAfter (a pinned item is the user's bookmark and stays).
func (s *Store) PruneFeed(readAfter, unreadAfter int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM feed_items WHERE pinned=0 AND (
		((read=1 OR dismissed=1) AND MAX(updated, settled)<?) OR (read=0 AND dismissed=0 AND MAX(updated, settled)<?))`, readAfter, unreadAfter)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
