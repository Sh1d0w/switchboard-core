package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Signing in to a connected tool server (the MCP authorization spec, 2026-07-28): protected
// resource metadata (RFC 9728), authorization-server metadata (RFC 8414 / OpenID), a client
// (pre-registered, else Dynamic Client Registration, else Switchboard's client ID metadata
// document when the service offers one and nothing else, else the user is asked for a client
// id), PKCE S256, resource (RFC 8707), state, and the RFC 9207 iss check. Tokens are sealed
// in the vault and renew themselves; the user signs in again only when a refresh truly fails.

// mcpClientReg is how Switchboard is registered with a server's authorization server
// (sealed: mcp_servers.client).
type mcpClientReg struct {
	ClientID    string `json:"client_id"`
	Secret      string `json:"client_secret,omitempty"`
	AuthMethod  string `json:"auth_method,omitempty"` // none | client_secret_post | client_secret_basic
	RedirectURI string `json:"redirect_uri,omitempty"`
	How         string `json:"how"`              // pre | dcr | user | cimd
	Issuer      string `json:"issuer,omitempty"` // the authorization server it belongs to ("" not yet used)
}

// mcpCred is a server's credential (sealed: mcp_servers.credential): OAuth tokens, or a
// header's name, scheme and value.
type mcpCred struct {
	Access    string `json:"access,omitempty"`
	Refresh   string `json:"refresh,omitempty"`
	Expires   int64  `json:"expires,omitempty"` // unix ms; 0: unknown (used until a 401)
	TokenType string `json:"token_type,omitempty"`
	Header    string `json:"header,omitempty"`
	Scheme    string `json:"scheme,omitempty"` // bearer | basic | raw
	Value     string `json:"value,omitempty"`
}

func readCred(s *store.McpServer) mcpCred {
	var c mcpCred
	_ = json.Unmarshal([]byte(s.Credential), &c)
	return c
}

func readClient(s *store.McpServer) mcpClientReg {
	var c mcpClientReg
	_ = json.Unmarshal([]byte(s.Client), &c)
	return c
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// asMeta is an authorization server's metadata, as validated.
type asMeta struct {
	Issuer               string   `json:"issuer"`
	AuthorizationEP      string   `json:"authorization_endpoint"`
	TokenEP              string   `json:"token_endpoint"`
	RegistrationEP       string   `json:"registration_endpoint"`
	RevocationEP         string   `json:"revocation_endpoint"`
	CodeChallengeMethods []string `json:"code_challenge_methods_supported"`
	ScopesSupported      []string `json:"scopes_supported"`
	IssSupported         bool     `json:"authorization_response_iss_parameter_supported"`
	CIMDSupported        bool     `json:"client_id_metadata_document_supported"` // a URL is a client ID: the authorization server fetches the client's metadata document from it
}

// mcpAuthInfo is what discovery found for a server.
type mcpAuthInfo struct {
	Resource       string
	ResourceScopes []string // the resource metadata's scopes_supported
	ChallengeScope string   // the scope a 401 asked for
	AS             asMeta
	at             time.Time
}

var mcpDiscovery = struct {
	sync.Mutex
	byURL map[string]*mcpAuthInfo
	as    map[string]*asMeta
	asAt  map[string]time.Time
}{byURL: map[string]*mcpAuthInfo{}, as: map[string]*asMeta{}, asAt: map[string]time.Time{}}

const mcpMetaTTL = 24 * time.Hour

// sameResource compares a resource identifier with the server URL: scheme and host in any
// case and one trailing slash on either side; any other difference counts.
func sameResource(a, b string) bool {
	norm := func(s string) string {
		u, err := url.Parse(s)
		if err != nil {
			return s
		}
		u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
		return strings.TrimSuffix(u.String(), "/")
	}
	return norm(a) == norm(b)
}

// parseChallenge reads a Bearer WWW-Authenticate header's parameters (resource_metadata,
// scope, error…).
func parseChallenge(h string) map[string]string {
	out := map[string]string{}
	i := strings.Index(strings.ToLower(h), "bearer")
	if i < 0 {
		return out
	}
	s := h[i+len("bearer"):]
	for {
		s = strings.TrimLeft(s, " ,\t")
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			return out
		}
		key := strings.ToLower(strings.TrimSpace(s[:eq]))
		s = strings.TrimLeft(s[eq+1:], " \t")
		var val string
		if strings.HasPrefix(s, `"`) {
			var b strings.Builder
			j := 1
			for ; j < len(s); j++ {
				if s[j] == '\\' && j+1 < len(s) {
					j++
					b.WriteByte(s[j])
					continue
				}
				if s[j] == '"' {
					break
				}
				b.WriteByte(s[j])
			}
			val = b.String()
			if j < len(s) {
				j++
			}
			s = s[j:]
		} else {
			end := strings.IndexAny(s, ", ")
			if end < 0 {
				end = len(s)
			}
			val, s = s[:end], s[end:]
		}
		if _, dup := out[key]; !dup {
			out[key] = val
		}
	}
}

