package machine

import (
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// A start may name the base image (its own image, for a lean chat or a project without a
// bootstrap script, and as its base) and its project's image, nothing else.
func TestCheckPull(t *testing.T) {
	a := &Agent{images: &core.ImageBuilder{ImagesDir: "../../images"}}
	base := a.images.BaseTag()
	if base == "" {
		t.Fatal("no base image tag")
	}
	d := "sha256:" + strings.Repeat("a", 64)
	ok := []struct {
		p    core.ImagePull
		base bool
	}{
		{core.ImagePull{Repo: "sb/base", Digest: d, ID: "sha256:x", Tag: base}, true},
		{core.ImagePull{Repo: "sb/base", Digest: d, ID: "sha256:x", Tag: base}, false},
		{core.ImagePull{Repo: "sb/p-pj_mine", Digest: d, ID: "sha256:x"}, false},
	}
	for _, c := range ok {
		if err := a.checkPull(&c.p, "pj_mine", c.base); err != nil {
			t.Errorf("%+v (base %v): %v", c.p, c.base, err)
		}
	}
	bad := []struct {
		p    core.ImagePull
		base bool
	}{
		{core.ImagePull{Repo: "sb/p-pj_other", Digest: d, ID: "sha256:x"}, false},
		{core.ImagePull{Repo: "sb/p-pj_mine", Digest: d, ID: "sha256:x"}, true},
		{core.ImagePull{Repo: "sb/base", Digest: d, ID: "sha256:x", Tag: "alpine:latest"}, true},
		{core.ImagePull{Repo: "sb/p-pj_mine", Digest: d, ID: "sha256:x", Tag: "switchboard/base:x"}, false},
		{core.ImagePull{Repo: "sb/p-pj_mine", Digest: "latest", ID: "sha256:x"}, false},
		{core.ImagePull{Repo: "../etc", Digest: d, ID: "sha256:x"}, false},
		{core.ImagePull{Repo: "sb/base", Digest: d, ID: "x y", Tag: base}, true},
	}
	for _, c := range bad {
		if err := a.checkPull(&c.p, "pj_mine", c.base); err == nil {
			t.Errorf("accepted %+v (base %v)", c.p, c.base)
		}
	}
}
