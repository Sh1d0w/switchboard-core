package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- Operator: the assistant built into the server ----------

// Operator answers the user's questions about their server, agents and settings, in
// conversations of its own (docs/site/reference/operator.md is the contract, concepts/operator.md
// the guide). It runs here, in the control plane, not in a container: it has no shell, no files
// and no network, only the typed tools of operatortools.go, which read views of the whole server
// (every project's chats, memory and feed among them), masked and scrubbed. It changes nothing itself: a change
// it suggests is a proposal (operatorproposals.go), applied by the server once the user approves.
//
// It shares nothing with the chats: no thread, event, mailbox or inbox row (store/operator.go
// has its own tables), no hub (its stream is its own), no gateway or socket. So nothing that
// wakes, places, lists or sweeps chats can meet one of its ids, and no agent can reach it.
// It reaches a chat only through a card the user approved, and hears back (operatorfollow.go).
// This file: its settings, conversations, messages and stream; operatorloop.go runs its turns.

// Its settings, in the settings table.
const (
	opEnabledSetting = "operator_enabled"   // "0": off ("": on, the default)
	opModelSetting   = "operator_model"     // the model it runs on ("": none, so off)
	opEffortSetting  = "operator_effort"    // its reasoning effort ("": the model's default)
	opContextSetting = "operator_context"   // the tokens a step sends at most ("": opContextMax)
	opCapSetting     = "operator_daily_cap" // tokens a day ("": opDefaultCap; "0": no cap)
)

// Its limits. The times are vars: tests shorten them.
var (
	opIdleWait    = 120 * time.Second   // a model stream silent this long is given up
	opTurnLimit   = 10 * time.Minute    // a turn's longest
	opProposalTTL = 24 * time.Hour      // a proposal not answered by then expires
	opDeleteWait  = 30 * time.Second    // how long a delete waits for a turn to end
	opWakeDelay   = 30 * time.Second    // news of followed chats waits this long for more, told together
	opEventKeep   = 30 * 24 * time.Hour // how long an event of no conversation stays in the stream
)

const (
	opContextMax = 100_000 // the context a step sends at most, until the user sets another: every step resends it
	opContextLo  = 32_000  // the smallest and the largest the user may set
	opContextHi  = 1_000_000
	opDefaultCap = 2_000_000 // tokens a day (input and output), until the user sets another
	opMaxCap     = 1_000_000_000_000
	opMaxMessage = 16 << 10 // a user message, in bytes
	opMaxWaiting = 10       // proposals waiting per conversation
	opMaxFollows = 20       // chats a conversation follows
	opMaxWakes   = 8        // turns followed chats start in a conversation until the user acts in it again
	opMaxQueued  = 8        // messages waiting for a conversation's next turn
	opMaxPosts   = 3        // feed posts per turn
	opMaxTests   = 1        // model tests per turn
	opMaxOutput  = 8000     // the model's tokens per step
	opListMax    = 50       // conversations GET /operator lists
	opTitleMax   = 60       // a conversation's title, in characters
)

// ErrOperatorCap: Operator has used its daily tokens (the API answers 429).
var ErrOperatorCap = errors.New("Operator has used its tokens for today (its daily cap): raise the cap in Settings → Operator, or wait until midnight")

// Why a turn ended early (the turn's context's cause).
var (
	errOpStopped   = errors.New("stopped by the user")
	errOpTimeLimit = errors.New("the turn's time limit")
	errOpIdle      = errors.New("the model sent nothing for too long")
	errOpDeleted   = errors.New("the conversation was deleted")
)

// opState is Operator's live state.
type opState struct {
	hub     *Hub       // its stream (never the chats' hub)
	emitMu  sync.Mutex // keeps its stream's ids and publish order identical
	mu      sync.Mutex
	runs    map[string]*opRun // conversation id → its runner, while it has work
	applyMu sync.Mutex        // one proposal's answer at a time (operatorproposals.go)
	newsMu  sync.Mutex        // one look at what followed chats came to at a time (operatorfollow.go)
	// followed: a conversation just followed a chat, for RunOperatorFollow
	followed chan struct{}
	// network: how the server is reached, from the API (network_mode; nil until it's set)
	network func() map[string]any
	docs    opDocCache // attached documents' text (operatorfiles.go)
}

