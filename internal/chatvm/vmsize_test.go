package chatvm

import "testing"

// A chat's VM gets 20 GB by default, three quarters of a smaller machine's memory, never
// under 4 GB; a size asked for is kept (above the floor).
func TestVMSize(t *testing.T) {
	want := 20 << 10
	if total := hostMemMB(); total > 0 && total*3/4 < want {
		want = total * 3 / 4
	}
	want = max(want, 4<<10)
	if mem, cpus := vmSize(0, 0); mem != want || cpus != min(6, numCPU()) {
		t.Fatalf("default VM: %d MB, %d CPUs; want %d MB, %d CPUs", mem, cpus, want, min(6, numCPU()))
	}
	if mem, cpus := vmSize(8<<10, 2); mem != 8<<10 || cpus != 2 {
		t.Fatalf("asked 8 GB, 2 CPUs: got %d MB, %d CPUs", mem, cpus)
	}
	if mem, _ := vmSize(1<<10, 1); mem != 4<<10 {
		t.Fatalf("asked 1 GB: got %d MB, want the 4 GB floor", mem)
	}
}
