package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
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
		if r.Header.Get("Switchboard-Client-Api") == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the live screen is for Switchboard's apps (Switchboard-Client-Api header)"})
			return nil
		}
		rc := http.NewResponseController(w)
		begun := false
		err := a.e.WatchScreen(r.Context(), r.PathValue("id"), screenFlusher{w: w, rc: rc}, func() {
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
		if err := a.e.SetResourceSettings(s); err != nil {
			return err
		}
		writeJSON(w, 200, s)
		return nil
	})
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
