package store

import (
	"errors"
	"testing"
)

// An item posted again with its key replaces the earlier one: same id, unread again, moved
// up the list, its pin kept; identical content writes nothing.
func TestPostFeedItemReplacesByKey(t *testing.T) {
	s := openTest(t)
	first := &FeedItem{ProjectID: "p1", ThreadID: "t1", Source: "Digest", Kind: "digest", Title: "Digest 12 Dec", Body: "a", Key: "digest/p1"}
	if posted, err := s.PostFeedItem(first, 200); err != nil || !posted {
		t.Fatalf("first post: %v %v", posted, err)
	}
	yes := true
	if _, err := s.PatchFeed(first.ID, nil, &yes, nil); err != nil { // pinned (still unread)
		t.Fatal(err)
	}
	same := *first
	if posted, err := s.PostFeedItem(&same, 200); err != nil || posted {
		t.Fatalf("same content on a live unread item: posted=%v err=%v, want no write", posted, err)
	}
	next := *first
	next.Title, next.Body = "Digest 13 Dec", "b"
	if posted, err := s.PostFeedItem(&next, 200); err != nil || !posted {
		t.Fatalf("replacement: %v %v", posted, err)
	}
	got, err := s.FeedItemByID(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Digest 13 Dec" || got.Read || !got.Pinned || got.Rev != first.Rev+2 {
		t.Errorf("replaced item = %+v, want new title, unread, still pinned, rev %d", got, first.Rev+2)
	}
	if read, _ := s.PatchFeed(first.ID, &yes, nil, nil); read == nil { // read: the same content now revives it
		t.Fatal("read")
	}
	if posted, err := s.PostFeedItem(&next, 200); err != nil || !posted {
		t.Fatalf("the same content after reading: posted=%v err=%v, want it back unread", posted, err)
	}
	if n, _ := s.CountFeed("p1"); n != 1 {
		t.Errorf("unread after replacement = %d, want 1", n)
	}
}

// A project's feed is capped at live unpinned items; pinned ones are exempt.
func TestFeedCap(t *testing.T) {
	s := openTest(t)
	for i := 0; i < 3; i++ {
		if _, err := s.PostFeedItem(&FeedItem{ProjectID: "p1", Kind: "note", Title: "n"}, 3); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.PostFeedItem(&FeedItem{ProjectID: "p1", Kind: "note", Title: "over"}, 3); !errors.Is(err, ErrFeedFull) {
		t.Fatalf("over the cap: %v, want ErrFeedFull", err)
	}
	if _, err := s.PostFeedItem(&FeedItem{ProjectID: "p1", Kind: "note", Title: "pinned", Pinned: true}, 3); err != nil {
		t.Fatalf("a pinned item over the cap: %v", err)
	}
}

// One page follows the next cursor exactly: items sharing a millisecond don't repeat.
func TestListFeedPages(t *testing.T) {
	s := openTest(t)
	for i := 0; i < 7; i++ {
		it := &FeedItem{ProjectID: "p1", Kind: "note", Title: "n"}
		if _, err := s.PostFeedItem(it, 200); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`UPDATE feed_items SET updated=1000`); err != nil { // all at once
		t.Fatal(err)
	}
	seen := map[string]bool{}
	before := ""
	for page := 0; page < 5; page++ {
		items, next, err := s.ListFeed(FeedFilter{Project: "p1", Before: before, Limit: 3})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if seen[it.ID] {
				t.Fatalf("item %s listed twice", it.ID)
			}
			seen[it.ID] = true
		}
		if next == "" {
			break
		}
		before = next
	}
	if len(seen) != 7 {
		t.Errorf("paged over %d items, want 7", len(seen))
	}
}

// Pruning keeps a pinned item and an unread one inside its own window.
func TestPruneFeed(t *testing.T) {
	s := openTest(t)
	old := int64(1000)
	mk := func(title string) *FeedItem {
		it := &FeedItem{ProjectID: "p1", Kind: "note", Title: title}
		if _, err := s.PostFeedItem(it, 200); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE feed_items SET updated=?, settled=? WHERE id=?`, old, old, it.ID); err != nil {
			t.Fatal(err)
		}
		return it
	}
	read := mk("read long ago")
	yes := true
	if _, err := s.PatchFeed(read.ID, &yes, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE feed_items SET settled=? WHERE id=?`, old, read.ID); err != nil { // (read long ago too)
		t.Fatal(err)
	}
	pinned := mk("pinned long ago")
	if _, err := s.PatchFeed(pinned.ID, &yes, &yes, nil); err != nil {
		t.Fatal(err)
	}
	unread := mk("unread, not that old")
	if _, err := s.db.Exec(`UPDATE feed_items SET updated=?, settled=? WHERE id=?`, 5000, 5000, unread.ID); err != nil {
		t.Fatal(err)
	}
	n, err := s.PruneFeed(2000, 4000)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d (%v), want only the old read item", n, err)
	}
	for _, id := range []string{pinned.ID, unread.ID} {
		if _, err := s.FeedItemByID(id); err != nil {
			t.Errorf("%s was pruned: %v", id, err)
		}
	}
	if _, err := s.FeedItemByID(read.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("the old read item stays: %v", err)
	}
}

