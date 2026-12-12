package chatvm

import "context"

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
