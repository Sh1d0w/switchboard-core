package api

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

//go:embed assets/install-machine.sh
var installScript []byte

// machineRoutes: the pool as the app manages it (adding and removing machines mints and
// revokes access, so only the owner can), and what a new machine downloads.
func (a *API) machineRoutes(h func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error), root *http.ServeMux) {
	h("GET /api/v1/machines", func(w http.ResponseWriter, r *http.Request) error {
		ms, err := a.e.Machines()
		if err != nil {
			return err
		}
		writeJSON(w, 200, ms)
		return nil
	})
	h("POST /api/v1/machines", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Name     string   `json:"name"`
			Labels   []string `json:"labels"`
			Capacity int      `json:"capacity"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		req.Name = strings.TrimSpace(req.Name)
		if req.Name == "" || len(req.Name) > 60 {
			return errMachineName
		}
		m, token, err := a.e.CreateMachine(req.Name, req.Labels, req.Capacity)
		if err != nil {
			return err
		}
		// the token is shown once; only its hash is kept
		writeJSON(w, 201, machineCreated(a, m, token))
		return nil
	})
	h("PATCH /api/v1/machines/{id}", func(w http.ResponseWriter, r *http.Request) error {
		m, err := a.st.Machine(r.PathValue("id"))
		if err != nil {
			return err
		}
		var req struct {
			Name     *string   `json:"name"`
			Labels   *[]string `json:"labels"`
			Capacity *int      `json:"capacity"`
			State    *string   `json:"state"`
			Price    *float64  `json:"price"` // per hour; 0: costs nothing extra
			// Docker without a VM where the machine has no KVM (the compose tier)
			DockerNoVM *bool `json:"docker_no_vm"`
			// how much its registry cache keeps, in bytes (0: the default)
			DockerCacheMax *int64 `json:"docker_cache_max"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Name != nil {
			if n := strings.TrimSpace(*req.Name); n != "" && len(n) <= 60 {
				m.Name = n
			}
		}
		if req.Labels != nil {
			m.Labels = *req.Labels
		}
		if req.Capacity != nil {
			m.Capacity = *req.Capacity
		}
		if req.State != nil {
			m.State = *req.State
		}
		if req.Price != nil {
			m.Price = *req.Price
		}
		if req.DockerNoVM != nil {
			m.DockerNoVM = *req.DockerNoVM
		}
		if req.DockerCacheMax != nil {
			m.DockerCacheMax = *req.DockerCacheMax
		}
		if err := a.e.UpdateMachine(m); err != nil {
			return err
		}
		writeJSON(w, 200, m)
		return nil
	})
	// a live snapshot: CPU, memory, disks, Docker and host facts (the app polls it while open)
	h("GET /api/v1/machines/{id}/usage", func(w http.ResponseWriter, r *http.Request) error {
		u, err := a.e.MachineUsage(r.Context(), r.PathValue("id"))
		if errors.Is(err, core.ErrUsageUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
			return nil
		}
		if err != nil {
			return err
		}
		writeJSON(w, 200, u)
		return nil
	})
	// what Switchboard takes on a machine's disk, item by item, with the clean-ups each offers
	// (scanned at most once a minute, or now with ?refresh=1; a clean-up scans again)
	h("GET /api/v1/machines/{id}/storage", func(w http.ResponseWriter, r *http.Request) error {
		rep, err := a.e.MachineStorage(r.Context(), r.PathValue("id"), r.URL.Query().Get("refresh") == "1")
		if err != nil {
			return storageError(w, err)
		}
		writeJSON(w, 200, rep)
		return nil
	})
	// one clean-up: {"kind": "image|project|project_cache|chat_cache|build_cache|tidy", "id": "…"}
	h("POST /api/v1/machines/{id}/storage/clean", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Kind string `json:"kind"`
			ID   string `json:"id"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		res, err := a.e.CleanStorage(r.Context(), r.PathValue("id"), req.Kind, req.ID)
		if err != nil {
			return storageError(w, err)
		}
		writeJSON(w, 200, map[string]any{"freed": res.Freed, "done": res.Done})
		return nil
	})
	h("DELETE /api/v1/machines/{id}", func(w http.ResponseWriter, r *http.Request) error {
		// ?force=1: now, without waiting for its chats (its token stops working at once)
		removed, err := a.e.RemoveMachine(r.PathValue("id"), r.URL.Query().Get("force") == "1")
		if err != nil {
			return err
		}
		a.e.Emit("", "", "machines", nil, true)
		writeJSON(w, 200, map[string]bool{"removed": removed})
		return nil
	})
	// A machine's token, rotated: the new one is shown once and the machine can't fetch it —
	// it has to be put on the machine by hand (its token file), or the machine re-enrolled.
	// An expired machine's own rotation no longer reaches it, so this is how it gets a token
	// again; until then the machine waits with its work intact.
	h("POST /api/v1/machines/{id}/rotate", func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		tok, err := a.e.RotateMachineToken(id) // the Owner replaces it: the old token ends at once
		if err != nil {
			return err
		}
		a.st.LogAuthAudit(deviceID(r), "machine", id, "ok", clientIP(r))
		writeJSON(w, 200, map[string]any{"ok": true, "token": tok})
		return nil
	})

	// what a new machine fetches: the script (public; it asks for the token) and this binary
	recordRegistered("GET /machine/install.sh")
	root.HandleFunc("GET /machine/install.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		_, _ = w.Write(installScript)
	})
	// machineOnly: the same gate the machine's own routes apply (shape, lookup, age, replaced
	// token, and the request registered so an Owner's rotation ends it). The binary and its
	// signature are let through on a token in its rotate-only grace and on a replaced one, like
	// hello and the rotation: an outdated machine updates first (its hello answers 409 before it
	// says rotate), and its new build's hello rotates — refused here, an older agent couldn't do
	// either and would die at 120 days. They serve the server's own public program.
	machineOnly := func(w http.ResponseWriter, r *http.Request) (*store.Machine, *http.Request, func(), bool) {
		return core.MachineTokenGate(a.e, w, r, true)
	}
	// fetched: this build's release for a machine on another platform, waiting a while for its download
	fetched := func(r *http.Request, p release.Platform) (*release.Fetched, error) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		return a.e.MachineRelease(ctx, p)
	}
	// wanted: the platform to serve. A new machine names it (?arch=, and ?os= unless it's linux),
	// since it hasn't said hello yet; one that updates is known by its refused hello.
	wanted := func(r *http.Request, m *store.Machine) release.Platform {
		q := r.URL.Query()
		if q.Get("arch") == "" && q.Get("os") == "" {
			return a.e.RefusedMachinePlatform(m.ID)
		}
		return release.Platform{OS: cmp.Or(q.Get("os"), "linux"), Arch: q.Get("arch")}
	}
	// the release's manifest and signature for the binary below (the swbctl.sig upload's form):
	// a machine that isn't a development build runs the binary only when it checks out. 404 when
	// the running build has none (a development build, or its swbctl.sig wasn't kept).
	recordRegistered("GET /machine/v1/binary.sig")
	root.HandleFunc("GET /machine/v1/binary.sig", func(w http.ResponseWriter, r *http.Request) {
		m, r, done, ok := machineOnly(w, r)
		if !ok {
			return
		}
		defer done()
		sig := a.up.runningSig() // (its manifest names every platform's binary)
		if p := wanted(r, m); sig == nil && p != release.Own() {
			if got, err := fetched(r, p); err == nil {
				sig, _ = os.ReadFile(got.UpdateSig)
			}
		}
		if sig == nil {
			http.Error(w, "this control plane's build ("+core.Build+") has no release signature", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(sig)
	})
	recordRegistered("GET /machine/v1/binary")
	root.HandleFunc("GET /machine/v1/binary", func(w http.ResponseWriter, r *http.Request) {
		m, r, done, ok := machineOnly(w, r)
		if !ok {
			return
		}
		defer done()
		open := runningBinary
		if p := wanted(r, m); p != release.Own() {
			got, err := fetched(r, p)
			if err != nil {
				code := http.StatusServiceUnavailable
				if errors.As(err, new(core.NoMachineRelease)) {
					code = http.StatusConflict
				}
				http.Error(w, err.Error(), code)
				return
			}
			open = func() (*os.File, error) { return os.Open(got.Binary) }
		}
		f, err := open()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		// (read under the request's context: an Owner's rotation ends a download on the token
		// it replaced mid-way)
		http.ServeContent(w, r, "swbctl", fi.ModTime(), ctxReadSeeker{r.Context(), f})
	})
	recordRegistered("/machine/v1/")
	root.Handle("/machine/v1/", a.e.MachineAPI())
}

// ctxReadSeeker reads rs until ctx ends: a stream that the context's cancel stops mid-way
// (http.ServeContent copies to the end otherwise).
type ctxReadSeeker struct {
	ctx context.Context
	rs  io.ReadSeeker
}

func (c ctxReadSeeker) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.rs.Read(p)
}

func (c ctxReadSeeker) Seek(off int64, whence int) (int64, error) { return c.rs.Seek(off, whence) }

var errMachineName = &apiError{"give the machine a name (up to 60 characters)"}

// storageError answers a storage read or clean-up that didn't happen: 503 when the machine
// can't be asked now, 409 when it's too old to know, or the clean-up was refused (and why).
func storageError(w http.ResponseWriter, err error) error {
	var refused *core.CleanRefused
	switch {
	case errors.Is(err, core.ErrUsageUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
	case errors.Is(err, core.ErrMachineOutdated), errors.As(err, &refused):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		return err
	}
	return nil
}

type apiError struct{ msg string }

func (e *apiError) Error() string { return e.msg }

// runningBinary opens the program this server runs, for its machines to take (they must run
// the same build). On Linux that is /proc/self/exe, the running file itself: when the file on
// disk was replaced without a restart (a copy by hand, `swbctl self-update`), machines still
// get the build the server runs, not one it doesn't, which they would fail to match. Elsewhere,
// the file at os.Executable().
func runningBinary() (*os.File, error) {
	if f, err := os.Open("/proc/self/exe"); err == nil {
		return f, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return os.Open(exe)
}
