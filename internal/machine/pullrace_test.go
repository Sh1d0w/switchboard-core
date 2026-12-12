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
	// (measured 12-12, Docker 29.10.2: a pull while another build unpacked the same base)
	lease := `failed to prepare extraction snapshot "extract-548328698-oAT4 sha256:39ef197dfb5d4020b1e2cd001be347542d7f52d89b0f45eaad30b8c331374125": NotFound: lease does not exist: not found`
	if !pullRaced(lease) {
		t.Error("the ended lease isn't taken for a race")
	}
	for _, other := range []string{
		"manifest unknown",
		"no space left on device",
		`failed commit on ref "layer-sha256:00": unexpected commit digest`,
		"open /x: no such file or directory",
		`failed to prepare extraction snapshot "extract-1 sha256:00": no space left on device`,
	} {
		if pullRaced(other) {
			t.Errorf("%q taken for the layer race", other)
		}
	}
}