// probeMcp sends an unauthenticated request: no auth needed (a JSON-RPC answer to it), or
// the 401's challenge. rpc reports a 2xx answer carried a JSON-RPC response at all: an
// address answering like a webpage (the service's docs page, a health endpoint) is not a
// server that needs no sign-in.
func probeMcp(ctx context.Context, serverURL string) (status int, challenge map[string]string, rpc bool, err error) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{"_meta": clientMeta(mcpModernVersion)}})
	h := http.Header{}
	h.Set("MCP-Protocol-Version", mcpModernVersion)
	h.Set("Mcp-Method", "tools/list")
	x, err := postRPC(ctx, serverURL, h, body, 1)
	if err != nil && x == nil {
		return 0, nil, false, err
	}
	if x.status == 401 {
		return 401, parseChallenge(x.header.Get("WWW-Authenticate")), false, nil
	}
	if err != nil && x.status >= 200 && x.status < 300 {
		// (a 2xx whose answer could not be read — a stream closing without the reply — is
		// neither a webpage nor "no sign-in needed": say what happened)
		return x.status, nil, false, err
	}
	return x.status, nil, x.resp != nil, nil
}

// discoverMcpAuth finds how to sign in to a server (cached a day). noAuth: it answered
// without asking for a sign-in.
func discoverMcpAuth(ctx context.Context, serverURL string, fresh bool) (info *mcpAuthInfo, noAuth bool, err error) {
	if !fresh {
		mcpDiscovery.Lock()
		if c := mcpDiscovery.byURL[serverURL]; c != nil && time.Since(c.at) < mcpMetaTTL {
			mcpDiscovery.Unlock()
			return c, false, nil
		}
		mcpDiscovery.Unlock()
	}
	status, ch, rpc, err := probeMcp(ctx, serverURL)
	if err != nil {
		if status >= 200 && status < 300 {
			return nil, false, fmt.Errorf("the server answered but sent no JSON-RPC response: %v", err)
		}
		return nil, false, fmt.Errorf("couldn't reach the server: %v", err)
	}
	if status >= 200 && status < 300 {
		if !rpc {
			return nil, false, errors.New("that address answered like a webpage, not an MCP server: check it's the service's endpoint address, not a page of its website")
		}
		return nil, true, nil
	}
	su, _ := url.Parse(serverURL)
	var candidates []string
	if rm := ch["resource_metadata"]; rm != "" {
		candidates = append(candidates, rm)
	} else {
		root := su.Scheme + "://" + su.Host + "/.well-known/oauth-protected-resource"
		if p := strings.TrimSuffix(su.EscapedPath(), "/"); p != "" {
			candidates = append(candidates, root+p)
		}
		candidates = append(candidates, root)
	}
	var prm struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
	}
	found := false
	var lastErr error
	for _, c := range candidates {
		resp, b, err := mcpFetch(ctx, "GET", c, http.Header{"Accept": {"application/json"}}, nil, mcpMaxMetadata)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != 200 || json.Unmarshal(b, &prm) != nil {
			lastErr = fmt.Errorf("no resource metadata at %s (HTTP %d)", redactURL(c), resp.StatusCode)
			continue
		}
		found = true
		break
	}
	if !found {
		if status != 401 {
			return nil, false, fmt.Errorf("the server answered HTTP %d and doesn't say how to sign in", status)
		}
		return nil, false, fmt.Errorf("the server asks for a sign-in but doesn't say where (%v)", lastErr)
	}
	if !sameResource(prm.Resource, serverURL) {
		return nil, false, fmt.Errorf("the server's metadata names a different resource (%s): refused", cleanLabel(redactURL(prm.Resource), 120))
	}
	if len(prm.AuthorizationServers) == 0 {
		return nil, false, errors.New("the server's metadata names no authorization server")
	}
	info = &mcpAuthInfo{Resource: prm.Resource, ResourceScopes: prm.ScopesSupported, ChallengeScope: ch["scope"], at: time.Now()}
	for _, issuer := range prm.AuthorizationServers {
		as, err := fetchASMeta(ctx, issuer, fresh)
		if err != nil {
			lastErr = err
			continue
		}
		info.AS = *as
		mcpDiscovery.Lock()
		mcpDiscovery.byURL[serverURL] = info
		mcpDiscovery.Unlock()
		return info, false, nil
	}
	return nil, false, fmt.Errorf("no usable authorization server: %v", lastErr)
}

// asMetaURLs: where an issuer's metadata may be, in the spec's order.
func asMetaURLs(issuer string) ([]string, error) {
	u, err := checkMcpURL(issuer)
	if err != nil {
		return nil, err
	}
	if u.RawQuery != "" {
		return nil, errors.New("an issuer may not have a query")
	}
	base := u.Scheme + "://" + u.Host
	p := strings.TrimSuffix(u.EscapedPath(), "/")
	if p == "" {
		return []string{base + "/.well-known/oauth-authorization-server", base + "/.well-known/openid-configuration"}, nil
	}
	return []string{base + "/.well-known/oauth-authorization-server" + p, base + "/.well-known/openid-configuration" + p,
		base + p + "/.well-known/openid-configuration"}, nil
}

