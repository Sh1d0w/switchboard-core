package osutil

import "path/filepath"

// XDGDir is an XDG base directory: the variable's value (XDG_DATA_HOME, XDG_CONFIG_HOME,
// XDG_CACHE_HOME, XDG_RUNTIME_DIR) from getenv when it is an absolute path, else fallback. The
// spec says a relative path is invalid and must be ignored, so it never lands a directory
// relative to wherever the program happens to run. fallback may be "" (XDG_RUNTIME_DIR has no
// default).
func XDGDir(getenv func(string) string, name, fallback string) string {
	if d := getenv(name); filepath.IsAbs(d) {
		return d
	}
	return fallback
}
