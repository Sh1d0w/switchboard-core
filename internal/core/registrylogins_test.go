package core

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// registryCommands takes the "registry_logins" commands queued for a machine (acknowledged,
// as its poll would): the sets they carry.
func registryCommands(t *testing.T, e *Engine, machineID string) []map[string]chatvm.RegistryLoginSet {
	t.Helper()
	c := e.conn(machineID)
	var out []map[string]chatvm.RegistryLoginSet
	for _, cmd := range c.take() {
		c.ack([]string{cmd.ID})
		if cmd.Type != "registry_logins" {
			continue
		}
		var p struct {
			Sets map[string]chatvm.RegistryLoginSet `json:"sets"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil || p.Sets == nil {
			t.Fatalf("payload: %v %s", err, cmd.Payload)
		}
		out = append(out, p.Sets)
	}
	return out
}

// lost drops what is queued for a machine: commands that expired before it polled again.
func lost(e *Engine, machineID string) {
	c := e.conn(machineID)
	c.mu.Lock()
	c.queue = nil
	c.mu.Unlock()
}

func strconvQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

// A project's registry logins go to the machines that run its chats with Docker, as the
// whole set each machine should hold, and only to machines whose agent takes them (its
// capability, and its polls report what it holds). Each change is sent at once; a machine
// that was away when a login or its project was removed (the command expired) gets the set
// without it when it's back; one with Docker switched off loses them.
func TestRegistryLoginDelivery(t *testing.T) {
	e := newTestEngine(t)
	w1, _, err := e.st.CreateMachine("w1", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := e.st.CreateMachine("old", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	quiet, _, err := e.st.CreateMachine("quiet", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	p, other := &store.Project{Name: "reg"}, &store.Project{Name: "other"}
	for _, x := range []*store.Project{p, other} {
		if err := e.st.CreateProject(x); err != nil {
			t.Fatal(err)
		}
	}
	chat := func(project, machine string) *store.Thread {
		th := &store.Thread{ProjectID: project, Kind: "chat", Title: "c"}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		e.mu.Lock()
		e.rts[th.ID] = &threadRT{id: th.ID, machine: machine}
		e.mu.Unlock()
		return th
	}
	th := chat(p.ID, w1.ID)
	chat(other.ID, w1.ID)
	chat(p.ID, old.ID)
	chat(p.ID, quiet.ID)
	e.capabilityChanged(w1.ID, Capability{Docker: &DockerCapability{Tier: chatvm.TierVM, RegistryLogins: true}})
	e.capabilityChanged(quiet.ID, Capability{Docker: &DockerCapability{Tier: chatvm.TierVM, RegistryLogins: true}})
	e.capabilityChanged(old.ID, Capability{Docker: &DockerCapability{Tier: chatvm.TierVM}}) // (an older agent's report)

	host, err := e.SetRegistryLogin(p.ID, "GCR.io:443", "_json_key", "pw-one")
	if err != nil || host != "gcr.io" {
		t.Fatalf("set: %q %v", host, err)
	}
	if got := registryCommands(t, e, w1.ID); len(got) != 0 {
		t.Fatalf("sent before its agent said what it holds: %v", got)
	}
	e.registryReported(w1.ID, map[string]int64{})
	got := registryCommands(t, e, w1.ID)
	g1 := e.st.RegistryGen(p.ID)
	if len(got) != 1 || len(got[0]) != 1 || got[0][p.ID].Gen != g1 || g1 == 0 {
		t.Fatalf("the set: %+v (generation %d)", got, g1)
	}
	if ls := got[0][p.ID].Logins; len(ls) != 1 || ls[0] != (chatvm.RegistryLogin{Host: "gcr.io", Username: "_json_key", Password: "pw-one"}) {
		t.Fatalf("logins: %+v", ls)
	}
	e.registryReported(w1.ID, map[string]int64{}) // (on its way: not again)
	if got := registryCommands(t, e, w1.ID); len(got) != 0 {
		t.Fatalf("sent again while on its way: %v", got)
	}
	e.regLogins.mu.Lock() // (its command expired unseen: sent again after registryResend)
	e.regLogins.machines[w1.ID].sentAt = time.Now().Add(-registryResend - time.Second)
	e.regLogins.mu.Unlock()
	e.registryReported(w1.ID, map[string]int64{})
	if got := registryCommands(t, e, w1.ID); len(got) != 1 || got[0][p.ID].Gen != g1 {
		t.Fatalf("not sent again after %v: %v", registryResend, got)
	}
	e.registryReported(w1.ID, map[string]int64{p.ID: g1})
	if got := registryCommands(t, e, w1.ID); len(got) != 0 {
		t.Fatalf("sent to a machine in step: %v", got)
	}
	// never to an older agent, nor to one whose polls don't say what it holds
	e.registryReported(old.ID, map[string]int64{})
	e.registryReported(quiet.ID, nil)
	if a, b := registryCommands(t, e, old.ID), registryCommands(t, e, quiet.ID); len(a)+len(b) != 0 {
		t.Fatalf("sent to an older machine: %v %v", a, b)
	}
	ms, err := e.Machines()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		want := m.ID != old.ID
		if d := m.Capability.Docker; d == nil || d.RegistryLogins != want {
			t.Errorf("%s: registry_logins %+v, want %v", m.Name, d, want)
		}
	}

	// a second login: the whole set, at once
	if _, err := e.SetRegistryLogin(p.ID, "ghcr.io", "bot", "pw-two"); err != nil {
		t.Fatal(err)
	}
	got = registryCommands(t, e, w1.ID)
	g2 := e.st.RegistryGen(p.ID)
	if len(got) != 1 || got[0][p.ID].Gen != g2 || g2 <= g1 || len(got[0][p.ID].Logins) != 2 {
		t.Fatalf("after a second login: %+v", got)
	}
	e.registryReported(w1.ID, map[string]int64{p.ID: g2})

	// away: the removal's command expires; back (its agent kept what it held), it gets the set
	// without it
	if err := e.RemoveRegistryLogin(p.ID, "gcr.io"); err != nil {
		t.Fatal(err)
	}
	lost(e, w1.ID)
	g3 := e.st.RegistryGen(p.ID)
	e.registryHello(w1.ID)
	e.registryReported(w1.ID, map[string]int64{p.ID: g2})
	got = registryCommands(t, e, w1.ID)
	if len(got) != 1 || got[0][p.ID].Gen != g3 || len(got[0][p.ID].Logins) != 1 || got[0][p.ID].Logins[0].Host != "ghcr.io" {
		t.Fatalf("back after a removal: %+v", got)
	}
	e.registryReported(w1.ID, map[string]int64{p.ID: g3})
	// a restarted agent holds nothing: the set again, once its own poll says it takes logins
	// (not before: it may be an older build than the one that polled last)
	e.registryHello(w1.ID)
	e.syncRegistryLogins(w1.ID)
	if got := registryCommands(t, e, w1.ID); len(got) != 0 {
		t.Fatalf("sent to a restarted agent before its first poll: %+v", got)
	}
	e.registryReported(w1.ID, map[string]int64{})
	if got := registryCommands(t, e, w1.ID); len(got) != 1 || got[0][p.ID].Gen != g3 {
		t.Fatalf("a restarted agent: %+v", got)
	}
	e.registryReported(w1.ID, map[string]int64{p.ID: g3})

	// Docker switched off for the project: its logins leave; on again: back
	p.Docker = "off"
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	e.syncAllRegistryLogins()
	if got := registryCommands(t, e, w1.ID); len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("Docker off: %+v", got)
	}
	e.registryReported(w1.ID, map[string]int64{})
	p.Docker = ""
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	e.syncAllRegistryLogins()
	if got := registryCommands(t, e, w1.ID); len(got) != 1 || got[0][p.ID].Gen != g3 {
		t.Fatalf("Docker on again: %+v", got)
	}
	e.registryReported(w1.ID, map[string]int64{p.ID: g3})

	// the machine goes over to Docker without a VM (or loses Docker): its cache uses no logins,
	// so it holds none; with VMs again: back
	for _, tier := range []string{chatvm.TierCompose, chatvm.TierNone} {
		e.capabilityChanged(w1.ID, Capability{Docker: &DockerCapability{Tier: tier, RegistryLogins: true}})
		e.registryReported(w1.ID, map[string]int64{p.ID: g3})
		if got := registryCommands(t, e, w1.ID); len(got) != 1 || len(got[0]) != 0 {
			t.Fatalf("tier %s: %+v", tier, got)
		}
		e.registryReported(w1.ID, map[string]int64{})
		if got := registryCommands(t, e, w1.ID); len(got) != 0 {
			t.Fatalf("tier %s, holding none: %+v", tier, got)
		}
		e.capabilityChanged(w1.ID, Capability{Docker: &DockerCapability{Tier: chatvm.TierVM, RegistryLogins: true}})
		e.registryReported(w1.ID, map[string]int64{})
		if got := registryCommands(t, e, w1.ID); len(got) != 1 || got[0][p.ID].Gen != g3 {
			t.Fatalf("VMs again after %s: %+v", tier, got)
		}
		e.registryReported(w1.ID, map[string]int64{p.ID: g3})
	}

	// the chat goes from the machine: so do its project's logins
	e.mu.Lock()
	delete(e.rts, th.ID)
	e.mu.Unlock()
	e.registryReported(w1.ID, map[string]int64{p.ID: g3})
	if got := registryCommands(t, e, w1.ID); len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("no chat of the project left: %+v", got)
	}
	e.registryReported(w1.ID, map[string]int64{})
	th = chat(p.ID, w1.ID)
	e.registryReported(w1.ID, map[string]int64{})
	if got := registryCommands(t, e, w1.ID); len(got) != 1 || got[0][p.ID].Gen != g3 {
		t.Fatalf("a chat again: %+v", got)
	}
	e.registryReported(w1.ID, map[string]int64{p.ID: g3})

	// the project removed while the machine was away
	e.mu.Lock()
	delete(e.rts, th.ID)
	e.mu.Unlock()
	if _, err := e.st.DeleteProject(p.ID); err != nil {
		t.Fatal(err)
	}
	e.RegistryLoginsChanged(p.ID)
	lost(e, w1.ID)
	e.registryHello(w1.ID)
	e.registryReported(w1.ID, map[string]int64{p.ID: g3})
	if got := registryCommands(t, e, w1.ID); len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("back after the project's removal: %+v", got)
	}
	if e.st.RegistryGen(p.ID) != 0 {
		t.Fatal("the removed project's generation was kept")
	}
}

// This server's own image cache holds the logins of the projects whose chats run here with
// Docker, set at once.
func TestRegistryLoginsLocal(t *testing.T) {
	e := newTestEngine(t)
	fakeVMs(t, e)
	p := &store.Project{Name: "local"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Title: "c"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.rts[th.ID] = &threadRT{id: th.ID, machine: store.LocalMachine}
	e.mu.Unlock()
	if _, err := e.SetRegistryLogin(p.ID, "docker.io", "me", "dckr-token"); err != nil {
		t.Fatal(err)
	}
	if got, want := e.vms.RegistryGens(), map[string]int64{p.ID: e.st.RegistryGen(p.ID)}; !maps.Equal(got, want) {
		t.Fatalf("held %v, want %v", got, want)
	}
	if err := e.RemoveRegistryLogin(p.ID, "registry-1.docker.io"); err != nil { // (Docker Hub's other name: the same registry)
		t.Fatal(err)
	}
	if got := e.vms.RegistryGens(); len(got) != 0 {
		t.Fatalf("held after the removal: %v", got)
	}
	if ls := e.RegistryLogins(p.ID); len(ls) != 0 {
		t.Fatalf("listed: %+v", ls)
	}
	// Docker without a VM on this server: its cache uses no logins, and holds none
	if _, err := e.SetRegistryLogin(p.ID, "ghcr.io", "me", "ghcr-token"); err != nil || len(e.vms.RegistryGens()) != 1 {
		t.Fatalf("set again: %v, held %v", err, e.vms.RegistryGens())
	}
	restore := chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierCompose})
	e.capabilityChanged(store.LocalMachine, toCapability(e.vms.Recheck()))
	eventually(t, "the logins leave with the VMs", func() bool { return len(e.vms.RegistryGens()) == 0 })
	restore()
	e.capabilityChanged(store.LocalMachine, toCapability(e.vms.Recheck()))
	eventually(t, "and are back with them", func() bool { return len(e.vms.RegistryGens()) == 1 })
}

// A registry login never reaches a chat: not its environment, its start hook, an image
// build or anything its start sends a machine; its password is masked like any secret; a
// bad one is refused.
func TestRegistryLoginsNotInChats(t *testing.T) {
	e := newTestEngine(t)
	c := chatOn(t, e, KindCompatible, "http://127.0.0.1:1/v1", "")
	th := &store.Thread{ProjectID: c.ProjectID, Kind: "chat", ModelID: c.ModelID}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	p, err := e.st.Project(th.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	for scope, v := range map[string]string{"chat": "chat-value-1", "start": "start-value-1", "build": "build-value-1"} {
		if err := e.st.PutSecret(p.ID, strings.ToUpper(scope)+"_SECRET", v, scope); err != nil {
			t.Fatal(err)
		}
	}
	const pw = "registry-password-123"
	if _, err := e.SetRegistryLogin(p.ID, "gcr.io", "_json_key", pw); err != nil {
		t.Fatal(err)
	}
	spec, err := e.chatSpec(context.Background(), th, p)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(spec)
	if strings.Contains(string(b), pw) || strings.Contains(string(b), store.RegistryLoginPrefix+"gcr.io") {
		t.Fatalf("the start carries the registry login: %s", b)
	}
	if !strings.Contains(strings.Join(spec.Env, "\n"), "CHAT_SECRET=chat-value-1") || spec.StartSecrets["START_SECRET"] != "start-value-1" ||
		spec.Image.BuildSecrets["BUILD_SECRET"] != "build-value-1" || len(spec.StartSecrets) != 1 || len(spec.Image.BuildSecrets) != 1 {
		t.Fatalf("the other secrets: %v %v %v", spec.Env, spec.StartSecrets, spec.Image.BuildSecrets)
	}
	if names := e.buildSecretNames(p.ID); len(names) != 1 || names[0] != "BUILD_SECRET" {
		t.Fatalf("build secrets: %v", names)
	}
	if got := e.maskText(p.ID, "the key was "+pw+" all along"); strings.Contains(got, pw) {
		t.Fatalf("not masked: %q", got)
	}
	if got := e.secretIn(p.ID, "a skill that holds "+pw); got != store.RegistryLoginPrefix+"gcr.io" { // (a skill or a tool's arguments)
		t.Fatalf("its password in a text: %q", got)
	}
	if ls := e.RegistryLogins(p.ID); len(ls) != 1 || ls[0].Host != "gcr.io" || ls[0].Username != "_json_key" || ls[0].Password != "" {
		t.Fatalf("listed: %+v", ls)
	}
	// a service account's key file (several lines, its private key's line ends written out):
	// the file is caught whole, and so are the private key as it is once read, and its lines
	pem := "-----BEGIN " + "PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\nBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj\n-----END " + "PRIVATE KEY-----\n" // (made up, and in pieces: not a key for the secret scan to find)
	keyFile := "{\n  \"type\": \"service_account\",\n  \"private_key\": " + strconvQuote(pem) + ",\n  \"client_email\": \"puller@proj.iam.gserviceaccount.com\"\n}\n"
	if _, err := e.SetRegistryLogin(p.ID, "europe-docker.pkg.dev", " _json_key ", keyFile); err != nil {
		t.Fatal(err)
	}
	if ls := e.RegistryLogins(p.ID); len(ls) != 2 || ls[0].Username != "_json_key" {
		t.Fatalf("listed (the username without its spaces): %+v", ls)
	}
	for what, text := range map[string]string{"the key file": keyFile, "the private key": pem, "a line of it": "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"} {
		if got := e.maskText(p.ID, "it printed "+text+" there"); strings.Contains(got, "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC") {
			t.Errorf("%s isn't masked: %q", what, got)
		}
	}
	if got := e.secretIn(p.ID, "a skill with\n"+pem); got != store.RegistryLoginPrefix+"europe-docker.pkg.dev" {
		t.Errorf("the private key in a text: %q", got)
	}
	if got := e.maskText(p.ID, "puller@proj.iam.gserviceaccount.com"); got != "puller@proj.iam.gserviceaccount.com" {
		t.Errorf("the account's address is masked: %q", got)
	}
	for _, c := range []struct{ host, user, pass string }{
		{"not a host!", "u", "p"}, {"gcr.io/path", "u", "p"}, {"gcr.io", "", "p"}, {"gcr.io", "a:b", "p"}, {"gcr.io", "u", ""},
		{"gcr.io", "a\nb", "p"}, {"gcr.io", "a\x00b", "p"}, {"gcr.io", "a\tb", "p"}, {"gcr.io", strings.Repeat("u", maxRegistryUser+1), "p"}, {"", "u", "p"},
		{"gcr.io", "u", strings.Repeat("x", maxRegistryPassword+1)},
	} {
		if _, err := e.SetRegistryLogin(p.ID, c.host, c.user, c.pass); err == nil {
			t.Errorf("%q %q: taken", c.host, c.user)
		}
	}
	if _, err := e.SetRegistryLogin("no-such-project", "gcr.io", "u", "p"); err == nil {
		t.Error("a login for a project that isn't there")
	}
	// so many logins per project, and no more; one of them can still be replaced
	for i := len(e.RegistryLogins(p.ID)); i < maxRegistryLogins; i++ {
		if _, err := e.SetRegistryLogin(p.ID, fmt.Sprintf("r%d.example", i), "u", "p"); err != nil {
			t.Fatalf("login %d: %v", i, err)
		}
	}
	gen := e.st.RegistryGen(p.ID)
	if _, err := e.SetRegistryLogin(p.ID, "one-more.example", "u", "p"); err == nil || e.st.RegistryGen(p.ID) != gen {
		t.Errorf("a login over the limit: %v (generation moved: %v)", err, e.st.RegistryGen(p.ID) != gen)
	}
	if _, err := e.SetRegistryLogin(p.ID, "GCR.io", "u2", "p2"); err != nil || len(e.RegistryLogins(p.ID)) != maxRegistryLogins || e.st.RegistryGen(p.ID) <= gen {
		t.Errorf("replacing one at the limit: %v, %d logins", err, len(e.RegistryLogins(p.ID)))
	}
}
