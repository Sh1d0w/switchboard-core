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
	if _, err := s.PatchFeed(first.ID, &yes, &yes, nil); err != nil { // read and pinned
		t.Fatal(err)
	}
	same := *first
	if posted, err := s.PostFeedItem(&same, 200); err != nil || posted {
		t.Fatalf("same content: posted=%v err=%v, want no write", posted, err)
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
		if _, err := s.db.Exec(`UPDATE feed_items SET updated=? WHERE id=?`, old, it.ID); err != nil {
			t.Fatal(err)
		}
		return it
	}
	read := mk("read long ago")
	yes := true
	if _, err := s.PatchFeed(read.ID, &yes, nil, nil); err != nil {
		t.Fatal(err)
	}
	pinned := mk("pinned long ago")
	if _, err := s.PatchFeed(pinned.ID, &yes, &yes, nil); err != nil {
		t.Fatal(err)
	}
	unread := mk("unread, not that old")
	if _, err := s.db.Exec(`UPDATE feed_items SET updated=? WHERE id=?`, 5000, unread.ID); err != nil {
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
