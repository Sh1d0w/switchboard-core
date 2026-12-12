package chatdev

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"time"
)

// ctl.sock: the machine agent's line to the launcher (HTTP over the unix socket, mode 0600 in
// the device's runtime folder, which only root and the VM user reach). GET /status; POST
// /stop?by=&reason=; GET /screen streams screen records; POST /rotation?r=0..3 is the guest's
// display rotation (the frames are turned upright by it), with before= and since=: the last
// adb use before the manager asked the chat's adb for it, and when it asked (its own
// question isn't the chat's use; without r, only that). Every request counts as the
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
		rot := -1 // (none: only the adb use handed back)
		if q.Has("r") {
			n, err := strconv.Atoi(q.Get("r"))
			if err != nil || n < 0 || n > 3 {
				http.Error(w, "r is 0, 1, 2 or 3", http.StatusBadRequest)
				return
			}
			rot = n
		}
		before, err1 := strconv.ParseInt(q.Get("before"), 10, 64)
		since, err2 := strconv.ParseInt(q.Get("since"), 10, 64)
		if err1 == nil && err2 == nil {
			takeBackADB(&l.lastADB, before, since)
		}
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
const ScreenType = "application/vnd.switchboard.screen"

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
