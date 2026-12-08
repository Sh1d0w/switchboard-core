package listen

import (
	"net/netip"
	"os"
	"testing"
)

// SB_MESH_PROBE=<ip>: which interface this computer would reach it through, and whether it
// passes (a read-only route lookup; nothing is sent).
func TestMeshRouteProbe(t *testing.T) {
	ip := os.Getenv("SB_MESH_PROBE")
	if ip == "" {
		t.Skip("set SB_MESH_PROBE")
	}
	ifc, err := MeshRoute(netip.MustParseAddr(ip))
	t.Logf("%s -> %s %v", ip, ifc.Name, err)
}