// opRun is a conversation's runner: it takes the conversation's queued messages, a turn at a
// time, until there are none.
type opRun struct {
	cancel context.CancelCauseFunc // the turn under way (nil between turns)
	ended  bool                    // the conversation is being deleted: no next turn
	// dropped: messages a Stop dropped while the turn ran (its end says so)
	dropped int
	done    chan struct{} // closed when the runner ends
}

// OperatorHub is Operator's stream (GET /operator/stream subscribes to it).
func (e *Engine) OperatorHub() *Hub { return e.op.hub }

// ---------- settings ----------

// OperatorSettings is what Settings → Operator shows.
type OperatorSettings struct {
	Enabled bool   `json:"enabled"`
	ModelID string `json:"model_id"`
	// ModelOK: the model exists and can call tools (a self-hosted one passed its test)
	ModelOK bool `json:"model_ok"`
	// ModelLocal: its provider is an OpenAI-compatible endpoint on this computer or the user's
	// network (loopback, private, tailnet or mesh), so what Operator reads stays there
	ModelLocal bool `json:"model_local"`
	// Effort: its reasoning effort ("" the model's default), one of Efforts (the model's; empty: it
	// takes none)
	Effort  string   `json:"effort"`
	Efforts []string `json:"efforts"`
	// Context: the tokens a step sends at most (0: ContextDefault), never more than the model
	// takes (ContextModel, 0 when it isn't known)
	Context        int   `json:"context"`
	ContextDefault int   `json:"context_default"`
	ContextModel   int   `json:"context_model"`
	DailyCap       int64 `json:"daily_cap"`  // tokens a day, the cache included (0: no cap)
	UsedToday      int64 `json:"used_today"` // since the server's local midnight
	// Proposable: the kinds of change Operator may propose
	Proposable []string `json:"proposable"`
}

// OperatorSettingsPatch is a change to the settings, each field only when it's set.
type OperatorSettingsPatch struct {
	Enabled  *bool   `json:"enabled"`
	ModelID  *string `json:"model_id"`
	Effort   *string `json:"effort"`
	Context  *int    `json:"context"`
	DailyCap *int64  `json:"daily_cap"`
}

// OperatorSettings are Operator's settings now.
func (e *Engine) OperatorSettings() OperatorSettings {
	s := OperatorSettings{Enabled: e.st.Setting(opEnabledSetting) != "0", ModelID: e.st.Setting(opModelSetting),
		Effort: e.st.Setting(opEffortSetting), Efforts: []string{}, Context: e.opContext(), ContextDefault: opContextMax,
		DailyCap: e.opDailyCap(), Proposable: opProposable()}
	if m, pv, err := e.opModel(); err == nil {
		s.ModelOK, s.ModelLocal, s.Efforts = modelCallsTools(m), providerLocal(pv), nonNilStrings(m.Caps.Efforts)
		if limit, known := m.Caps.ContextLimit(); known {
			s.ContextModel = limit
		}
	}
	s.UsedToday = e.opUsedToday()
	return s
}

