package chatvm

import (
	"context"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// (for the package's external tests)

func TickForTests(m *Manager, ctx context.Context)  { m.tick(ctx) }
func AdoptForTests(m *Manager, ctx context.Context) { m.adopt(ctx) }
func ReadyShimForTests() string                     { return readyShim }
func ClientConfigForTests() string                  { return clientConfig }

// PretendRootForTests makes the manager act as if it ran as root; the returned func undoes it.
func PretendRootForTests() func() {
	prev := runningAsRoot
	runningAsRoot = func() bool { return true }
	return func() { runningAsRoot = prev }
}
func WithHelpForTests(c Capability) Capability              { return withHelp(c) }
func UserSystemdCheckForTests(err error) (Capability, bool) { return userSystemdCheck(err) }
func GuestWordsForTests(s string) string                    { return guestWords(s) }
func ConnLimiterForTests(max int) (take func(uint32) bool, give func(uint32)) {
	l := &connLimiter{max: max}
	return l.take, l.give
}

// ProbeSeamsForTests makes the probe see a machine where a VM can't run for want of KVM
// (noKVM), or for another reason, and where the compose tier can't run for why ("": it can).
func ProbeSeamsForTests(noKVM bool, why string) func() {
	pb, pc := baseProbe, composeProbe
	baseProbe = func(string) Capability {
		if noKVM {
			return Capability{Tier: TierNone, Reason: "no KVM: no /dev/kvm", noKVM: true}
		}
		return Capability{Tier: TierNone, Reason: "no /dev/vhost-vsock", Fix: "kvm"}
	}
	composeProbe = func(string) string { return why }
	return func() { baseProbe, composeProbe = pb, pc }
}

func EngineUnitForTests(m *Manager, thread, work, img string) UnitSpec {
	return m.engineUnit(&vm{thread: thread, work: work}, img)
}
func EngineArgsForTests(name string, s UnitSpec) []string {
	return append(baseArgs(name, s), engineArgs(name, s)...)
}
func DirUsageForTests(p string, until time.Time) int64 { return dirUsage(p, until) }
func InUnitForTests(procCgroup, unit string) bool      { return inUnit(sidecar.GroupIn(procCgroup), unit) }
func CheckEngineUnitForTests(s UnitSpec) error         { return checkEngineUnit(s) }

// RootFoldersForTests makes the machine's top folders these; the returned func undoes it.
func RootFoldersForTests(names ...string) func() {
	prev := rootFolders
	rootFolders = func() []string { return names }
	return func() { rootFolders = prev }
}
func ImageDirForTests(m *Manager) string { return m.imageDir() }

// DialEngineForTests dials a chat's engine socket as the host does (the peer check is the real one).
func DialEngineForTests(m *Manager, thread string, uid int) error {
	c, err := m.dialEngine(context.Background(), &vm{thread: thread, owner: Owner{UID: uid}})
	if err == nil {
		c.Close()
	}
	return err
}