// fetchASMeta reads and validates an authorization server's metadata: its issuer identical to
// the one asked for, S256 offered, and every endpoint a URL the plane may reach.
func fetchASMeta(ctx context.Context, issuer string, fresh bool) (*asMeta, error) {
	if !fresh {
		mcpDiscovery.Lock()
		if m := mcpDiscovery.as[issuer]; m != nil && time.Since(mcpDiscovery.asAt[issuer]) < mcpMetaTTL {
			mcpDiscovery.Unlock()
			return m, nil
		}
		mcpDiscovery.Unlock()
	}
	urls, err := asMetaURLs(issuer)
	if err != nil {
		return nil, err
	}
	var lastErr error = errors.New("no metadata found")
	for _, mu := range urls {
		resp, b, err := mcpFetch(ctx, "GET", mu, http.Header{"Accept": {"application/json"}}, nil, mcpMaxMetadata)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != 200 {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		var m asMeta
		if err := json.Unmarshal(b, &m); err != nil {
			lastErr = errors.New("the metadata isn't JSON")
			continue
		}
		if m.Issuer != issuer {
			return nil, fmt.Errorf("the authorization server's metadata names another issuer: refused")
		}
		if !slices.Contains(m.CodeChallengeMethods, "S256") {
			return nil, errors.New("the authorization server doesn't offer PKCE with S256: refused")
		}
		if m.AuthorizationEP == "" || m.TokenEP == "" {
			return nil, errors.New("the authorization server's metadata lacks its endpoints")
		}
		for _, ep := range []string{m.AuthorizationEP, m.TokenEP, m.RegistrationEP, m.RevocationEP} {
			if ep == "" {
				continue
			}
			if _, err := checkMcpURL(ep); err != nil {
				return nil, fmt.Errorf("the authorization server names an endpoint the plane won't use: %v", err)
			}
		}
		mcpDiscovery.Lock()
		mcpDiscovery.as[issuer], mcpDiscovery.asAt[issuer] = &m, time.Now()
		mcpDiscovery.Unlock()
		return &m, nil
	}
	return nil, fmt.Errorf("couldn't read the authorization server's metadata: %v", lastErr)
}

// ---------- pending sign-ins ----------

type mcpPendingAuth struct {
	serverID, verifier, issuer, redirect, resource string
	scopes                                         []string
	issSupported                                   bool
	started                                        time.Time
	client                                         mcpClientReg // registered for this sign-in; saved when it completes
	priorClient                                    string       // the stored registration when it began
}

var mcpAuths = struct {
	sync.Mutex
	m map[string]*mcpPendingAuth // state -> sign-in
}{m: map[string]*mcpPendingAuth{}}

const (
	mcpAuthTTL               = 10 * time.Minute
	maxMcpAuths              = 16
	McpPreferredCallbackPort = 33418
)

// fixedCallbackPort: the callback is the one port a client ID registered for a fixed address
// was registered with (a pre-registered or user-given client, or Switchboard's metadata document).
func fixedCallbackPort(callback string) bool {
	u, _ := url.Parse(callback)
	return u != nil && u.Port() == strconv.Itoa(McpPreferredCallbackPort)
}

// errFixedCallbackPort: that port is taken, so the sign-in cannot come back to the address
// the client ID was registered for. The message must not contain "client ID": both apps read
// that substring as "this service needs a client ID" and switch to the client-ID dialog.
func errFixedCallbackPort() error {
	return fmt.Errorf("Port %d is in use: close what uses it and try again (this sign-in comes back only to http://127.0.0.1:%d/callback)", McpPreferredCallbackPort, McpPreferredCallbackPort)
}

// McpAuthStart is what the app needs to open the browser: the sign-in page, its state, the
// exact callback, and the scopes it will ask for (shown first).
type McpAuthStart struct {
	URL         string   `json:"url"`
	State       string   `json:"state"`
	CallbackURL string   `json:"callback_url"`
	Scopes      []string `json:"scopes"`
	Issuer      string   `json:"issuer"`
}

// errNeedClientID: the service offers no registration: the user enters a client id.
var errNeedClientID = errors.New("The service doesn't offer a way to register: enter a client ID")

// StartMcpAuth begins signing in to a server: discovery, a client registration, PKCE.
func (e *Engine) StartMcpAuth(ctx context.Context, serverID, callback string) (*McpAuthStart, error) {
	if err := validLoopbackCallback(callback); err != nil {
		return nil, err
	}
	srv, err := e.st.McpServer(serverID)
	if err != nil {
		return nil, err
	}
	if srv.Auth != "oauth" {
		return nil, errors.New("this server signs in with a key, not in the browser")
	}
	info, noAuth, err := discoverMcpAuth(ctx, srv.URL, true)
	if err != nil {
		return nil, err
	}
	if noAuth {
		return nil, errors.New("this server doesn't ask for a sign-in: add it without one")
	}
	client, err := e.mcpClientFor(ctx, srv, info, callback)
	if err != nil {
		return nil, err
	}
	scopes := strings.Fields(info.ChallengeScope)
	if len(scopes) == 0 {
		scopes = append(scopes, info.ResourceScopes...)
	}
	if (slices.Contains(info.ResourceScopes, "offline_access") || slices.Contains(info.AS.ScopesSupported, "offline_access")) && !slices.Contains(scopes, "offline_access") {
		scopes = append(scopes, "offline_access")
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	verifier := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	sb := make([]byte, 24)
	_, _ = rand.Read(sb)
	state := base64.RawURLEncoding.EncodeToString(sb)
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {client.ClientID},
		"redirect_uri":          {callback},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
		"resource":              {srv.URL},
	}
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	ep, _ := url.Parse(info.AS.AuthorizationEP)
	merged := ep.Query()
	for k, v := range q {
		merged[k] = v
	}
	ep.RawQuery = merged.Encode()
	mcpAuths.Lock()
	oldest := ""
	for s, a := range mcpAuths.m {
		if time.Since(a.started) > mcpAuthTTL {
			delete(mcpAuths.m, s)
		} else if oldest == "" || a.started.Before(mcpAuths.m[oldest].started) {
			oldest = s
		}
	}
	if len(mcpAuths.m) >= maxMcpAuths {
		delete(mcpAuths.m, oldest)
	}
	mcpAuths.m[state] = &mcpPendingAuth{serverID: srv.ID, verifier: verifier, issuer: info.AS.Issuer, redirect: callback, resource: srv.URL,
		scopes: scopes, issSupported: info.AS.IssSupported, started: time.Now(), client: *client, priorClient: srv.Client}
	mcpAuths.Unlock()
	if scopes == nil {
		scopes = []string{}
	}
	return &McpAuthStart{URL: ep.String(), State: state, CallbackURL: callback, Scopes: scopes, Issuer: info.AS.Issuer}, nil
}

// CancelMcpAuth forgets a sign-in the user gave up on.
func (e *Engine) CancelMcpAuth(state string) {
	mcpAuths.Lock()
	delete(mcpAuths.m, state)
	mcpAuths.Unlock()
}

// mcpClientFor is the client to sign in with: the stored one when it still fits (same issuer;
// a DCR client for this exact callback), else a new registration, else Switchboard's client
// ID metadata document when the service offers one and no registration. A pre-registered or
// user-given client whose issuer changed is an error, not reused; a stored CIMD client keeps
// its fixed callback and is stamped again from the document's current address, which
// SB_MCP_CLIENT_METADATA_URL may have moved. Nothing is stored here: the client is saved with
// the tokens when the sign-in completes, so one that is abandoned never replaces the client
// the current sign-in's refresh token belongs to.
func (e *Engine) mcpClientFor(ctx context.Context, srv *store.McpServer, info *mcpAuthInfo, callback string) (*mcpClientReg, error) {
	c := readClient(srv)
	if c.ClientID != "" && c.Issuer != "" && c.Issuer != info.AS.Issuer {
		if c.How != "dcr" && c.How != "cimd" { // (a metadata document serves every service: stamped again)
			return nil, fmt.Errorf("the service's sign-in server changed (now %s): enter the client ID again for it", cleanLabel(info.AS.Issuer, 100))
		}
		c = mcpClientReg{} // registered with another server: register again
	}
	if c.ClientID != "" && c.How != "dcr" {
		if !fixedCallbackPort(callback) {
			return nil, errFixedCallbackPort()
		}
		c.Issuer, c.RedirectURI = info.AS.Issuer, callback
		if c.How == "cimd" {
			c.ClientID = mcpClientMetadataURL() // the document may have moved: stamp its current address
		}
		return &c, nil
	}
	if c.ClientID != "" && c.How == "dcr" && c.RedirectURI == callback {
		return &c, nil
	}
	if info.AS.RegistrationEP == "" {
		// (CIMD only when the service says it supports it: a URL client ID anywhere else
		// would just be refused. The spec prefers a metadata document over registration;
		// Switchboard registers where it can, so services it knows work that way — Jira,
		// Linear — are untouched.)
		if !info.AS.CIMDSupported {
			return nil, errNeedClientID
		}
		if !fixedCallbackPort(callback) {
			return nil, errFixedCallbackPort()
		}
		return &mcpClientReg{ClientID: mcpClientMetadataURL(), How: "cimd", Issuer: info.AS.Issuer, RedirectURI: callback}, nil
	}
	reg, status, err := registerMcpClient(ctx, info.AS.RegistrationEP, callback, true)
	if err == nil && refusedBrand(status, reg) {
		// (a server that checks logo_uri, while the address isn't public yet, or that doesn't
		// take client_uri: registered without them rather than not at all)
		reg, status, err = registerMcpClient(ctx, info.AS.RegistrationEP, callback, false)
	}
	if err != nil {
		return nil, fmt.Errorf("couldn't register Switchboard with the service: %v", err)
	}
	if status/100 != 2 || reg.ClientID == "" {
		why := cleanLabel(reg.Description, 200)
		if why == "" {
			why = cleanLabel(reg.Error, 100)
		}
		if why == "" {
			why = fmt.Sprintf("HTTP %d", status)
		}
		return nil, fmt.Errorf("the service refused to register Switchboard (%s): enter a client ID instead", why)
	}
	method := reg.AuthMethod
	if method == "" {
		method = "none"
		if reg.ClientSecret != "" {
			method = "client_secret_basic"
		}
	}
	c = mcpClientReg{ClientID: reg.ClientID, Secret: reg.ClientSecret, AuthMethod: method, RedirectURI: callback, How: "dcr", Issuer: info.AS.Issuer}
	return &c, nil
}

// SwitchboardBrand is what Switchboard tells an authorization server about itself when it
// registers (RFC 7591 logo_uri and client_uri), so a sign-in or consent page can show its
// logo and link to it: the logo's public PNG, served from the Switchboard website (the
// switchboard-website repo, logo.png — the same address as the metadata document's logo_uri),
// and the core repository.
var SwitchboardBrand = struct{ LogoURI, ClientURI string }{
	LogoURI:   "https://switchboard.beyond-reality.studio/logo.png",
	ClientURI: "https://github.com/Sh1d0w/switchboard-core",
}

// mcpDefaultClientMetadataURL is where Switchboard's client ID metadata document (CIMD,
// draft-ietf-oauth-client-id-metadata-document) lives: the Switchboard website serves it
// (switchboard-website repo, oauth/client-metadata.json — keep its client_id equal to this
// address, exactly) as application/json. Its address is the client ID: an authorization
// server that offers no registration fetches the document at sign-in time and reads the
// client's details from it.
const mcpDefaultClientMetadataURL = "https://switchboard.beyond-reality.studio/oauth/client-metadata.json"

// mcpMetadataURLWarned: an unusable override is announced once, not at every sign-in.
var mcpMetadataURLWarned sync.Once

// mcpClientMetadataURL: the document's address, or SB_MCP_CLIENT_METADATA_URL for a plane
// that serves its own copy (the copy's client_id must be its own address, exactly). An
// override that is not a usable Client Identifier URL is announced loudly and the default
// is used instead, so a typo cannot become a client ID the service refuses.
func mcpClientMetadataURL() string {
	if v := strings.TrimSpace(os.Getenv("SB_MCP_CLIENT_METADATA_URL")); v != "" {
		if u, err := url.Parse(v); err == nil && u.Scheme == "https" && u.Host != "" && u.Path != "" && u.Path != "/" && u.RawQuery == "" && u.Fragment == "" {
			return v
		}
		mcpMetadataURLWarned.Do(func() {
			log.Printf("!!! SB_MCP_CLIENT_METADATA_URL (%q) is not a usable address: it must be https, with a path to the document and without a query or fragment. The default document is used instead !!!", strings.TrimSpace(os.Getenv("SB_MCP_CLIENT_METADATA_URL")))
		})
	}
	return mcpDefaultClientMetadataURL
}

// mcpRegistration is a registration endpoint's answer (RFC 7591), or its error.
type mcpRegistration struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	AuthMethod   string `json:"token_endpoint_auth_method"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
}

// registerMcpClient registers Switchboard as a public native client for callback at the
// endpoint ep (dynamic client registration), with its logo and address when brand is set.
func registerMcpClient(ctx context.Context, ep, callback string, brand bool) (mcpRegistration, int, error) {
	meta := map[string]any{
		"client_name": "Switchboard", "application_type": "native", "redirect_uris": []string{callback},
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	if brand {
		meta["logo_uri"], meta["client_uri"] = SwitchboardBrand.LogoURI, SwitchboardBrand.ClientURI
	}
	body, _ := json.Marshal(meta)
	var reg mcpRegistration
	resp, b, err := mcpFetch(ctx, "POST", ep, http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}}, body, mcpMaxMetadata)
	if err != nil {
		return reg, 0, err
	}
	_ = json.Unmarshal(b, &reg)
	return reg, resp.StatusCode, nil
}

// refusedBrand: a registration refused for its metadata (invalid_client_metadata), or a
// refusal (4xx) that names the logo or the client's address: tried once more without them.
func refusedBrand(status int, reg mcpRegistration) bool {
	if status/100 != 4 {
		return false
	}
	if reg.Error == "invalid_client_metadata" {
		return true
	}
	why := strings.ToLower(reg.Error + " " + reg.Description)
	return strings.Contains(why, "logo") || strings.Contains(why, "client_uri")
}

// McpAuthReturn is what the browser brought back: from the app's listener, or a pasted address.
type McpAuthReturn struct {
	State    string `json:"state"`
	Code     string `json:"code"`
	Iss      string `json:"iss"`
	Error    string `json:"error"`
	Redirect string `json:"redirect"` // the address the browser ended on (pasted)
	HasIss   bool   `json:"-"`
}

// parseMcpRedirect reads code, state, iss and error from a pasted address.
func parseMcpRedirect(raw string) (McpAuthReturn, error) {
	var r McpAuthReturn
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return r, errors.New("that doesn't look like the address the browser ended on (it has ?code=… in it)")
	}
	q := u.Query()
	// a code in the fragment too: query params win, the fragment fills in the rest
	if f := strings.TrimPrefix(u.Fragment, "?"); f != "" {
		for _, part := range strings.Split(f, "&") {
			kv := strings.SplitN(part, "=", 2)
			if len(kv) != 2 {
				continue
			}
			key, _ := url.QueryUnescape(kv[0])
			val, _ := url.QueryUnescape(kv[1])
			if q.Get(key) == "" {
				q[key] = []string{val}
			}
		}
	}
	if len(q) == 0 {
		return r, errors.New("that doesn't look like the address the browser ended on (it has ?code=… in it)")
	}
	r.State, r.Code, r.Error = q.Get("state"), q.Get("code"), q.Get("error")
	r.Iss, r.HasIss = q.Get("iss"), q.Has("iss")
	return r, nil
}

// CompleteMcpAuth finishes a sign-in: the state is used up, the issuer checked (RFC 9207),
// the code exchanged for tokens with the verifier, the tokens sealed, and the tool list read.
func (e *Engine) CompleteMcpAuth(ctx context.Context, in McpAuthReturn) (*store.McpServer, error) {
	if in.Redirect != "" {
		state := in.State
		r, err := parseMcpRedirect(in.Redirect)
		if err != nil {
			return nil, err
		}
		if state != "" && r.State != state {
			return nil, errors.New("that address belongs to another sign-in")
		}
		in = r
	} else if in.Iss != "" {
		in.HasIss = true // (the API says so when it was present but empty)
	}
	mcpAuths.Lock()
	a, ok := mcpAuths.m[in.State]
	delete(mcpAuths.m, in.State)
	mcpAuths.Unlock()
	if in.State == "" || !ok || time.Since(a.started) > mcpAuthTTL {
		return nil, errors.New("this sign-in expired or was already used; sign in again")
	}
	// RFC 9207: iss compared byte for byte; required when the server says it sends one. On a
	// mismatch nothing from the response is shown or acted on.
	if in.HasIss && in.Iss != a.issuer {
		return nil, errors.New("the sign-in came back from an unexpected server and was refused; sign in again")
	}
	if !in.HasIss && a.issSupported {
		return nil, errors.New("the sign-in came back without its issuer and was refused; sign in again")
	}
	if in.Error != "" {
		return nil, fmt.Errorf("the service didn't sign you in (%s)", cleanLabel(in.Error, 100))
	}
	if !validCode(in.Code) {
		return nil, errors.New("the service didn't send back a usable code; sign in again")
	}
	srv, err := e.st.McpServer(a.serverID)
	if err != nil {
		return nil, err
	}
	if srv.URL != a.resource {
		return nil, errors.New("the server's address changed during the sign-in; sign in again")
	}
	if srv.Client != a.priorClient {
		return nil, errors.New("the server's registration changed during the sign-in; sign in again")
	}
	client := a.client
	if client.ClientID == "" || client.Issuer != a.issuer {
		return nil, errors.New("the server's registration changed during the sign-in; sign in again")
	}
	as, err := fetchASMeta(ctx, a.issuer, false)
	if err != nil {
		return nil, err
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {in.Code}, "code_verifier": {a.verifier},
		"redirect_uri": {a.redirect}, "resource": {a.resource}}
	tok, err := tokenRequest(ctx, as, client, form)
	if err != nil {
		return nil, err
	}
	if tok.AccessToken == "" {
		return nil, errors.New("the service sent no access token")
	}
	cred := mcpCred{Access: tok.AccessToken, Refresh: tok.RefreshToken, TokenType: tok.TokenType}
	if tok.ExpiresIn > 0 {
		cred.Expires = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).UnixMilli()
	}
	scope := tok.Scope
	if scope == "" {
		scope = strings.Join(a.scopes, " ")
	}
	forgetPeer(srv.ID)
	l := e.lock("mcp:" + srv.ID) // (not while a refresh, a change of address or a disconnect is under way)
	l.Lock()
	srv, err = e.st.UpdateMcpServer(srv.ID, func(x *store.McpServer) error {
		if x.URL != a.resource || x.Client != a.priorClient {
			return errors.New("the server changed during the sign-in; sign in again")
		}
		x.Client, x.Credential, x.Issuer, x.Scope = jsonString(client), jsonString(cred), a.issuer, cleanLabel(scope, 1000)
		x.Status, x.StatusDetail, x.LastRefresh = "connected", "", time.Now().UnixMilli()
		return nil
	})
	l.Unlock()
	if err != nil {
		return nil, err
	}
	e.mcpConnected(ctx, srv)
	return e.st.McpServer(srv.ID)
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
}

// oauthError is the token endpoint's refusal ("invalid_grant" means: sign in again).
type oauthError struct {
	Code, Description string
	Status            int
}

func (e *oauthError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("the sign-in service answered HTTP %d", e.Status)
	}
	s := "the sign-in service refused: " + cleanLabel(e.Code, 60)
	if e.Description != "" {
		s += " (" + cleanLabel(e.Description, 200) + ")"
	}
	return s
}

// tokenRequest POSTs to the issuer's token endpoint, with the client's credentials (the
// secret only ever goes there and to its revocation endpoint).
func tokenRequest(ctx context.Context, as *asMeta, c mcpClientReg, form url.Values) (*tokenResponse, error) {
	form.Set("client_id", c.ClientID)
	h := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Accept": {"application/json"}}
	if c.Secret != "" {
		if c.AuthMethod == "client_secret_post" {
			form.Set("client_secret", c.Secret)
		} else {
			h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(c.ClientID)+":"+url.QueryEscape(c.Secret))))
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, b, err := mcpFetch(ctx, "POST", as.TokenEP, h, []byte(form.Encode()), mcpMaxMetadata)
	if err != nil {
		return nil, err
	}
	var t tokenResponse
	_ = json.Unmarshal(b, &t)
	if resp.StatusCode/100 != 2 || t.Error != "" {
		return nil, &oauthError{Code: t.Error, Description: t.Description, Status: resp.StatusCode}
	}
	return &t, nil
}

// ---------- using and renewing the credential ----------

// errNeedsAuth: the server needs the user to sign in again (or its key was refused).
type errNeedsAuth struct{ name string }

func (e errNeedsAuth) Error() string {
	return fmt.Sprintf("%s needs the user to sign in again (Settings → Connections). Carry on without it, or ask the user.", e.name)
}

// errSignInUnreachable: the refresh couldn't reach the authorization server (it stays
// connected; the next call tries again).
var errSignInUnreachable = errors.New("couldn't reach the sign-in service; try again shortly")

// mcpAuthFor returns what signs a request to srv: the header, sent only when the request goes
// to the server's exact URL. For OAuth it renews the access token first when it's about to
// expire (or failed: the token that got a 401).
func (e *Engine) mcpAuthFor(ctx context.Context, srv *store.McpServer, failed string) (func(http.Header), string, error) {
	switch srv.Auth {
	case "none":
		return nil, "", nil
	case "header":
		c := readCred(srv)
		if c.Value == "" {
			return nil, "", errNeedsAuth{srv.Name}
		}
		name, val := c.Header, c.Value
		if name == "" {
			name = "Authorization"
		}
		switch c.Scheme {
		case "bearer":
			val = "Bearer " + val
		case "basic":
			val = "Basic " + base64.StdEncoding.EncodeToString([]byte(val))
		}
		return onlyTo(srv.URL, name, val), val, nil
	}
	c := readCred(srv)
	if srv.Status == "needs_auth" || c.Access == "" {
		return nil, "", errNeedsAuth{srv.Name}
	}
	if srv.Status != "connected" && srv.Status != "error" { // (new: being signed in, or just changed)
		return nil, "", fmt.Errorf("%s isn't signed in", srv.Name)
	}
	tok := c.Access
	if failed != "" || (c.Expires > 0 && time.Now().UnixMilli() > c.Expires-60_000) {
		var err error
		if tok, err = e.mcpRefresh(ctx, srv.ID, failed, false); err != nil {
			return nil, "", err
		}
	}
	return onlyTo(srv.URL, "Authorization", "Bearer "+tok), tok, nil
}

// onlyTo signs requests with the header, and is only ever handed to requests for that exact
// URL (postRPC sends to rq.url, which is the server's stored URL; no redirects are followed).
func onlyTo(serverURL, name, value string) func(http.Header) {
	return func(h http.Header) { h.Set(name, value) }
}

// mcpRefreshWaits: the pauses before a refresh is tried again, the last only in the background
// (the weekly keep-alive). Tests shorten them.
var mcpRefreshWaits = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second}

// mcpRefresh renews a server's access token, once at a time per server: a caller that waited
// for another's refresh uses its result. The rotated refresh token is sealed before the new
// access token is used. invalid_grant, or no refresh token, means signing in again; network
// trouble and 5xx are retried, and the server stays connected. background: the weekly
// keep-alive (longer retries).
func (e *Engine) mcpRefresh(ctx context.Context, id, failed string, background bool) (string, error) {
	// its own time: a rotated refresh token the issuer already sent must not be lost because
	// the call that asked for it was cancelled
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()
	l := e.lock("mcp:" + id)
	l.Lock()
	defer l.Unlock()
	srv, err := e.st.McpServer(id)
	if err != nil {
		return "", err
	}
	c := readCred(srv)
	if srv.Status == "needs_auth" {
		return "", errNeedsAuth{srv.Name}
	}
	if failed != "" && c.Access != "" && c.Access != failed { // someone else renewed it meanwhile
		return c.Access, nil
	}
	if failed == "" && !background && c.Access != "" && (c.Expires == 0 || time.Now().UnixMilli() <= c.Expires-60_000) {
		return c.Access, nil
	}
	if c.Refresh == "" {
		if failed != "" || c.Access == "" || (c.Expires > 0 && time.Now().UnixMilli() > c.Expires) {
			e.mcpNeedsAuth(srv.ID, "The sign-in expired")
			return "", errNeedsAuth{srv.Name}
		}
		return c.Access, nil
	}
	client := readClient(srv)
	if client.ClientID == "" || client.Issuer != srv.Issuer { // its secret goes to its own issuer only
		e.mcpNeedsAuth(srv.ID, "The sign-in's registration changed")
		return "", errNeedsAuth{srv.Name}
	}
	waits := mcpRefreshWaits[:len(mcpRefreshWaits)-1]
	if background {
		waits = mcpRefreshWaits
	}
	var tok *tokenResponse
	for attempt := 0; ; attempt++ {
		var as *asMeta
		as, err = fetchASMeta(ctx, srv.Issuer, attempt > 0)
		if err == nil {
			tok, err = tokenRequest(ctx, as, client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {c.Refresh}, "resource": {srv.URL}})
		}
		if err == nil {
			break
		}
		var oe *oauthError // only a definite refusal means signing in again; anything else is retried
		if errors.As(err, &oe) && (oe.Code == "invalid_grant" || oe.Code == "invalid_client" || oe.Code == "unauthorized_client") {
			e.mcpNeedsAuth(srv.ID, "The sign-in expired or was revoked")
			return "", errNeedsAuth{srv.Name}
		}
		if attempt >= len(waits) {
			return "", errSignInUnreachable
		}
		select {
		case <-time.After(waits[attempt]):
		case <-ctx.Done():
			return "", errSignInUnreachable
		}
	}
	if tok.AccessToken == "" {
		e.mcpNeedsAuth(srv.ID, "The sign-in service sent no new token")
		return "", errNeedsAuth{srv.Name}
	}
	nc := mcpCred{Access: tok.AccessToken, Refresh: c.Refresh, TokenType: tok.TokenType}
	if tok.RefreshToken != "" {
		nc.Refresh = tok.RefreshToken // rotated: saved before the new access token is used
	}
	if tok.ExpiresIn > 0 {
		nc.Expires = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).UnixMilli()
	}
	if _, err := e.st.UpdateMcpServer(id, func(x *store.McpServer) error {
		// (the lock keeps address changes and disconnects out; this is a last guard)
		if x.URL != srv.URL || x.Issuer != srv.Issuer || readCred(x).Refresh != c.Refresh {
			return errors.New("the sign-in changed meanwhile")
		}
		x.Credential, x.LastRefresh = jsonString(nc), time.Now().UnixMilli()
		if tok.Scope != "" {
			x.Scope = cleanLabel(tok.Scope, 1000)
		}
		return nil
	}); err != nil {
		return "", err
	}
	return nc.Access, nil
}

// mcpNeedsAuth marks a server as needing the user, with one inbox item per project whose
// agents get it (none twice), and tells the apps.
func (e *Engine) mcpNeedsAuth(id, reason string) {
	srv, err := e.st.UpdateMcpServer(id, func(x *store.McpServer) error {
		x.Status, x.StatusDetail = "needs_auth", cleanLabel(reason, 200)
		return nil
	})
	if err != nil {
		return
	}
	forgetPeer(id)
	using, _ := e.mcpUse().users(srv)
	for _, pid := range using {
		if e.st.PendingMcpAuth(pid, id) != "" {
			continue
		}
		body := jsonString(map[string]string{"action": "mcp_auth", "server_id": id, "server_name": srv.Name, "reason": srv.StatusDetail})
		it := &store.InboxItem{ProjectID: pid, Kind: "mcp_auth", Body: body}
		if e.st.PutInbox(it) == nil {
			e.Emit(pid, "", "mcp_auth", map[string]string{"id": it.ID, "server_id": id, "server_name": srv.Name, "reason": srv.StatusDetail}, false)
		}
	}
	e.emitMcpChanged(srv)
}

// mcpRevoke tells the authorization server to forget the tokens (refresh first, then
// access), best effort.
func (e *Engine) mcpRevoke(ctx context.Context, srv *store.McpServer) {
	if srv.Auth != "oauth" || srv.Issuer == "" {
		return
	}
	c, client := readCred(srv), readClient(srv)
	if c.Access == "" && c.Refresh == "" || client.Issuer != srv.Issuer {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	as, err := fetchASMeta(ctx, srv.Issuer, false)
	if err != nil || as.RevocationEP == "" {
		return
	}
	for _, t := range []struct{ tok, hint string }{{c.Refresh, "refresh_token"}, {c.Access, "access_token"}} {
		if t.tok == "" {
			continue
		}
		form := url.Values{"token": {t.tok}, "token_type_hint": {t.hint}, "client_id": {client.ClientID}}
		h := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
		if client.Secret != "" {
			if client.AuthMethod == "client_secret_post" {
				form.Set("client_secret", client.Secret)
			} else {
				h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(client.ClientID)+":"+url.QueryEscape(client.Secret))))
			}
		}
		_, _, _ = mcpFetch(ctx, "POST", as.RevocationEP, h, []byte(form.Encode()), 64<<10)
	}
}

// RunMcpKeepAlive renews, once a week, the sign-ins of servers some project uses, so
// refresh tokens that expire when idle survive a monthly automation.
func (e *Engine) RunMcpKeepAlive(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		e.mcpKeepAlive(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (e *Engine) mcpKeepAlive(ctx context.Context, now time.Time) {
	srvs, err := e.st.McpServers()
	if err != nil {
		return
	}
	use := e.mcpUse()
	for _, s := range srvs {
		using, _ := use.users(&s)
		if s.Auth != "oauth" || s.Status != "connected" || len(using) == 0 || readCred(&s).Refresh == "" ||
			now.Sub(time.UnixMilli(s.LastRefresh)) < 7*24*time.Hour {
			continue
		}
		_, _ = e.mcpRefresh(ctx, s.ID, "", true)
	}
}