// SetOperatorSettings changes Operator's settings (all checked before any is saved) and tells
// every app. A self-hosted model not tested yet is tested now, in the background.
func (e *Engine) SetOperatorSettings(p OperatorSettingsPatch) (OperatorSettings, error) {
	if p.ModelID != nil {
		id := strings.TrimSpace(*p.ModelID)
		p.ModelID = &id
		if id != "" {
			m, err := e.st.Model(id)
			if err != nil {
				return OperatorSettings{}, fmt.Errorf("unknown model %q", id)
			}
			if m.Caps.Tools != nil && !*m.Caps.Tools {
				return OperatorSettings{}, fmt.Errorf("%s can't call tools, and Operator works only through them: choose another model", m.Name)
			}
			if err := operatorRefused(modelKind(e.st, id)); err != nil {
				return OperatorSettings{}, err
			}
		}
	}
	model := e.st.Setting(opModelSetting)
	if p.ModelID != nil {
		model = *p.ModelID
	}
	if p.Effort != nil {
		v := strings.TrimSpace(*p.Effort)
		p.Effort = &v
		if err := e.CheckEffort(model, v); err != nil {
			return OperatorSettings{}, err
		}
	} else if v := e.st.Setting(opEffortSetting); p.ModelID != nil && v != "" && (model == "" || e.CheckEffort(model, v) != nil) {
		none := "" // (the new model doesn't take it)
		p.Effort = &none
	}
	if p.Context != nil && *p.Context != 0 && (*p.Context < opContextLo || *p.Context > opContextHi) {
		return OperatorSettings{}, fmt.Errorf("the context size is %d to %d tokens (0: the default, %d)", opContextLo, opContextHi, opContextMax)
	}
	if p.DailyCap != nil && (*p.DailyCap < 0 || *p.DailyCap > opMaxCap) {
		return OperatorSettings{}, fmt.Errorf("the daily cap is a number of tokens from 0 (no cap) to %d", int64(opMaxCap))
	}
	set := func(key, value string) error { return e.st.SetSetting(key, value) }
	if p.Enabled != nil {
		v := "1"
		if !*p.Enabled {
			v = "0"
		}
		if err := set(opEnabledSetting, v); err != nil {
			return OperatorSettings{}, err
		}
	}
	if p.ModelID != nil {
		if err := set(opModelSetting, *p.ModelID); err != nil {
			return OperatorSettings{}, err
		}
		if m, err := e.st.Model(*p.ModelID); err == nil && m.Untested {
			id := m.ID
			e.goBG(func() { _, _ = e.TestModel(e.bgCtx, id) })
		}
	}
	if p.Effort != nil {
		if err := set(opEffortSetting, *p.Effort); err != nil {
			return OperatorSettings{}, err
		}
	}
	if p.Context != nil {
		if err := set(opContextSetting, strconv.Itoa(*p.Context)); err != nil {
			return OperatorSettings{}, err
		}
	}
	if p.DailyCap != nil {
		if err := set(opCapSetting, strconv.FormatInt(*p.DailyCap, 10)); err != nil {
			return OperatorSettings{}, err
		}
	}
	s := e.OperatorSettings()
	e.opEmit("", "", "op_settings", s, false)
	return s, nil
}

// opContext is the context size the user set (0: none).
func (e *Engine) opContext() int {
	n, _ := strconv.Atoi(e.st.Setting(opContextSetting))
	return n
}

func (e *Engine) opDailyCap() int64 {
	v := e.st.Setting(opCapSetting)
	if v == "" {
		return opDefaultCap
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return opDefaultCap
	}
	return n
}

// opUsedToday: Operator's tokens since the server's local midnight.
func (e *Engine) opUsedToday() int64 {
	y, m, d := e.now().Date()
	n, _ := e.st.OpTokensSince(time.Date(y, m, d, 0, 0, 0, 0, time.Local).UnixMilli())
	return n
}

// opCapReached: the daily cap is set and used up.
func (e *Engine) opCapReached() bool {
	limit := e.opDailyCap()
	return limit > 0 && e.opUsedToday() >= limit
}

// opModel is the model Operator runs on, with its provider; an error says why there is none.
func (e *Engine) opModel() (*store.Model, *store.Provider, error) {
	id := e.st.Setting(opModelSetting)
	if id == "" {
		return nil, nil, errors.New("Operator has no model: choose one in Settings → Operator")
	}
	m, err := e.st.Model(id)
	if err != nil {
		return nil, nil, fmt.Errorf("Operator's model (%s) is gone: choose another in Settings → Operator", id)
	}
	pv, err := e.st.Provider(m.ProviderID)
	if err != nil {
		return nil, nil, fmt.Errorf("the provider of Operator's model (%s) is gone: choose another model in Settings → Operator", id)
	}
	if err := operatorRefused(pv.Kind); err != nil { // (one set before the check, or a provider's kind changed under it)
		return nil, nil, err
	}
	return m, pv, nil
}

// opReady says why Operator can't take a message now (nil: it can).
func (e *Engine) opReady() error {
	if e.st.Setting(opEnabledSetting) == "0" {
		return errors.New("Operator is off: turn it on in Settings → Operator")
	}
	m, _, err := e.opModel()
	if err != nil {
		return err
	}
	if !modelCallsTools(m) {
		return fmt.Errorf("%s hasn't passed the tool-call test, which Operator needs: test it in Settings → Models, or choose another model", m.Name)
	}
	if e.opCapReached() {
		return ErrOperatorCap
	}
	return nil
}

