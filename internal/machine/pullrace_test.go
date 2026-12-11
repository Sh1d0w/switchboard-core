package machine

import "testing"

// The containerd image store's answer to two pulls committing the same layer is tried again;
// any other failure isn't.
func TestPullRaced(t *testing.T) {
	raced := `failed commit on ref "layer-sha256:00b6953df56f42b0515000658b6c5bf8019a7d5f6389df71930ce7d7f8951f19": commit failed: ` +
		`rename /var/lib/containerd/io.containerd.content.v1.content/ingest/b378/data ` +
		`/var/lib/containerd/io.containerd.content.v1.content/blobs/sha256/00b6: no such file or directory`
	if !pullRaced(raced) {
		t.Error("the layer race isn't taken for one")
	}
	for _, other := range []string{
		"manifest unknown",
		"no space left on device",
		`failed commit on ref "layer-sha256:00": unexpected commit digest`,
		"open /x: no such file or directory",
	} {
		if pullRaced(other) {
			t.Errorf("%q taken for the layer race", other)
		}
	}
}
