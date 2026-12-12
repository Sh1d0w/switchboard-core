package chatdev

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
)

// The pins: which Android emulator, system images and platform tools this swbctl downloads,
// each by URL, size and SHA-256 (android.lock, compiled in). Only scripts/bump-android
// writes the file: it reads Google's repository manifests, downloads each archive, checks
// Google's own SHA-1 and records the SHA-256 (one reviewed commit per bump). Machines
// verify size and SHA-256 before unpacking anything.

//go:embed android.lock
var lockJSON []byte

// Archive is one pinned download.
type Archive struct {
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	SHA1   string `json:"sha1"` // Google's, from its manifest (the bump checks it)
}

// Emulator is the pinned emulator.
type Emulator struct {
	Version string `json:"version"` // 37.3.10
	Build   string `json:"build"`   // 16970787
	Archive
}

// SystemImage is one pinned Google APIs x86_64 image.
type SystemImage struct {
	API      int    `json:"api"`
	Name     string `json:"name"`     // "Android 15"
	Revision int    `json:"revision"` // Google's package revision
	Archive
}

// PlatformTools is the pinned platform-tools (adb, mounted into the chats).
type PlatformTools struct {
	Version string `json:"version"`
	Archive
}

// Lock is android.lock.
type Lock struct {
	Emulator      Emulator      `json:"emulator"`
	PlatformTools PlatformTools `json:"platform_tools"`
	Images        []SystemImage `json:"images"`
	DefaultAPI    int           `json:"default_api"`
}

var pins = func() Lock {
	var l Lock
	if err := json.Unmarshal(lockJSON, &l); err != nil {
		panic("chatdev: android.lock: " + err.Error())
	}
	if err := l.check(); err != nil {
		panic("chatdev: android.lock: " + err.Error())
	}
	return l
}()

// Pins is the compiled-in lock.
func Pins() Lock { return pins }

func (l Lock) check() error {
	all := []Archive{l.Emulator.Archive, l.PlatformTools.Archive}
	for _, im := range l.Images {
		if im.API <= 0 || im.Revision <= 0 || im.Name == "" {
			return fmt.Errorf("image %d: api, revision and name are required", im.API)
		}
		all = append(all, im.Archive)
	}
	for _, a := range all {
		if a.URL == "" || a.Size <= 0 || len(a.SHA256) != 64 {
			return fmt.Errorf("%q: url, size and sha256 are required", a.URL)
		}
	}
	if l.Emulator.Version == "" {
		return fmt.Errorf("emulator: version is required")
	}
	if _, ok := l.Image(l.DefaultAPI); !ok {
		return fmt.Errorf("default_api %d isn't pinned", l.DefaultAPI)
	}
	return nil
}

// Image is the pinned image of an API level.
func (l Lock) Image(api int) (SystemImage, bool) {
	i := slices.IndexFunc(l.Images, func(im SystemImage) bool { return im.API == api })
	if i < 0 {
		return SystemImage{}, false
	}
	return l.Images[i], true
}

// APIs are the pinned API levels, in order.
func (l Lock) APIs() []int {
	var out []int
	for _, im := range l.Images {
		out = append(out, im.API)
	}
	slices.Sort(out)
	return out
}

// ImageID names an image's folder: api-rev (a bump makes a new one).
func (im SystemImage) ImageID() string {
	return strconv.Itoa(im.API) + "-r" + strconv.Itoa(im.Revision)
}