// modelCallsTools: a model that can call tools, as far as Switchboard knows (a self-hosted one
// once its test saw it do so).
func modelCallsTools(m *store.Model) bool {
	return !m.Untested && (m.Caps.Tools == nil || *m.Caps.Tools)
}

// providerLocal: a provider whose requests stay on this computer or the user's network: an
// OpenAI-compatible endpoint whose host is a loopback, private, link-local or mesh address, or a
// local name. A public-looking name counts as not local, whatever it resolves to.
func providerLocal(pv *store.Provider) bool {
	if pv.Kind != KindCompatible {
		return false
	}
	u, err := url.Parse(pv.BaseURL)
	return err == nil && u.Hostname() != "" && hostNotPublic(u.Hostname()) != ""
}

// providerHost is the host a provider's requests go to.
func providerHost(pv *store.Provider) string {
	if u, err := url.Parse(pv.BaseURL); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return pv.BaseURL
}

// providerPlace is where a provider's requests go, for the cards: "name · host".
func providerPlace(pv *store.Provider) string { return pv.Name + " · " + providerHost(pv) }

// ---------- conversations ----------

// opScopeName names a scope: its project's name, or "Server".
func (e *Engine) opScopeName(scope string) string {
	if scope == "" {
		return "Server"
	}
	return e.projectLabel(scope)
}

// OperatorConversations are the newest conversations (opListMax), newest first.
func (e *Engine) OperatorConversations() ([]store.OpConversation, error) {
	cs, err := e.st.OpConversations(opListMax)
	for i := range cs {
		e.opFillConversation(&cs[i])
	}
	return cs, err
}

// OperatorConversation is one conversation.
func (e *Engine) OperatorConversation(id string) (*store.OpConversation, error) {
	c, err := e.st.OpConversation(id)
	if err != nil {
		return nil, err
	}
	e.opFillConversation(c)
	return c, nil
}

// opFillConversation fills in what a conversation's record doesn't store.
func (e *Engine) opFillConversation(c *store.OpConversation) {
	c.ScopeName = e.opScopeName(c.Scope)
	if c.Origin != "" {
		c.OriginName = e.projectLabel(c.Origin)
	}
	c.Following = e.opFollowing(c.ID)
	c.Paused = len(c.Following) > 0 && c.Wakes >= opMaxWakes
}

// CreateOperatorConversation starts a conversation, over every project. scope: the project an
// app opened it from ("" none), which its first turn is told and nothing else rests on; chat, a
// chat of that project the conversation is about (its first turn starts with it).
func (e *Engine) CreateOperatorConversation(scope, chat string) (*store.OpConversation, error) {
	scope, chat = strings.TrimSpace(scope), strings.TrimSpace(chat)
	if scope != "" {
		if _, err := e.st.Project(scope); err != nil {
			return nil, fmt.Errorf("no project %q", scope)
		}
	}
	if chat != "" {
		t, err := e.st.Thread(chat)
		if scope == "" || err != nil || t.ProjectID != scope {
			return nil, fmt.Errorf("chat %q isn't a chat of this conversation's project", chat)
		}
	}
	c := &store.OpConversation{Origin: scope, Chat: chat}
	if err := e.st.CreateOpConversation(c); err != nil {
		return nil, err
	}
	e.opFillConversation(c)
	e.opEmitConversation(c)
	return c, nil
}

// opChanged tells every app a conversation's record changed (title, running, waiting).
func (e *Engine) opChanged(id string) {
	if c, err := e.OperatorConversation(id); err == nil {
		e.opEmitConversation(c)
	}
}

func (e *Engine) opEmitConversation(c *store.OpConversation) {
	refs := []store.OpRef{{ProjectID: c.Origin}} // (none for "")
	for _, f := range c.Following {
		refs = append(refs, store.OpRef{ProjectID: f.ProjectID, ChatID: f.ChatID})
	}
	e.opEmit(c.ID, c.Scope, "op_conversation", c, false, refs...)
}

// DeleteOperatorConversation deletes a conversation: its turn ends first, its waiting proposals
// are cancelled.
func (e *Engine) DeleteOperatorConversation(id string) error {
	if _, err := e.st.OpConversation(id); err != nil {
		return err
	}
	e.opEnd(id)
	if err := e.opDeleteConversations([]string{id}); err != nil {
		return err
	}
	e.opEnd(id) // (a message sent between the two started a turn for what is gone now)
	e.opEmit("", "", "op_conversation_deleted", map[string]string{"id": id}, false)
	return nil
}

