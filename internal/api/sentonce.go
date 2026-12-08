package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"
)

// sentOnce remembers the messages a client sent with a client_id (POST
// /threads/{id}/messages), so the same one sent again (a Retry after an answer that never
// came) isn't posted twice: within sentOnceFor of the first, the same client_id in the same
// chat with the same text gets the first one's answer; with another text it is refused
// (errClientIDReused: an id names one message). A send still under way is waited for (as long
// as the request lasts); one that failed, or whose post panicked, is forgotten, so its retry
// is posted. At most sentOnceKeep are kept, the oldest dropped first. Kept in memory: a server
// restarted between the two posts the retry.
type sentOnce struct {
	mu    sync.Mutex
	sent  map[string]*sentTry
	order []sentKey // (oldest first: what to drop past sentOnceKeep, or past the window)
}

type sentTry struct {
	done chan struct{}
	err  error
	at   time.Time
	sum  [32]byte // the text's hash
}

type sentKey struct {
	key string
	t   *sentTry
}

const (
	sentOnceFor  = 10 * time.Minute
	clientIDMax  = 64
	sentOnceKeep = 4096
)

var (
	errClientIDReused = errors.New("client_id was already used for another message")
	errNotSent        = errors.New("not sent")
)

// do runs post once for (thread, id) and the text: dup is true when an earlier send with the
// same id and text went through (post isn't run again).
func (s *sentOnce) do(ctx context.Context, thread, id, text string, post func() error) (dup bool, err error) {
	key := thread + "\x00" + id
	sum := sha256.Sum256([]byte(text))
	for {
		s.mu.Lock()
		if s.sent == nil {
			s.sent = map[string]*sentTry{}
		}
		if t := s.sent[key]; t != nil && time.Since(t.at) < sentOnceFor {
			s.mu.Unlock()
			if t.sum != sum {
				return false, errClientIDReused
			}
			select {
			case <-t.done:
			case <-ctx.Done():
				return false, ctx.Err()
			}
			if t.err == nil {
				return true, nil
			}
			continue // (failed: its sender forgot it before saying so; this one posts)
		}
		t := &sentTry{done: make(chan struct{}), at: time.Now(), sum: sum, err: errNotSent}
		s.sent[key] = t
		s.order = append(s.order, sentKey{key, t})
		s.trim()
		s.mu.Unlock()
		// (a post that fails or panics is forgotten before those waiting are woken)
		defer func() {
			if t.err != nil {
				s.mu.Lock()
				if s.sent[key] == t {
					delete(s.sent, key)
				}
				s.mu.Unlock()
			}
			close(t.done)
		}()
		t.err = post()
		return false, t.err
	}
}

// trim drops what is past the window, and the oldest past sentOnceKeep (s.mu held); a send
// still under way stays (those waiting on it need it), and what was forgotten goes.
func (s *sentOnce) trim() {
	excess := len(s.order) - sentOnceKeep
	kept := make([]sentKey, 0, len(s.order))
	for _, o := range s.order {
		live := s.sent[o.key] == o.t
		if live {
			select {
			case <-o.t.done:
			default:
				kept = append(kept, o) // (under way)
				continue
			}
		}
		if !live || excess > 0 || time.Since(o.t.at) >= sentOnceFor {
			if live {
				delete(s.sent, o.key)
			}
			excess--
			continue
		}
		kept = append(kept, o)
	}
	s.order = kept
}
