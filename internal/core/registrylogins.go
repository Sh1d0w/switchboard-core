package core

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Registry logins: a project's logins for container registries (project secrets of the scope
// "registry", store/registry.go), given to the image cache (chatvm/logins.go) of each machine
// that runs one of the project's chats with Docker for agents, so the cache fetches what
// those registries keep private and serves it again to the chats of projects with a login
// for that registry. They never reach a chat's environment, its start hook or a build.
//
// Delivery: a machine is sent the whole set it should hold (each of its projects' logins and
// generation), replacing what it had, and holds them in memory only. Its agent reports the
// generations it holds with each poll, and the control plane sends the set again whenever
// they differ from what it should hold (a login set or removed, a project removed, a chat
// started or gone, Docker switched off, the agent restarted, a command that expired while the
// machine was away). A machine whose agent doesn't say it knows them (its capability's
// registry_logins, and the poll's report) is never sent any: the apps say "update this
// machine". Nor is one that doesn't run its chats' Docker in VMs (Docker without a VM, or
// none): its cache uses no logins, so it holds none.

const (
	maxRegistryUser     = 256
	maxRegistryPassword = 64 << 10 // (a service account's JSON key is a few KB)
	maxRegistryLogins   = 64       // per project
	registryResend      = 2 * time.Minute
)

// registryBook is what the control plane knows of the machines' registry logins.
type registryBook struct {
	syncing  sync.Mutex // one syncRegistryLogins at a time: sets reach a machine in the order they were read
	mu       sync.Mutex
	machines map[string]*registryState
	projects map[string]bool // the projects that hold logins (nil: read it again)
}

// registryState is one machine's: what its agent last reported holding (reports: it reports
// at all), and the set last sent (its fingerprint, and when), sent again only once what the
// machine should hold changes, or after registryResend without the machine reporting it.
type registryState struct {
	reports  bool
	reported map[string]int64
	sentFP   string
	sentAt   time.Time
}

func (b *registryBook) get(machineID string) *registryState { // (b.mu held)
	if b.machines == nil {
		b.machines = map[string]*registryState{}
	}
	s := b.machines[machineID]
	if s == nil {
		s = &registryState{}
		b.machines[machineID] = s
	}
	return s
}

// SetRegistryLogin sets the project's login for a registry (host as the user wrote it: it is
// kept normalised, as the cache names registries) and sends it to the machines that should
// hold it. It returns the host as kept.
func (e *Engine) SetRegistryLogin(projectID, host, username, password string) (string, error) {
	ns, ok := chatvm.NormRegistry(strings.TrimSpace(host))
	if !ok {
		return "", fmt.Errorf("%q isn't a registry's host name (gcr.io, ghcr.io, docker.io, registry.example.com:5000…)", host)
	}
	username = strings.TrimSpace(username)
	switch {
	case username == "" || len(username) > maxRegistryUser || strings.Contains(username, ":") || strings.IndexFunc(username, unicode.IsControl) >= 0:
		return "", fmt.Errorf("a registry login needs a username (one line, without a colon)")
	case password == "":
		return "", fmt.Errorf("a registry login needs a password or token")
	case len(password) > maxRegistryPassword:
		return "", fmt.Errorf("the password is over %d KB", maxRegistryPassword>>10)
	}
	if _, err := e.st.Project(projectID); err != nil {
		return "", err
	}
	have, err := e.st.RegistryLogins(projectID)
	if err != nil {
		return "", err
	}
	if len(have) >= maxRegistryLogins && !slices.ContainsFunc(have, func(l store.RegistryLogin) bool { return l.Host == ns }) {
		return "", fmt.Errorf("a project holds at most %d registry logins", maxRegistryLogins)
	}
	defer e.InvalidateSecrets(projectID)
	if err := e.st.PutRegistryLogin(projectID, ns, username, password); err != nil {
		return "", err
	}
	e.RegistryLoginsChanged(projectID)
	return ns, nil
}

// RemoveRegistryLogin removes the project's login for a registry (none: nothing) and takes it
// off the machines.
func (e *Engine) RemoveRegistryLogin(projectID, host string) error {
	ns, ok := chatvm.NormRegistry(strings.TrimSpace(host))
	if !ok {
		return fmt.Errorf("%q isn't a registry's host name", host)
	}
	if _, err := e.st.Project(projectID); err != nil {
		return err
	}
	defer e.InvalidateSecrets(projectID)
	if err := e.st.DeleteRegistryLogin(projectID, ns); err != nil {
		return err
	}
	e.RegistryLoginsChanged(projectID)
	return nil
}

// RegistryLogins lists the project's registry logins as the apps see them: host and username,
// never the password.
func (e *Engine) RegistryLogins(projectID string) []store.RegistryLogin {
	ls, _ := e.st.RegistryLogins(projectID)
	if ls == nil {
		ls = []store.RegistryLogin{}
	}
	for i := range ls {
		ls[i].Password = ""
	}
	return ls
}

// RegistryLoginsChanged brings every machine's set in step after a change of the project's
// logins (or its removal, or its Docker switch).
func (e *Engine) RegistryLoginsChanged(projectID string) {
	e.regLogins.mu.Lock()
	e.regLogins.projects = nil
	e.regLogins.mu.Unlock()
	e.syncAllRegistryLogins()
}

// syncAllRegistryLogins brings this server's and every machine's set in step.
func (e *Engine) syncAllRegistryLogins() {
	e.syncRegistryLogins(store.LocalMachine)
	ms, err := e.st.Machines()
	if err != nil {
		return
	}
	for _, m := range ms {
		if m.ID != store.LocalMachine {
			e.syncRegistryLogins(m.ID)
		}
	}
}