// DeleteOperatorConversations deletes every conversation.
func (e *Engine) DeleteOperatorConversations() error {
	endAll := func() {
		e.op.mu.Lock()
		ids := make([]string, 0, len(e.op.runs))
		for id := range e.op.runs {
			ids = append(ids, id)
		}
		e.op.mu.Unlock()
		for _, id := range ids {
			e.opEnd(id)
		}
	}
	endAll()
	if err := e.opDeleteConversations(nil); err != nil {
		return err
	}
	endAll() // (turns that messages sent meanwhile started, for what is gone now)
	e.opEmit("", "", "op_conversation_deleted", map[string]string{"id": "*"}, false)
	return nil
}

// opDeleteConversations deletes conversations' records (ids; nil: every one) once no approval
// is being applied: a proposal the user approved is settled first (applyMu), so its card is
// never audited as cancelled, and its answer never a 404, while its change is being made. (The
// turns were ended before: opEnd may wait, and isn't under the lock.)
//
// A project's delete doesn't take the lock (it holds its chats' locks, which an approval that
// stops or restarts a chat takes under applyMu: the other order). It needs none: the proposals
// it removes or cancels are those of the project's own conversations, which change that
// project, its automations and its chats only, and those of server conversations that target
// it; either way what an approval under way changed is deleted with the project.
func (e *Engine) opDeleteConversations(ids []string) error {
	e.op.applyMu.Lock()
	defer e.op.applyMu.Unlock()
	_, orphans, err := e.st.DeleteOpConversations(ids)
	if err != nil {
		return err
	}
	e.op.docs.clear()
	e.removeBlobs(orphans)
	e.sweepParts(false) // (their unfinished uploads' files)
	return nil
}

// opProjectDeleting ends the turns of a project's old conversations before the project goes (its
// store delete takes them), and says which others name it; opProjectDeleted tells the apps.
func (e *Engine) opProjectDeleting(projectID string) (own, naming []string) {
	cs, err := e.st.OpConversationsIn(projectID)
	if err != nil {
		log.Printf("operator: the conversations of project %s: %v", projectID, err)
	}
	for _, c := range cs {
		e.opEnd(c.ID)
		own = append(own, c.ID)
	}
	if naming, err = e.st.OpConversationsOf(projectID); err != nil {
		log.Printf("operator: the conversations that name project %s: %v", projectID, err)
	}
	return own, naming
}

func (e *Engine) opProjectDeleted(own, naming []string) {
	for _, id := range naming {
		e.opChanged(id)
	}
	for _, id := range own {
		e.opEnd(id) // (a turn a message started while the project went)
		e.opEmit("", "", "op_conversation_deleted", map[string]string{"id": id}, false)
	}
}

// OperatorEvents are a conversation's events (GET …/events).
func (e *Engine) OperatorEvents(id string, q store.EventsQuery) ([]store.Event, error) {
	if _, err := e.st.OpConversation(id); err != nil {
		return nil, err
	}
	return e.st.OpEvents(id, q)
}

// errOpReadOnly: a conversation that takes nothing more.
func errOpReadOnly() error {
	return fmt.Errorf("%w: this conversation is from before Operator was one chat for every project, so it can only be read: start a new one", store.ErrConflict)
}

