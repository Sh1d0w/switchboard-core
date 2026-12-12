package chatdev

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
)

// A device's files are an Android Virtual Device (AVD) folder: config.ini (written here),
// the emulator's own state files, and the writable disks as qcow2 overlays. Measured with
// emulator 37.3.10 (spike S1): the emulator keeps a device's writes in <disk>.qcow2 overlays
// over userdata-qemu.img (itself qcow2), cache.img and encryptionkey.img, with
// folder-relative backing names. A base device is booted once and cleanly shut down; a
// chat's device is a thin copy of it: the three disks made as qcow2 files whose backing is
// the base's overlays (read-only), on which the emulator adds its own overlay. A thin copy
// takes under a megabyte and cold-boots in 16 to 20 s.

// Profile is a device shape.
type Profile struct {
	ID      string `json:"id"`   // phone | phone_hd | tablet
	Name    string `json:"name"` // "Phone"
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Density int    `json:"density"`
}

// Profiles are the device shapes offered (the first is the default).
var Profiles = []Profile{
	{ID: "phone", Name: "Phone", Width: 720, Height: 1600, Density: 320},
	{ID: "phone_hd", Name: "Phone, full HD", Width: 1080, Height: 2400, Density: 420},
	{ID: "tablet", Name: "Tablet", Width: 1200, Height: 1920, Density: 240},
}

// DefaultProfile is the phone.
const DefaultProfile = "phone"

// ProfileByID finds a profile.
func ProfileByID(id string) (Profile, bool) {
	for _, p := range Profiles {
		if p.ID == id {
			return p, true
		}
	}
	return Profile{}, false
}

// The device's guest: memory and CPUs (design D10).
const (
	guestMemMB = 3072
	guestCPUs  = 4
	dataSize   = "6G"
)

// avdName is the AVD's name inside every device folder.
const avdName = "dev"

// avdDir is the AVD folder of a device folder.
func avdDir(dev string) string { return filepath.Join(dev, "avd", avdName+".avd") }

// writeAVD writes a device folder's AVD files (dev: the folder here; view: the same folder
// as its unit sees it): avd/dev.ini, avd/dev.avd/config.ini, and the home and runtime
// folders the emulator writes. The image is found through the SDK folder
// (ANDROID_SDK_ROOT), by a relative image.sysdir.
func writeAVD(dev, view string, api int, p Profile) error {
	ad := avdDir(dev)
	for _, d := range []string{ad, filepath.Join(dev, "home", ".android"), filepath.Join(dev, "run")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	ini := "avd.ini.encoding=UTF-8\npath=" + avdDir(view) + "\ntarget=android-" + strconv.Itoa(api) + "\n"
	if err := os.WriteFile(filepath.Join(dev, "avd", avdName+".ini"), []byte(ini), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(ad, "config.ini"), []byte(avdConfig(api, p)), 0o644)
}

func avdConfig(api int, p Profile) string {
	lines := []string{
		"avd.ini.encoding=UTF-8",
		"AvdId=" + avdName,
		"avd.ini.displayname=" + avdName,
		"PlayStore.enabled=false",
		"abi.type=x86_64",
		"hw.cpu.arch=x86_64",
		"hw.cpu.ncore=" + strconv.Itoa(guestCPUs),
		"hw.ramSize=" + strconv.Itoa(guestMemMB),
		"hw.lcd.width=" + strconv.Itoa(p.Width),
		"hw.lcd.height=" + strconv.Itoa(p.Height),
		"hw.lcd.density=" + strconv.Itoa(p.Density),
		"hw.keyboard=yes",
		"hw.gpu.enabled=yes",
		"hw.gpu.mode=swiftshader",
		"hw.audioInput=no",
		"hw.audioOutput=no",
		"hw.sdCard=no",
		"hw.camera.back=none",
		"hw.camera.front=none",
		"disk.dataPartition.size=" + dataSize,
		"image.sysdir.1=" + imageSysdir(api),
		"tag.id=google_apis",
		"tag.display=Google APIs",
		"fastboot.forceColdBoot=yes",
		"fastboot.forceFastBoot=no",
	}
	return strings.Join(lines, "\n") + "\n"
}

// thinDisks are the disks a thin copy layers over its lower device.
var thinDisks = []string{"userdata-qemu.img", "encryptionkey.img", "cache.img"}

// thinCopy makes dev a thin copy of the device lower (a cleanly shut down base; lowerView:
// where the unit sees it): its AVD files, the emulator's small state files, and the disks as
// qcow2 overlays of lower's.
func thinCopy(lower, lowerView, dev, view string, api int, p Profile) error {
	if err := writeAVD(dev, view, api, p); err != nil {
		return err
	}
	la, da := avdDir(lower), avdDir(dev)
	for _, f := range []string{"emulator-user.ini"} {
		if b, err := os.ReadFile(filepath.Join(la, f)); err == nil {
			if err := os.WriteFile(filepath.Join(da, f), b, 0o644); err != nil {
				return err
			}
		}
	}
	if err := copyTree(filepath.Join(la, "modem_simulator"), filepath.Join(da, "modem_simulator")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, d := range thinDisks {
		size, _, _, _, err := chatvm.Qcow2Info(filepath.Join(la, d+".qcow2"))
		if err != nil {
			return fmt.Errorf("the base device's %s: %w", d, err)
		}
		backing := filepath.Join(avdDir(lowerView), d+".qcow2")
		if err := chatvm.CreateQcow2(filepath.Join(da, d), size, backing, "qcow2"); err != nil {
			return err
		}
	}
	return nil
}

// copyTree copies a small folder (regular files and folders only).
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		t := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(t, 0o755)
		case d.Type().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(t, b, 0o644)
		}
		return nil
	})
}

// dirSize is the space a folder takes on disk (allocated blocks, so sparse disks count as
// what they hold).
func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			n += allocated(fi)
		}
		return nil
	})
	return n
}