// registryProjects is the set of projects that hold logins.
func (e *Engine) registryProjects() map[string]bool {
	e.regLogins.mu.Lock()
	defer e.regLogins.mu.Unlock()
	if e.regLogins.projects == nil {
		ids, err := e.st.RegistryLoginProjects()
		if err != nil {
			return map[string]bool{} // (not kept: read again next time)
		}
		e.regLogins.projects = map[string]bool{}
		for _, id := range ids {
			e.regLogins.projects[id] = true
		}
	}
	return e.regLogins.projects
}

// registryWant is what a machine should hold: the generation of each project with logins
// that has a chat live there with Docker for agents.
func (e *Engine) registryWant(machineID string) map[string]int64 {
	want := map[string]int64{}
	with := e.registryProjects()
	if c := e.dockerCapabilityOf(machineID); len(with) == 0 || c.Docker == nil || c.Docker.Tier != chatvm.TierVM {
		return want // (Docker without a VM uses no logins: chatvm/logins.go)
	}
	for _, id := range e.chatsOn(machineID) {
		t, err := e.st.Thread(id)
		if err != nil || !with[t.ProjectID] || leanChat(t) || isConsult(t) {
			continue
		}
		if _, ok := want[t.ProjectID]; ok {
			continue
		}
		if p, err := e.st.Project(t.ProjectID); err == nil && dockerOn(p) {
			want[p.ID] = e.st.RegistryGen(p.ID)
		}
	}
	return want
}

// registrySets is the whole set for the projects of want, with their logins.
func (e *Engine) registrySets(want map[string]int64) map[string]chatvm.RegistryLoginSet {
	sets := map[string]chatvm.RegistryLoginSet{}
	for p, gen := range want {
		ls, err := e.st.RegistryLogins(p)
		if err != nil {
			continue
		}
		set := chatvm.RegistryLoginSet{Gen: gen, Logins: []chatvm.RegistryLogin{}}
		for _, l := range ls {
			set.Logins = append(set.Logins, chatvm.RegistryLogin{Host: l.Host, Username: l.Username, Password: l.Password})
		}
		sets[p] = set
	}
	return sets
}

// registryFP names a set (never "": that's none sent; an empty set has a name too, so taking
// a machine's last project off isn't mistaken for "on its way").
func registryFP(want map[string]int64) string {
	keys := slices.Sorted(maps.Keys(want))
	var b strings.Builder
	b.WriteString("set:")
	for _, k := range keys {
		b.WriteString(k + "=" + strconv.FormatInt(want[k], 10) + ";")
	}
	return b.String()
}

// registryCapable: the machine's agent knows registry logins (its capability says so).
func (e *Engine) registryCapable(machineID string) bool {
	if machineID == store.LocalMachine {
		return e.vms != nil
	}
	c := e.dockerCapabilityOf(machineID)
	return c.Docker != nil && c.Docker.RegistryLogins
}

// syncRegistryLogins sends a machine the whole set it should hold when what it holds differs
// (this server's own cache: set at once).
func (e *Engine) syncRegistryLogins(machineID string) {
	if !e.registryCapable(machineID) {
		return
	}
	e.regLogins.syncing.Lock()
	defer e.regLogins.syncing.Unlock()
	want := e.registryWant(machineID)
	if machineID == store.LocalMachine {
		if !maps.Equal(want, e.vms.RegistryGens()) {
			e.vms.SetRegistryLogins(e.registrySets(want))
		}
		return
	}
	fp := registryFP(want)
	b := &e.regLogins
	b.mu.Lock()
	s := b.get(machineID)
	switch {
	case !s.reports: // (an agent that doesn't say what it holds isn't sent any)
		b.mu.Unlock()
		return
	case maps.Equal(want, s.reported): // (in step)
		s.sentFP = ""
		b.mu.Unlock()
		return
	case fp == s.sentFP && time.Since(s.sentAt) < registryResend: // (on its way)
		b.mu.Unlock()
		return
	}
	s.sentFP, s.sentAt = fp, time.Now()
	b.mu.Unlock()
	_ = e.command(nil, machineID, "registry_logins", registryPayload(e.registrySets(want)))
}

func registryPayload(sets map[string]chatvm.RegistryLoginSet) map[string]any {
	return map[string]any{"sets": sets}
}

// registryReported takes what a machine's poll says it holds (nil: an agent that doesn't
// report it) and brings it in step.
func (e *Engine) registryReported(machineID string, held map[string]int64) {
	b := &e.regLogins
	b.mu.Lock()
	s := b.get(machineID)
	s.reports, s.reported = held != nil, held
	b.mu.Unlock()
	e.syncRegistryLogins(machineID)
}

// registryHello: a machine's agent (re)started: it holds nothing yet, what was sent to the
// one before isn't on its way to this one, and it is sent nothing until its own first poll
// says it takes logins (it may be another build than the one before).
func (e *Engine) registryHello(machineID string) {
	b := &e.regLogins
	b.mu.Lock()
	s := b.get(machineID)
	s.reports, s.reported, s.sentFP = false, nil, ""
	b.mu.Unlock()
}

// registryForget drops what is known of a machine removed from the pool.
func (e *Engine) registryForget(machineID string) {
	b := &e.regLogins
	b.mu.Lock()
	delete(b.machines, machineID)
	b.mu.Unlock()
}
