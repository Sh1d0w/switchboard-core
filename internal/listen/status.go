package listen

// Status is one mesh listener as Settings → Server shows it.
type Status struct {
	Interface string   `json:"interface"`
	Port      int      `json:"port"`
	Addresses []string `json:"addresses"` // ip:port it listens on now
	Sources   []string `json:"sources"`   // the networks connections may come from
	Up        bool     `json:"up"`
	Error     string   `json:"error,omitempty"`
}
