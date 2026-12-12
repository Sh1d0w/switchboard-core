package machine

import (
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// A start (or a build) may name the base image, under this build's name for it, and nothing
// else: the machine builds its projects' images itself.
func TestCheckBase(t *testing.T) {
	a := &Agent{images: &core.ImageBuilder{ImagesDir: "../../images"}}
	base := a.images.BaseTag()
	if base == "" {
		t.Fatal("no base image tag")
	}
	d := "sha256:" + strings.Repeat("a", 64)
	if err := a.checkBase(&core.ImagePull{Repo: "sb/base", Digest: d, ID: "sha256:x", Tag: base}); err != nil {
		t.Errorf("the base image: %v", err)
	}
	if err := a.checkBase(nil); err != nil {
		t.Errorf("none (a machine that builds its own): %v", err)
	}
	for _, p := range []core.ImagePull{
		{Repo: "sb/p-pj_mine", Digest: d, ID: "sha256:x"},
		{Repo: "sb/base", Digest: d, ID: "sha256:x", Tag: "alpine:latest"},
		{Repo: "sb/base", Digest: d, ID: "sha256:x"},
		{Repo: "sb/base", Digest: "latest", ID: "sha256:x", Tag: base},
		{Repo: "../etc", Digest: d, ID: "sha256:x", Tag: base},
		{Repo: "sb/base", Digest: d, ID: "x y", Tag: base},
	} {
		if err := a.checkBase(&p); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}
