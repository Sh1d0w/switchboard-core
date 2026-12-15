package chatweb

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
)

// cdpSession is the launcher's own long-lived connection to Chrome's browser target (its
// screencast, the target list, the action log's labels; take control's input later): many
// calls at once, on the browser or on a page's session (flat mode), and Chrome's events. One
// goroutine reads; it never waits on a call, so onEvent must not block either (a screencast
// frame's ack is sent without waiting for its answer: notify).
type cdpSession struct {
	c       *cdpConn
	onEvent func(cdpEvent)
	mu      sync.Mutex
	pending map[int64]chan cdpReply
	err     error
	done    chan struct{}
}

// cdpEvent is one of Chrome's events.
type cdpEvent struct {
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Params    json.RawMessage `json:"params"`
}

type cdpReply struct {
	result json.RawMessage
	err    error
}

// errSessionClosed: the launcher's connection to Chrome ended.
var errSessionClosed = errors.New("the launcher's connection to Chrome ended")

// newSession serves c until it closes; onEvent is told of every event, on the reading
// goroutine.
func newSession(c *cdpConn, onEvent func(cdpEvent)) *cdpSession {
	s := &cdpSession{c: c, onEvent: onEvent, pending: map[int64]chan cdpReply{}, done: make(chan struct{})}
	go s.read()
	return s
}

func (s *cdpSession) read() {
	var err error
	defer func() {
		s.mu.Lock()
		s.err = errors.Join(errSessionClosed, err)
		for id, ch := range s.pending {
			ch <- cdpReply{err: s.err}
			delete(s.pending, id)
		}
		s.mu.Unlock()
		close(s.done)
	}()
	for {
		var m []byte
		if m, err = s.c.readMessage(); err != nil {
			return
		}
		var msg struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *cdpError       `json:"error"`
			cdpEvent
		}
		if json.Unmarshal(m, &msg) != nil {
			continue
		}
		if msg.ID != 0 {
			s.mu.Lock()
			ch := s.pending[msg.ID]
			delete(s.pending, msg.ID)
			s.mu.Unlock()
			if ch != nil {
				r := cdpReply{result: msg.Result}
				if msg.Error != nil {
					r.err = msg.Error
				}
				ch <- r
			}
			continue
		}
		if msg.Method != "" && s.onEvent != nil {
			s.onEvent(msg.cdpEvent)
		}
	}
}

// Close ends the session.
func (s *cdpSession) Close() error { return s.c.Close() }

// Done is closed when the session has ended.
func (s *cdpSession) Done() <-chan struct{} { return s.done }

func (s *cdpSession) send(sessionID, method string, params any, ch chan cdpReply) (int64, error) {
	if s == nil { // (browserView.session() between two of Chrome's connections)
		return 0, errSessionClosed
	}
	s.mu.Lock()
	if s.err != nil {
		err := s.err
		s.mu.Unlock()
		return 0, err
	}
	s.c.next++
	id := s.c.next
	if ch != nil {
		s.pending[id] = ch
	}
	s.mu.Unlock()
	req := map[string]any{"id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	if sessionID != "" {
		req["sessionId"] = sessionID
	}
	b, _ := json.Marshal(req)
	if err := s.c.write(opText, b); err != nil {
		s.forget(id)
		_ = s.c.Close() // (a frame may be half written: the connection is over)
		return 0, err
	}
	return id, nil
}

func (s *cdpSession) forget(id int64) {
	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()
}

// call sends one command and waits for its answer (result may be nil), or ctx's end.
func (s *cdpSession) call(ctx context.Context, sessionID, method string, params, result any) error {
	ch := make(chan cdpReply, 1)
	id, err := s.send(sessionID, method, params, ch)
	if err != nil {
		return err
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if result != nil && len(r.result) > 0 {
			return json.Unmarshal(r.result, result)
		}
		return nil
	case <-ctx.Done():
		s.forget(id)
		return ctx.Err()
	}
}

// notify sends one command without waiting for its answer.
func (s *cdpSession) notify(sessionID, method string, params any) {
	_, _ = s.send(sessionID, method, params, nil)
}
