package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// resourceRoutes: chat resources (core/resources.go; docs/site/reference/client-contract.md,
// "Chat resources"): what runs beside the chats, per chat, project and machine, with Stop,
// Free disk, Prepare now and the set-up-ahead settings.
func (a *API) resourceRoutes(h func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error)) {
	h("GET /api/v1/threads/{id}/resources", func(w http.ResponseWriter, r *http.Request) error {
		rs, err := a.e.ThreadResources(r.PathValue("id"), r.URL.Query().Get("tree") == "1")
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"resources": rs})
		return nil
	})
	h("POST /api/v1/threads/{id}/resources/{kind}/stop", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.StopResource(r.Context(), r.PathValue("id"), r.PathValue("kind"), core.ByUser))
	})
	h("DELETE /api/v1/threads/{id}/resources/{kind}/disk", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.FreeResource(r.Context(), r.PathValue("id"), r.PathValue("kind")))
	})
	h("GET /api/v1/projects/{id}/resources", func(w http.ResponseWriter, r *http.Request) error {
		l, err := a.e.ProjectResources(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, l)
		return nil
	})
	h("POST /api/v1/projects/{id}/resources/{kind}/prepare", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Machines []string `json:"machines"`
		}
		if r.ContentLength != 0 {
			if err := decode(r, &req); err != nil {
				return err
			}
		}
		started, err := a.e.PrepareProject(r.PathValue("id"), r.PathValue("kind"), req.Machines)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"machines": started})
		return nil
	})
	h("POST /api/v1/projects/{id}/resources/stop", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		n, err := a.e.StopAllResources(r.Context(), r.PathValue("id"), "")
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]int{"stopped": n})
		return nil
	})
	h("GET /api/v1/machines/{id}/resources", func(w http.ResponseWriter, r *http.Request) error {
		l, err := a.e.MachineResources(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, l)
		return nil
	})
	h("POST /api/v1/machines/{id}/resources/stop", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Machine(r.PathValue("id")); err != nil {
			return err
		}
		n, err := a.e.StopAllResources(r.Context(), "", r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]int{"stopped": n})
		return nil
	})
	// Set up again (and Check again): probe the machine at once and prepare the kind there
	h("POST /api/v1/machines/{id}/resources/setup", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Kind string `json:"kind"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		c, err := a.e.SetupMachine(r.PathValue("id"), req.Kind)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"capability": c})
		return nil
	})
	h("DELETE /api/v1/machines/{id}/resources/shared/{item}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.RemoveShared(r.PathValue("id"), r.PathValue("item")))
	})
	// The live screen of a chat's Android device (view only; core/screen.go). The client header
	// is required: a web page can't send it without a preflight the server never grants, so
	// no page can read the stream.
	h("GET /api/v1/threads/{id}/resources/android/screen", func(w http.ResponseWriter, r *http.Request) error {
		return a.watchScreen(w, r, core.KindAndroid)
	})
	// The live view of a chat's browser (its page, with the action log: core/browserscreen.go)
	h("GET /api/v1/threads/{id}/resources/browser/screen", func(w http.ResponseWriter, r *http.Request) error {
		return a.watchScreen(w, r, core.KindBrowser)
	})
	// The user's start of a chat's browser: it ends the hold of their own Stop (core/browser.go)
	h("POST /api/v1/threads/{id}/resources/browser/start", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.StartBrowser(r.Context(), r.PathValue("id")))
	})
	// Take control of a chat's browser (core/browsercontrol.go; client-contract.md "Take
	// control"). The client header is required: a web page can't send it without a preflight
	// the server never grants, so no page can drive the browser. Nothing of a body is ever said
	// back or logged: the input can hold passwords.
	h("POST /api/v1/threads/{id}/resources/browser/control", func(w http.ResponseWriter, r *http.Request) error {
		if !clientHeader(w, r) {
			return nil
		}
		var req struct {
			Action  string `json:"action"`
			Viewer  string `json:"viewer"`
			Control string `json:"control"`
		}
		if !decodeInput(w, r, &req) {
			return nil
		}
		thread := r.PathValue("id")
		switch req.Action {
		case "take":
			tok, idle, err := a.e.TakeBrowserControl(r.Context(), thread, req.Viewer, req.Control)
			if err != nil {
				return controlErr(w, err)
			}
			writeJSON(w, 200, map[string]any{"control": tok, "idle_s": idle})
		case "release":
			if _, err := a.e.ThreadResources(thread, false); err != nil {
				return err
			}
			a.e.ReleaseBrowserControl(thread, req.Control)
			writeJSON(w, 200, map[string]any{"control": "", "idle_s": 0})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action is take or release"})
		}
		return nil
	})
	h("POST /api/v1/threads/{id}/resources/browser/input", func(w http.ResponseWriter, r *http.Request) error {
		if !clientHeader(w, r) {
			return nil
		}
		var req struct {
			Control string          `json:"control"`
			Seq     int64           `json:"seq"`
			M       int64           `json:"m"`
			Events  json.RawMessage `json:"events"`
		}
		if !decodeInput(w, r, &req) {
			return nil
		}
		if err := a.e.BrowserInput(r.PathValue("id"), req.Control, req.Seq, req.M, req.Events); err != nil {
			return controlErr(w, err)
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	h("PUT /api/v1/machines/{id}/resources/browser-limit", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Limit int `json:"limit"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if err := a.e.SetBrowserLimit(r.PathValue("id"), req.Limit); err != nil {
			return err
		}
		writeJSON(w, 200, map[string]int{"limit": req.Limit})
		return nil
	})
	h("PUT /api/v1/machines/{id}/resources/android-limit", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Limit int `json:"limit"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if err := a.e.SetAndroidLimit(r.PathValue("id"), req.Limit); err != nil {
			return err
		}
		writeJSON(w, 200, map[string]int{"limit": req.Limit})
		return nil
	})
	h("GET /api/v1/resources", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, a.e.AllResources())
		return nil
	})
	h("GET /api/v1/resources/setup", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, a.e.ResourceSetup())
		return nil
	})
	h("POST /api/v1/resources/setup", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Kind     string   `json:"kind"`
			Machines []string `json:"machines"`
			APIs     []int    `json:"apis"` // android: these versions (default: the kept ones)
			// android: the user accepts the Android SDK licence (shown with the button)
			AcceptLicense bool `json:"accept_license"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Kind == core.KindAndroid && req.AcceptLicense {
			if err := a.e.AcceptAndroidLicense(); err != nil {
				return err
			}
		}
		var started []string
		var err error
		if req.Kind == core.KindAndroid && len(req.APIs) > 0 {
			started, err = a.e.SetupAheadAndroid(req.Machines, req.APIs)
		} else {
			started, err = a.e.SetupAhead(req.Kind, req.Machines)
		}
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"machines": started})
		return nil
	})
	h("GET /api/v1/settings/resources", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, a.e.ResourceSettings())
		return nil
	})
	h("PUT /api/v1/settings/resources", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			DockerKeep          *bool `json:"docker_keep"`
			AndroidKeep         []int `json:"android_keep"`
			AndroidIdleQuietMin *int  `json:"android_idle_quiet_min"`
			BrowserOn           *bool `json:"browser_on"`
			BrowserMemoryGB     *int  `json:"browser_memory_gb"`
			BrowserDiskGB       *int  `json:"browser_disk_gb"`
			BrowserIdleQuietMin *int  `json:"browser_idle_quiet_min"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		s := a.e.ResourceSettings()
		if req.DockerKeep != nil {
			s.DockerKeep = *req.DockerKeep
		}
		if req.AndroidKeep != nil {
			s.AndroidKeep = req.AndroidKeep
		}
		if req.AndroidIdleQuietMin != nil {
			s.AndroidIdleQuietMin = *req.AndroidIdleQuietMin
		}
		if req.BrowserOn != nil {
			s.BrowserOn = *req.BrowserOn
		}
		if req.BrowserMemoryGB != nil {
			s.BrowserMemoryGB = *req.BrowserMemoryGB
		}
		if req.BrowserDiskGB != nil {
			s.BrowserDiskGB = *req.BrowserDiskGB
		}
		if req.BrowserIdleQuietMin != nil {
			s.BrowserIdleQuietMin = *req.BrowserIdleQuietMin
		}
		if err := a.e.SetResourceSettings(s); err != nil {
			return err
		}
		writeJSON(w, 200, s)
		return nil
	})
}

// watchScreen serves the live screen of a chat's resource of a kind (its Android device, its
// browser). The client header is required: a web page can't send it without a preflight the
// server never grants, so no page can read the stream.
func (a *API) watchScreen(w http.ResponseWriter, r *http.Request, kind string) error {
	if r.Header.Get("Switchboard-Client-Api") == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the live screen is for Switchboard's apps (Switchboard-Client-Api header)"})
		return nil
	}
	// a live screen is a device's for as long as its access lasts: revoked, demoted or (an
	// unpaired viewer) enforced, the screen ends — within streamRecheck for a change made on
	// the server's shell, at once for one made here
	r, stop := a.guardStream(r)
	defer stop()
	rc := http.NewResponseController(w)
	begun := false
	err := a.e.WatchScreenKind(r.Context(), r.PathValue("id"), kind, screenFlusher{w: w, rc: rc}, func() {
		begun = true
		core.ScreenHeaders(w.Header())
		w.WriteHeader(http.StatusOK)
		_ = rc.Flush()
	})
	switch {
	case begun || err == nil: // (once the stream has begun, it just ends)
		return nil
	case errors.Is(err, core.ErrScreenTooMany):
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
		return nil
	case errors.Is(err, core.ErrScreenUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return nil
	}
	return err
}

// screenFlusher writes the live screen's records, flushing each through the response's
// controller (which reaches through the gzip layer: it compresses JSON only). Every write
// has a deadline (screenWriteWait): a viewer that stops reading ends its stream, and gives
// back its place among the device's four, instead of holding it, the capture and the
// rotation questions for as long as its connection stays open.
type screenFlusher struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

// screenWriteWait bounds each write to a live screen's viewer (a keep-alive comes every 5 s).
var screenWriteWait = 30 * time.Second

func (f screenFlusher) Write(p []byte) (int, error) {
	if err := f.rc.SetWriteDeadline(time.Now().Add(screenWriteWait)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	return f.w.Write(p)
}
func (f screenFlusher) Flush() error { return f.rc.Flush() }

// clientHeader answers 400 to a request without the client header (false): take control is
// for Switchboard's apps.
func clientHeader(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Switchboard-Client-Api") == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "taking control is for Switchboard's apps (Switchboard-Client-Api header)"})
		return false
	}
	return true
}

// decodeInput reads take control's body (at most sidecar.InputMsgMax), answering a fixed
// 400 when it can't (false): a decoder's error would quote the input.
func decodeInput(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(io.LimitReader(r.Body, sidecar.InputMsgMax+1))
	if err != nil || len(b) > sidecar.InputMsgMax {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "an input message is 128 KB and 64 events at most"})
		return false
	}
	if json.Unmarshal(b, v) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": sidecar.ErrInput.Error()})
		return false
	}
	return true
}

// controlErr answers take control's refusals with their codes.
func controlErr(w http.ResponseWriter, err error) error {
	code := 0
	switch {
	case errors.Is(err, core.ErrInputTooFast), errors.Is(err, core.ErrInputTooMuchText):
		code = http.StatusTooManyRequests
	case errors.Is(err, core.ErrControlNoMachine):
		code = http.StatusServiceUnavailable
	case errors.Is(err, sidecar.ErrInput), errors.Is(err, core.ErrControlNoViewer), errors.Is(err, core.ErrControlUnoffered):
		code = http.StatusBadRequest
	}
	if code == 0 {
		return err // (404, 409 by their kind)
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
	return nil
}
