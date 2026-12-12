package chatvm

import "context"

// (for the package's external tests)

func TickForTests(m *Manager, ctx context.Context)  { m.tick(ctx) }
func AdoptForTests(m *Manager, ctx context.Context) { m.adopt(ctx) }
func ReadyShimForTests() string                     { return readyShim }
func ClientConfigForTests() string                  { return clientConfig }