// PostOperatorMessage takes the user's message to a conversation, with the files uploaded to it
// that it names (text may be empty then): shown at once, and the conversation's next turn (now,
// or once the one under way ends) answers it.
func (e *Engine) PostOperatorMessage(id, text string, files []store.Attachment) error {
	text = strings.TrimSpace(text)
	switch {
	case text == "" && len(files) == 0:
		return errors.New("empty message")
	case len(text) > opMaxMessage:
		return fmt.Errorf("a message to Operator is at most %d KB", opMaxMessage>>10)
	case !utf8.ValidString(text):
		return errors.New("the message isn't UTF-8 text")
	}
	c, err := e.st.OpConversation(id)
	if err != nil {
		return err
	}
	if c.ReadOnly {
		return errOpReadOnly()
	}
	if err := e.opReady(); err != nil {
		return err
	}
	// A secret the user pasted goes no further than here: not to the model, not into the record.
	mask := e.ServerMask(opMaskScope(c.Scope))
	text = ScrubSecrets(mask(text))
	atts, err := e.resolveAttachments(id, files)
	if err != nil {
		return err
	}
	for i := range atts {
		atts[i].Name = CleanAttachmentName(ScrubSecrets(mask(atts[i].Name)))
	}
	q := store.OpQueued{Text: text, Attachments: atts}
	if c.Title == "" { // (its first message carries the chat it's about)
		q.Chat = c.Chat
	}
	if err := e.st.QueueOpMessage(id, q, opMaxQueued); err != nil {
		if errors.Is(err, store.ErrOpQueueFull) {
			return fmt.Errorf("%w: %d messages already wait for Operator's answer: wait for it, or stop the turn", store.ErrConflict, opMaxQueued)
		}
		return err
	}
	_ = e.st.ResetOpWakes(id)
	msg := map[string]any{"text": text}
	title := text
	if len(atts) > 0 {
		msg["attachments"] = atts
		title = cmp.Or(text, atts[0].Name)
	}
	if q.Chat != "" {
		msg["chat"] = q.Chat
	}
	e.opEmit(c.ID, c.Scope, "user_message", msg, false)
	e.recheckPreviews(sentPreviews(atts))
	if err := e.st.TouchOpConversation(id, clip(oneLine(title, 4*opTitleMax), opTitleMax)); err != nil {
		return err
	}
	e.opChanged(id)
	e.opKick(id)
	return nil
}

// StopOperator ends a conversation's turn now, and drops the messages it hadn't read yet.
func (e *Engine) StopOperator(id string) error {
	if _, err := e.st.OpConversation(id); err != nil {
		return err
	}
	e.op.mu.Lock()
	r := e.op.runs[id]
	dropped, err := e.st.DropOpQueue(id) // (under mu: the runner takes the queue under it too)
	if r != nil && r.cancel != nil {
		r.dropped += dropped
		r.cancel(errOpStopped)
		dropped = 0 // (the turn's end says so)
	}
	e.op.mu.Unlock()
	if err != nil {
		return err
	}
	if dropped > 0 { // (no turn to say so: the messages it won't read)
		c, err := e.st.OpConversation(id)
		if err == nil {
			e.opEmit(c.ID, c.Scope, "run_finished", map[string]string{"reason": "stopped", "note": opDroppedNote(dropped)}, false)
		}
	}
	return nil
}

func opDroppedNote(n int) string {
	if n == 1 {
		return "Stopped. The message you sent meanwhile wasn't read."
	}
	return fmt.Sprintf("Stopped. The %d messages you sent meanwhile weren't read.", n)
}

// opKick starts the conversation's runner, unless it has one (which takes the queue next).
func (e *Engine) opKick(id string) {
	e.op.mu.Lock()
	defer e.op.mu.Unlock()
	if e.op.runs[id] != nil {
		return
	}
	r := &opRun{done: make(chan struct{})}
	if e.op.runs == nil {
		e.op.runs = map[string]*opRun{}
	}
	e.op.runs[id] = r
	if !e.goBG(func() { e.opRunner(id, r) }) {
		delete(e.op.runs, id)
		close(r.done)
	}
}

// opRunner runs a conversation's turns while messages wait for one.
func (e *Engine) opRunner(id string, r *opRun) {
	defer close(r.done)
	for {
		e.op.mu.Lock()
		var queued []store.OpQueued
		var err error
		if !r.ended {
			queued, err = e.st.TakeOpQueue(id)
		}
		if r.ended || err != nil || len(queued) == 0 {
			if err != nil {
				log.Printf("operator: %s: its queue: %v", id, err)
			}
			delete(e.op.runs, id)
			e.op.mu.Unlock()
			return
		}
		ctx, cancel := context.WithCancelCause(e.bgCtx)
		r.cancel = cancel
		e.op.mu.Unlock()
		e.opTurn(ctx, id, queued, r)
		e.op.mu.Lock()
		r.cancel = nil
		dropped := r.dropped // (a Stop that came as the turn was ending by itself: its end didn't say so)
		r.dropped = 0
		e.op.mu.Unlock()
		cancel(nil)
		if dropped > 0 {
			if c, err := e.st.OpConversation(id); err == nil {
				e.opEmit(c.ID, c.Scope, "run_finished", map[string]string{"reason": "stopped", "note": opDroppedNote(dropped)}, false)
			}
		}
	}
}

