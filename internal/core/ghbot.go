package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Who agents' commits are by. In a repository reached through a GitHub App connection they are
// the app's bot account's, `<slug>[bot]` with the address GitHub gives it,
// `<bot user id>+<slug>[bot]@users.noreply.github.com`: GitHub links them to the app and shows
// its icon. Everywhere else (a GitHub token's repositories, GitLab, a repository without a
// connection) they stay the chat's own, "Switchboard agent <chat id>" at an address that
// belongs to no account: a token acts as the person who made it, and their address would pass
// an agent's commits off as theirs. Which chat made a commit is in its message either way, the
// Switchboard-Chat trailer (runner/git.ts).
//
// The bot's user id is looked up when the app is connected, else on first need (connections
// from before, or a lookup at connect that failed), and kept with the app's credentials. On
// first need it's asked with the app's own credentials, the installation token of the
// repository a chat starts with (a private app's bot may not show to anyone else); only when
// there is no installation token (the app isn't installed there yet, or at connect, before
// it's installed) is it asked without credentials. A lookup that fails (GitHub unreachable,
// its rate limit) leaves the chat's own identity, and isn't tried again for that connection
// for botRetry.

// botRetry: how long a failed lookup of an app's bot account isn't repeated.
const botRetry = 10 * time.Minute

// botLookupTimeout bounds one lookup (with the installation token it needs): a chat's start
// waits for it at most this long.
const botLookupTimeout = 5 * time.Second

// githubBotID is the user id of the GitHub App slug's bot account, `<slug>[bot]` (GET
// /users/<slug>[bot]), asked with the installation token token, or without credentials when
// it's empty.
func githubBotID(ctx context.Context, slug, token string) (int64, error) {
	if slug == "" {
		return 0, errors.New("the app has no slug")
	}
	ctx, cancel := context.WithTimeout(ctx, botLookupTimeout)
	defer cancel()
	var u struct {
		Login string `json:"login"`
		ID    int64  `json:"id"`
		Type  string `json:"type"`
	}
	login := slug + "[bot]"
	headers := map[string]string{"X-GitHub-Api-Version": "2022-11-28", "Accept": "application/vnd.github+json"}
	if token != "" {
		headers = ghHeaders(token, "Bearer")
	}
	if err := httpJSON(ctx, "GET", githubAPI+"/users/"+url.PathEscape(login), headers, nil, &u); err != nil {
		return 0, err
	}
	if u.ID <= 0 || u.Type != "Bot" || !strings.EqualFold(u.Login, login) {
		return 0, fmt.Errorf("GitHub's account %s isn't the app's bot (%q, %s)", login, u.Login, u.Type)
	}
	return u.ID, nil
}

// commitIdentity is who agents' commits in repository r are by, as git's user.name and
// user.email: the GitHub App's bot for a repository reached through an app connection, else
// empty (the runner keeps the chat's own identity). The repository's connection is found as
// its credentials are (hostToken), so the identity is the one of the app that pushes.
func (e *Engine) commitIdentity(ctx context.Context, r store.Repo) (name, email string) {
	if r.URL == "" || r.Conn == "" {
		return "", ""
	}
	u, err := url.Parse(r.URL)
	if err != nil {
		return "", ""
	}
	c, err := e.st.Connection(r.Conn)
	if err != nil {
		if c, err = e.connectionForHost(u.Host); err != nil {
			return "", ""
		}
	}
	if c.Kind != "github" || !connectionServes(c, u.Host) {
		return "", ""
	}
	var sec githubSecret
	if json.Unmarshal(c.Secret, &sec) != nil || sec.isPAT() || sec.Slug == "" {
		return "", ""
	}
	// (the token only when the id isn't kept yet: hostToken may ask GitHub)
	id := e.appBotID(ctx, c.ID, sec, func(ctx context.Context) (string, error) {
		_, tok, err := e.hostToken(ctx, r)
		return tok, err
	})
	if id == 0 {
		return "", ""
	}
	login := sec.Slug + "[bot]"
	return login, fmt.Sprintf("%d+%s@users.noreply.github.com", id, login)
}

// appBotID is the bot account's id of the app connection connID (sec, its credentials as
// read): kept, else looked up and kept; 0 when it can't be had now. token gives an
// installation token of the app to ask with (nil, or an error: asked without credentials).
func (e *Engine) appBotID(ctx context.Context, connID string, sec githubSecret, token func(context.Context) (string, error)) int64 {
	if sec.BotID > 0 {
		return sec.BotID
	}
	// one lookup at a time: chats starting together wait for the first one's answer
	botLookups.Lock()
	defer botLookups.Unlock()
	if c, err := e.st.Connection(connID); err == nil { // (kept meanwhile)
		var now githubSecret
		if json.Unmarshal(c.Secret, &now) == nil && now.AppID == sec.AppID && now.Slug == sec.Slug && now.BotID > 0 {
			return now.BotID
		}
	}
	conns.mu.Lock()
	missed, ok := conns.botMiss[connID]
	gen := conns.gen
	conns.mu.Unlock()
	if ok && time.Since(missed) < botRetry {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, botLookupTimeout)
	defer cancel()
	tok := ""
	if token != nil {
		if t, err := token(ctx); err == nil {
			tok = t
		} else {
			log.Printf("github: no installation token of app %s to look its bot account up with (asked without credentials): %v", sec.Slug, err)
		}
	}
	id, err := githubBotID(ctx, sec.Slug, tok)
	if err != nil {
		log.Printf("github: the bot account of app %s couldn't be looked up (agents' commits keep their own identity for now): %v", sec.Slug, err)
		conns.mu.Lock()
		if conns.gen == gen {
			conns.botMiss[connID] = time.Now()
		}
		conns.mu.Unlock()
		return 0
	}
	if err := e.keepBotID(connID, sec, id); err != nil {
		log.Printf("github: keeping app %s's bot account id: %v", sec.Slug, err)
	}
	return id
}

// botLookups serialises lookups of apps' bot accounts.
var botLookups sync.Mutex

// keepBotID stores id with the connection's credentials, if they are still the app's that
// was looked up (the row is rewritten whole, under connNames as every change of it).
func (e *Engine) keepBotID(connID string, sec githubSecret, id int64) error {
	connNames.Lock()
	defer connNames.Unlock()
	c, err := e.st.Connection(connID)
	if err != nil {
		return err
	}
	var now githubSecret
	if err := json.Unmarshal(c.Secret, &now); err != nil {
		return err
	}
	if now.isPAT() || now.AppID != sec.AppID || now.Slug != sec.Slug {
		return nil // (another app now: its own lookup)
	}
	now.BotID = id
	if c.Secret, err = json.Marshal(now); err != nil {
		return err
	}
	return e.st.UpdateConnection(c)
}
