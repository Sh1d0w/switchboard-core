package chatdev

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"time"
)

// ctl.sock: the machine agent's line to the launcher (HTTP over the unix socket, mode 0600 in
// the device's runtime folder, which only root and the VM user reach). GET /status; POST
// /stop?by=&reason=; GET /screen streams screen records. Every request counts as the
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
