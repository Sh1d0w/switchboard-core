package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The client API's levels on the wire (docs/site/reference/versions.md). Every response says
// which client levels this server serves; a client says which level it speaks, and one older
// than the server still serves is refused here, so nothing depends on a client being careful.
const (
	// APIRangeHeader is on every response: "<api_min>-<api>", e.g. "1-2".
	APIRangeHeader = "Switchboard-Api"
	// ClientAPIHeader is the level a client speaks (its core.APIVersion, for swbctl). No header
	// (apps from before the range, browsers, scripts) is allowed; a value that isn't a whole
	// number is ignored, as if absent.
	ClientAPIHeader = "Switchboard-Client-Api"
)

// TooOldText is the 426's error for a client that speaks level c.
func TooOldText(c int) string {
	return fmt.Sprintf("this app is too old for this server (it speaks level %d; the server needs %d or newer): update the app", c, core.APIMin)
}

// apiLevels sets the Switchboard-Api header on every response and answers 426 Upgrade
// Required to a request whose Switchboard-Client-Api is below core.APIMin. /health and /whoami
// still answer such a client (with the header), so it can say which versions are involved.
// Machines' routes (/machine/…) never get the 426: machines are matched by protocol and build
// (core.ProtocolVersion, core.SameBuild), not by the client API's level.
func apiLevels(next http.Handler) http.Handler {
	levels := apiRange()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(APIRangeHeader, levels)
		if v := r.Header.Get(ClientAPIHeader); v != "" && !discovery(r) && !strings.HasPrefix(r.URL.Path, "/machine/") {
			if c, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && c < core.APIMin {
				writeJSON(w, http.StatusUpgradeRequired, map[string]string{"error": TooOldText(c)})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// apiRange is the Switchboard-Api header's value: "<api_min>-<api>".
func apiRange() string { return fmt.Sprintf("%d-%d", core.APIMin, core.APIVersion) }

// discovery: the two requests a client makes to learn the server's levels.
func discovery(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		(r.URL.Path == "/api/v1/health" || r.URL.Path == "/api/v1/whoami")
}