// A replacement belongs to its latest poster (an automation's next run may clear up the last
// run's item), and the same content after it was read or dismissed is news again.
func TestFeedReplaceTakesOwnershipAndRevives(t *testing.T) {
	s := openTest(t)
	first := &FeedItem{ProjectID: "p1", ThreadID: "run1", Source: "Deploy watch", Kind: "alert", Title: "deploy/staging",
		Body: "failed", Key: "deploy/staging"}
	if posted, err := s.PostFeedItem(first, 200); err != nil || !posted {
		t.Fatalf("post: %v %v", posted, err)
	}
	yes := true
	if _, err := s.PatchFeed(first.ID, &yes, nil, &yes); err != nil { // read and dismissed
		t.Fatal(err)
	}
	again := &FeedItem{ProjectID: "p1", ThreadID: "run2", Source: "Deploy watch", Kind: "alert", Title: "deploy/staging",
		Body: "failed", Key: "deploy/staging"}
	if posted, err := s.PostFeedItem(again, 200); err != nil || !posted {
		t.Fatalf("the same alert after it was dismissed: posted=%v err=%v, want it back", posted, err)
	}
	got, err := s.FeedItemByID(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ThreadID != "run2" || got.Read || got.Dismissed || got.Rev != first.Rev+2 {
		t.Errorf("revived item = %+v, want run2's, unread, rev %d", got, first.Rev+2)
	}
	// live and unread with the same content: nothing to write
	if posted, err := s.PostFeedItem(again, 200); err != nil || posted {
		t.Fatalf("a retry of a live unread item: posted=%v err=%v", posted, err)
	}
}

// Retention runs from the reader's clock too: reading or unpinning an old item gives it its
// own window rather than deleting it at the next sweep.
func TestPruneFeedUsesTheReadersClock(t *testing.T) {
	s := openTest(t)
	old := int64(1000)
	mk := func(title string) *FeedItem {
		it := &FeedItem{ProjectID: "p1", Kind: "note", Title: title}
		if _, err := s.PostFeedItem(it, 200); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE feed_items SET updated=?, settled=? WHERE id=?`, old, old, it.ID); err != nil {
			t.Fatal(err)
		}
		return it
	}
	readNow := mk("read just now, old content")
	yes := true
	if _, err := s.PatchFeed(readNow.ID, &yes, nil, nil); err != nil { // (settled = now)
		t.Fatal(err)
	}
	unpinned := mk("unpinned just now")
	if _, err := s.PatchFeed(unpinned.ID, nil, &yes, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PatchFeed(unpinned.ID, nil, &yes, nil); err != nil { // unpin
		t.Fatal(err)
	}
	stale := mk("read long ago")
	if _, err := s.PatchFeed(stale.ID, &yes, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE feed_items SET settled=? WHERE id=?`, old, stale.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneFeed(now()-3600_000, old+1); err != nil || n != 1 {
		t.Fatalf("pruned %d (%v), want only the item read long ago", n, err)
	}
	for _, id := range []string{readNow.ID, unpinned.ID} {
		if _, err := s.FeedItemByID(id); err != nil {
			t.Errorf("%s was pruned after the reader touched it: %v", id, err)
		}
	}
}

// A page's limit over 100 is 100 (the reference says so), not the default.
func TestListFeedLimit(t *testing.T) {
	s := openTest(t)
	for i := 0; i < 3; i++ {
		if _, err := s.PostFeedItem(&FeedItem{ProjectID: "p1", Kind: "note", Title: "n"}, 200); err != nil {
			t.Fatal(err)
		}
	}
	items, _, err := s.ListFeed(FeedFilter{Project: "p1", Limit: 500})
	if err != nil || len(items) != 3 {
		t.Fatalf("limit 500: %d items (%v)", len(items), err)
	}
}

// Who posted an item (From) is kept, and a key never moves an item from one kind of poster to
// another: Operator's post can't replace an agent's item, nor an agent's Operator's.
func TestPostFeedItemKeepsItsPoster(t *testing.T) {
	s := openTest(t)
	op := &FeedItem{ProjectID: "p1", Source: "Operator", From: FromOperator, Kind: "note", Title: "Disk", Key: "operator/disk"}
	if posted, err := s.PostFeedItem(op, 200); err != nil || !posted {
		t.Fatalf("Operator's post: %v %v", posted, err)
	}
	if got, err := s.FeedItemByID(op.ID); err != nil || got.From != FromOperator {
		t.Fatalf("read back: %+v %v", got, err)
	}
	agents := &FeedItem{ProjectID: "p1", ThreadID: "t1", Source: "Digest", Kind: "note", Title: "Disk", Key: "operator/disk"}
	if _, err := s.PostFeedItem(agents, 200); !errors.Is(err, ErrFeedKeyTaken) {
		t.Errorf("an agent's post over Operator's item: %v", err)
	}
	mine := &FeedItem{ProjectID: "p1", ThreadID: "t1", Source: "Digest", Kind: "note", Title: "Mine", Key: "digest"}
	if _, err := s.PostFeedItem(mine, 200); err != nil {
		t.Fatal(err)
	}
	over := &FeedItem{ProjectID: "p1", Source: "Operator", From: FromOperator, Kind: "note", Title: "Over", Key: "digest"}
	if _, err := s.PostFeedItem(over, 200); !errors.Is(err, ErrFeedKeyTaken) {
		t.Errorf("Operator's post over an agent's item: %v", err)
	}
	again := &FeedItem{ProjectID: "p1", Source: "Operator", From: FromOperator, Kind: "note", Title: "Disk full", Key: "operator/disk"}
	if posted, err := s.PostFeedItem(again, 200); err != nil || !posted || again.ID != op.ID || again.From != FromOperator {
		t.Errorf("Operator replacing its own: %+v %v %v", again, posted, err)
	}
}
