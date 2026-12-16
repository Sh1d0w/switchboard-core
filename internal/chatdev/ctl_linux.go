package chatdev

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// ctl.sock: the machine agent's line to the launcher (HTTP over the unix socket, mode 0600 in
// the device's runtime folder, which only root and the VM user reach). GET /status; POST
// /stop?by=&reason=; GET /screen streams screen records; POST /rotation?ask=1 says the
// manager asks the chat's adb for the guest's rotation now, POST /rotation?r=0..3 is the
// answer (the frames are turned upright by it; without r: no answer) and ends the question
// (its adb use isn't the chat's: adbUse). Every request counts as the
// machine agent being there (the launcher stops the device when it hasn't been for AgentS).
// Nothing a request carries reaches the emulator: /screen takes no parameters.

func (l *launcher) serveCtl(ln net.Listener) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(l.state())
	})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		by := r.URL.Query().Get("by")
		if by == "" {
			by = ByMachine
		}
		reason := r.URL.Query().Get("reason")
		if len(reason) > 300 {
			reason = reason[:300]
		}
		l.requestStop(by, reason)
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /rotation", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Has("ask") { // (the manager asks the chat's adb now)
			l.adb.begin(time.Now().UnixMilli())
			w.WriteHeader(http.StatusNoContent)
			return
		}
		rot := -1 // (none: the question only ends)
		if q.Has("r") {
			n, err := strconv.Atoi(q.Get("r"))
			if err != nil || n < 0 || n > 3 {
				http.Error(w, "r is 0, 1, 2 or 3", http.StatusBadRequest)
				return
			}
			rot = n
		}
		l.adb.end(time.Now().UnixMilli())
		if hub := l.screen(); hub != nil && rot >= 0 {
			hub.setRotation(rot)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /screen", func(w http.ResponseWriter, r *http.Request) {
		hub := l.screen()
		if hub == nil {
			http.Error(w, "the device isn't running", http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", ScreenType)
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		_ = hub.watch(r.Context(), w, func() { _ = rc.Flush() })
	})
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			l.lastAgt.Store(time.Now().UnixMilli())
			mux.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return context.Background() },
	}
	_ = srv.Serve(ln)
}

// ScreenType is the screen stream's content type.
const ScreenType = sidecar.ScreenType

// screen is the device's screen hub, made once it has booted.
func (l *launcher) screen() *screenHub {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.st.Booted || l.g == nil || l.spec.Mode == "base" {
		return nil
	}
	if l.scr == nil {
		p, _ := ProfileByID(l.spec.Profile)
		l.scr = newScreenHub(l.g.screenshot, p.Width, p.Height)
	}
	return l.scr
}
