package core

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat whose container runs an older image than a start would now (its image was built
// again) keeps running while it has nothing to do, and is restarted on the new image when it's
// next given work while idle, before the message is handed over.
func TestIdleChatOnOlderImageRestartsForItsNextMessage(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	prov, err := e.st.CreateProvider("rtx", "openai-compatible", "http://localhost:8000/v1", "k")
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SyncModels(prov.ID, []string{"m1"}, nil)
	pr := &store.Project{Name: "demo", DefaultModel: prov.ID + "/m1"}
	if err := e.st.CreateProject(pr); err != nil {
		t.Fatal(err)
	}
	chat := &store.Thread{ProjectID: pr.ID, Kind: "orchestrator", Title: "Main", ModelID: prov.ID + "/m1", Status: "idle"}
	if err := e.st.CreateThread(chat); err != nil {
		t.Fatal(err)
	}
	base := e.images.BaseTag()
	setID := func(id string) {
		fake.update(func(s *fakeState) {
			for i := range s.Images {
				if s.Images[i].Ref == base {
					s.Images[i].ID = id
				}
			}
		})
		e.forgetImageID(base)
	}
	fake.update(func(s *fakeState) { // the base image the lean main chat runs on
		s.Images = append(s.Images, fakeImage{Ref: base, Labels: map[string]string{"switchboard": "1"}, ID: "sha256:one"})
	})
	if err := e.startContainer(context.Background(), chat.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := fake.box(containerName(chat.ID)).Labels["switchboard.image"]; got != "sha256:one" {
		t.Fatalf("the container is labelled %q", got)
	}
	rt := e.liveRuntime(chat.ID)
	next := func() Command {
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil).WithContext(ctx))
		var c Command
		_ = json.NewDecoder(strings.NewReader(rec.Body.String())).Decode(&c)
		return c
	}
	oldID := fake.box(containerName(chat.ID)).ID
	if c := next(); c.Type == "prompt" || fake.box(containerName(chat.ID)).ID != oldID {
		t.Fatal("an idle chat with nothing to do was restarted (or handed something)")
	}
	setID("sha256:two") // built again
	if c := next(); c.Type == "prompt" || fake.box(containerName(chat.ID)).ID != oldID {
		t.Fatal("an idle chat with nothing to do was restarted (or handed something)")
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: chat.ID, FromThread: "user", Kind: "user", Body: "hello"})
	if c := next(); c.Type == "prompt" {
		t.Fatal("the container on the older image was handed the message")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		b := fake.box(containerName(chat.ID))
		if b != nil && b.ID != oldID && b.Labels["switchboard.image"] == "sha256:two" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the container wasn't restarted on the new image: %+v", fake.state().Boxes)
		}
		time.Sleep(20 * time.Millisecond)
	}
	deadline = time.Now().Add(5 * time.Second)
	for rt.renewDue() || e.liveRuntime(chat.ID) != rt {
		if time.Now().After(deadline) {
			t.Fatal("the restart didn't finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	newID := fake.box(containerName(chat.ID)).ID
	if c := next(); c.Type != "prompt" || !strings.Contains(c.Text, "hello") {
		t.Fatalf("the restarted chat didn't get the message: %+v", c)
	}
	if fake.box(containerName(chat.ID)).ID != newID {
		t.Fatal("a chat on the current image was restarted for its message")
	}
}

// A container from before containers were labelled with their image counts as on an older
// image (it may be one a machine built for itself), once its label was read; a chat on a
// machine (which builds its own project images) is compared by what its image was built from.
func TestCurrentImageMarks(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	pr := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(pr); err != nil {
		t.Fatal(err)
	}
	chat := &store.Thread{ProjectID: pr.ID, Kind: "chat", Title: "c", Status: "idle"}
	if err := e.st.CreateThread(chat); err != nil {
		t.Fatal(err)
	}
	// (no script: the chat runs the base image)
	fake.update(func(s *fakeState) { s.Images = append(s.Images, fakeImage{Ref: e.images.BaseTag(), ID: "sha256:cur"}) })
	pr.BuildStatus = "ready"
	_ = e.st.SetProjectBuild(pr)
	rt, err := e.runtime(chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if e.staleImage(rt) {
		t.Fatal("a container whose image isn't known yet (its machine hasn't reported it) is stale")
	}
	rt.setImage("") // read from the container: no label
	if !e.staleImage(rt) {
		t.Fatal("an unlabelled container isn't on an older image")
	}
	rt.setImage("sha256:cur")
	if e.staleImage(rt) {
		t.Fatal("a container on the current image is stale")
	}
	other, _, err := e.st.CreateMachine("arm", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.MachineSeen(other.ID, store.MachineInfo{Arch: "riscv64"})
	if e.machineSharesImages(other.ID) || !e.machineSharesImages(store.LocalMachine) {
		t.Fatal("which machines pull the images built here")
	}
	if got := e.currentImage(chat, pr, other.ID); got != e.buildMark(chat, pr) || !strings.HasPrefix(got, "build:") {
		t.Fatalf("another CPU's mark %q", got)
	}
	same, _, err := e.st.CreateMachine("box", nil, 4) // this computer's kind of CPU: it builds its project images too
	if err != nil {
		t.Fatal(err)
	}
	if got := e.currentImage(chat, pr, same.ID); got != "build:"+e.images.BaseTag() {
		t.Fatalf("a project without a script on a machine: %q", got)
	}
	// with a script: what it's built from, once it builds; a new build secret value or a Rebuild changes it
	pr.Bootstrap = "apt-get install -y jq\n"
	_ = e.st.UpdateProject(pr)
	pr.BuildStatus = "building"
	_ = e.st.SetProjectBuild(pr)
	if got := e.currentImage(chat, pr, same.ID); got != "" {
		t.Fatalf("an image not built yet is current: %q", got)
	}
	pr.BuildStatus = "ready"
	_ = e.st.SetProjectBuild(pr)
	first := e.currentImage(chat, pr, same.ID)
	if first != e.buildMark(chat, pr) || first == "build:"+e.images.BaseTag() {
		t.Fatalf("a scripted project's mark %q", first)
	}
	rt.machine = same.ID
	rt.setImage(first)
	if e.staleImage(rt) {
		t.Fatal("a chat on its machine's current image is stale")
	}
	_ = e.st.PutSecret(pr.ID, "NPM_TOKEN", "one", "build")
	second := e.currentImage(chat, pr, same.ID)
	_ = e.st.PutSecret(pr.ID, "NPM_TOKEN", "two", "build")
	third := e.currentImage(chat, pr, same.ID)
	if second == first || third == second {
		t.Fatalf("a build secret's new value didn't change the image: %q %q %q", first, second, third)
	}
	if !e.staleImage(rt) {
		t.Fatal("a chat on the image from before the secret's new value isn't stale")
	}
	if err := e.Rebuild(pr.ID); err != nil {
		t.Fatal(err)
	}
	if e.currentImage(chat, pr, same.ID) == third {
		t.Fatal("Rebuild didn't change the image")
	}
}

// The build cache prune names Switchboard's own build steps only (Docker's descriptions of
// them), with no spaces and no leading "/" (newer Docker's filter parser refuses them).
func TestBuildCachePruneMatchesOnlySwitchboardSteps(t *testing.T) {
	for _, p := range []string{switchboardBuildSteps, bootstrapSteps} {
		if strings.ContainsAny(p, " \t") || strings.HasPrefix(p, "/") { // (a leading / reads as /regexp/)
			t.Fatalf("%q: Docker's filter parser refuses it", p)
		}
	}
	// the prune after a project build takes its bootstrap steps, never the base image's
	boot := regexp.MustCompile(bootstrapSteps)
	for d, want := range map[string]bool{
		"mount / from exec /bin/sh -c bash /sb/bootstrap.sh":                                      true,
		"[2/3] COPY bootstrap.sh /sb/bootstrap.sh":                                                true,
		"mount / from exec /bin/sh -c npm install -g opencode-ai@1.19.6 && opencode --version":    false,
		"mount / from exec /bin/sh -c mkdir -p /home/sb /sb && chown -R sb:sb /home/sb /sb /work": false,
	} {
		if boot.MatchString(d) != want {
			t.Errorf("bootstrapSteps on %q: %v, want %v", d, !want, want)
		}
	}
	re := regexp.MustCompile(switchboardBuildSteps)
	for _, d := range []string{
		"mount / from exec /bin/sh -c bash /sb/bootstrap.sh",
		"[stage-0 2/3] COPY bootstrap.sh /sb/bootstrap.sh",
		"mount / from exec /bin/sh -c npm install -g opencode-ai@1.19.6 && opencode --version",
		"mount / from exec /bin/sh -c apt-get update  && apt-get install -y --no-install-recommends       chromium ffmpeg imagemagick scrot xvfb",
		// (its first layer without Debian's chromium, and the renderer's stage, copy and check)
		"mount / from exec /bin/sh -c apt-get update  && apt-get install -y --no-install-recommends       ffmpeg imagemagick scrot xvfb xauth x11-apps dbus-x11 fonts-dejavu fonts-urw-base35",
		`mount / from exec /bin/sh -c case "$(uname -m)" in       x86_64) p=linux64 sum="$RENDER_SHA256_AMD64" ;;       aarch64) p=linux-arm64 sum="$RENDER_SHA256_ARM64" ;;`,
		"[stage-4 13/17] COPY --from=render /out/render /usr/lib/switchboard/render",
		"mount / from exec /bin/sh -c ! ldd /usr/lib/switchboard/render/chrome-headless-shell | grep 'not found'",
		"mount / from exec /bin/sh -c apt-get update  && apt-get install -y --no-install-recommends       git ca-certificates curl ripgrep procps less jq unzip",
		"mount / from exec /bin/sh -c mkdir -p /home/sb /sb && chmod 1777 /home/sb",
		"copy /out/opencode /usr/local/bin/opencode",
		"copy /out/gh /usr/local/bin/gh",
		// the VM image's (images/vm), as Docker 29's buildx describes them
		"mount / from exec /usr/bin/env SBVM_IMAGE=1 /bin/sh -c apt-get update && apt-get install -y --no-install-recommends e2fsprogs tar",
		"[sbvm-rootfs 6/9] COPY sb-guest-start /usr/local/sbin/sb-guest-start",
		"[sbvm-out 1/1] COPY --from=sbvm-pack /out/guest.tar /guest.tar",
		"[sbvm-pack 3/5] COPY --from=sbvm-rootfs / /rootfs",
		// (padded to the stage's count, as BuildKit prints it)
		"[sbvm-rootfs  6/10] COPY sb-guest-start /usr/local/sbin/sb-guest-start",
		"[sbvm-rootfs 12/14] COPY sb-guest-start /usr/local/sbin/sb-guest-start",
		"[sbvm-pack   7/100] COPY --from=sbvm-rootfs / /rootfs",
		"[sbvm-engine 1/1] COPY --from=sbvm-engine-pack /pack/guest.tar /guest.tar",
		// the agents' browser's root (images/browser)
		"mount / from exec /usr/bin/env SBWEB_IMAGE=1 /bin/sh -c fc-cache -f",
		"[sbweb-root 3/5] COPY policy.json /etc/opt/chrome_for_testing/policies/managed/switchboard.json",
		"[sbweb-out 1/1] COPY --from=sbweb-root / /",
	} {
		if !re.MatchString(d) {
			t.Errorf("not pruned: %q", d)
		}
	}
	for _, d := range []string{
		"mount / from exec /bin/sh -c apt-get update && apt-get install -y curl",
		"mount / from exec /bin/sh -c npm ci",
		"pulled from docker.io/library/node:24-trixie-slim",
		"[rootfs 6/9] COPY sb-guest-start /usr/local/sbin/sb-guest-start",
		"mount / from exec /bin/sh -c echo sbvm-image",
		"[sbvm-rootfs-mine  6/10] COPY a b",
		"mount / from exec /bin/sh -c echo sbvm-docker 2",
		"[sbweb-root-mine 3/5] COPY a b",
		"mount / from exec /bin/sh -c apt-get install -y ffmpeg imagemagick",
		"mount / from exec /bin/sh -c unzip chrome-headless-shell-linux64.zip -d /opt",
		// (near the base image's steps from before its marks)
		"[2/5] WORKDIR /work",
		"[stage-1 3/9] WORKDIR /work",
		"[stage-1 9/9] WORKDIR /workspace",
		"[base 4/6] COPY sbbase-config /etc/app",
		"mount / from exec /bin/sh -c apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*",
		"mount / from exec /bin/sh -c apt-get update && apt-get install -y cmake g++ make",
		"mount / from exec /bin/sh -c apt-get install -y libreoffice-writer-nogui fonts-inter",
		"[stage-2 4/8] COPY models /opt/whisper/models",
		"mount / from exec /bin/sh -c echo x > /out/ghost",
		"mount / from exec /bin/sh -c mv dist /out/gh-pages",
		"mount / from exec /bin/sh -c apt-get --error-on=any update && apt-get install -y --no-install-recommends ca-certificates curl gnupg && rm -rf /var/lib/apt/lists/*",
		"mount / from exec /bin/sh -c curl -o /tmp/whisper.tgz https://example.com/whisper.tgz",
	} {
		if re.MatchString(d) {
			t.Errorf("another build's step is pruned: %q", d)
		}
	}
}

// A machine's report (every poll) doesn't end a restart under way: only the new container's
// start does. (A restart onto a new image can wait minutes for a build and a push.)
func TestReportDoesNotEndRenewal(t *testing.T) {
	rt := &threadRT{id: "t1"}
	rt.renewing = true
	rt.setOldRunner(false)
	rt.setImage("sha256:x")
	if !rt.renewDue() {
		t.Fatal("a machine's report ended the restart under way")
	}
}