// opEnd ends a conversation's runner for a delete: its turn is cancelled, no next one starts,
// and this waits (opDeleteWait at most) for it to be over.
func (e *Engine) opEnd(id string) {
	e.op.mu.Lock()
	r := e.op.runs[id]
	if r != nil {
		r.ended = true
		if r.cancel != nil {
			r.cancel(errOpDeleted)
		}
	}
	e.op.mu.Unlock()
	if r == nil {
		return
	}
	select {
	case <-r.done:
	case <-time.After(opDeleteWait):
		log.Printf("operator: %s: its turn didn't end in %s; deleting it anyway", id, opDeleteWait)
	}
}

// opBoot settles what a stop left: a turn that was running ended with the server ("restart"),
// and proposals are reconciled (operatorproposals.go).
func (e *Engine) opBoot() {
	cs, err := e.st.OpRunningConversations()
	if err != nil {
		log.Printf("operator: the turns a restart ended: %v", err)
	}
	for _, c := range cs {
		_ = e.st.SetOpRunning(c.ID, false)
		e.opEmit(c.ID, c.Scope, "run_finished", map[string]string{"reason": "restart", "note": "The server restarted during this turn. Ask again to carry on."}, false)
	}
	e.opReconcileProposals()
}

// ---------- the stream ----------

// opScrubbed: the event types whose text a model or the user wrote, which the scrubber reads too
// (the others are the server's own records, ids included, which it could mangle).
var opScrubbed = map[string]bool{"user_message": true, "assistant_delta": true, "assistant_text": true, "reasoning_delta": true,
	"reasoning": true, "tool_progress": true, "tool_call": true, "run_finished": true, "error": true, "op_feed_post": true}

// opMaskScope is the mask scope of a conversation's scope: one over every project has every
// project's secrets masked in it; one from before Operator was one chat, its project's.
func opMaskScope(scope string) string {
	if scope == "" {
		return AllProjects
	}
	return scope
}

// opEmit records an event of a conversation (unless ephemeral) and sends it on Operator's stream,
// masked for its scope (the scope's project secrets and every server credential) and, for text,
// scrubbed. refs: the projects and chats it came from (their deletes reach it). conv "": an event
// of no conversation (settings, a deletion).
func (e *Engine) opEmit(conv, scope, typ string, payload any, ephemeral bool, refs ...store.OpRef) *store.Event {
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(`{}`)
	}
	raw = e.ServerMaskJSON(opMaskScope(scope))(raw)
	if opScrubbed[typ] {
		raw = MapJSONStrings(raw, ScrubSecrets)
	}
	ev := &store.Event{ProjectID: scope, ThreadID: conv, Type: typ, Payload: raw, Ephemeral: ephemeral}
	if ephemeral {
		e.op.hub.Publish(ev)
		return ev
	}
	e.op.emitMu.Lock()
	defer e.op.emitMu.Unlock()
	if err := e.st.AppendOpEvents([]*store.Event{ev}, [][]store.OpRef{refs}); err != nil {
		log.Printf("operator: emit %s: %v", typ, err)
		return ev
	}
	if ev.ID == 0 { // (its conversation is gone)
		return ev
	}
	e.op.hub.Publish(ev)
	return ev
}

// opPruneEvents drops the stream's old events of no conversation (settings changes, deletions).
// A conversation's events go with it, and a project's with the project; these belong to
// nothing that is ever deleted, so they go by age (opEventKeep): long after any app that was
// open has replayed them, and an app that starts reads GET /operator, not the replay. The
// newest id stays whatever its age, so the stream's sequence never starts again.
func (e *Engine) opPruneEvents() {
	if n, err := e.st.PruneOpEvents(e.now().Add(-opEventKeep).UnixMilli()); err != nil {
		log.Printf("operator: pruning its stream: %v", err)
	} else if n > 0 {
		log.Printf("operator: %d old events of no conversation left its stream", n)
	}
}

// LastOperatorEvent is the newest id of Operator's stream (GET /operator's last_event).
func (e *Engine) LastOperatorEvent() int64 {
	id, _ := e.st.LastOpEventID()
	return id
}
