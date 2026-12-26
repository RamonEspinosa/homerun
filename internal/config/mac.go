package config

import (
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/RamonEspinosa/homerun/internal/app"
)

// Mac is what a Mac needs besides the common settings.
type Mac struct {
	// Label is what workflows put in runs-on for a job in a macOS VM.
	Label    string `json:"macos_label"`
	CPUs     int    `json:"macos_cpus"`
	MemoryMB int    `json:"macos_memory_mb"`
	// Image and LinuxImage are what VMs are made from: a name in a registry.
	// Image can also be ImageAuto or ImageOff.
	Image      string `json:"macos_image"`
	LinuxImage string `json:"linux_image"`
	// Login is how the user wants the Mac to be logged in after a restart.
	Login string `json:"login,omitempty"`
}

const (
	// ImageAuto picks the Xcode image for this Mac's version of macOS.
	ImageAuto = "auto"
	// ImageOff takes no macOS jobs, which saves the large image.
	ImageOff = "off"

	LoginAutomatic = "automatic"
	LoginManual    = "manual"

	// MacOSLimit is how many macOS VMs Apple lets run at once on one Mac.
	MacOSLimit = 2
)

// DefaultMac returns the settings for a new Mac.
func DefaultMac() *Mac {
	return &Mac{Label: "ci-macos-arm64", CPUs: 4, MemoryMB: 8192, Image: ImageAuto, LinuxImage: "ghcr.io/cirruslabs/ubuntu:24.04"}
}

func init() {
	if runtime.GOOS == "darwin" {
		Keys = keysOnMac(Keys)
	}
}

func keysOnMac(keys []Key) []Key {
	keys = slices.DeleteFunc(slices.Clone(keys), func(k Key) bool { return k.Name == "cache" })
	return append(keys, macKeys...)
}

var macKeys = []Key{
	{"macos_label", "what workflows put in runs-on for a macOS job"},
	{"macos_cpus", "CPU cores per macOS job"},
	{"macos_memory_mb", "memory per macOS job, in MB"},
	{"macos_image", "the macOS image: auto, off (no macOS jobs) or a name in a registry"},
	{"linux_image", "the image of Linux jobs: a name in a registry"},
	{"login", "after a restart: automatic or manual login"},
}

var imageRE = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+(:[A-Za-z0-9._-]+)?(@sha256:[0-9a-f]{64})?$`)

func (m *Mac) validate(linuxLabel string) error {
	switch {
	case !labelRE.MatchString(m.Label):
		return errors.New("macos_label may hold letters, digits, dots, dashes and underscores, up to 64")
	case hostedRE.MatchString(m.Label):
		return fmt.Errorf("macos_label %q is used by GitHub's own runners; pick another, such as ci-macos-arm64", m.Label)
	case strings.EqualFold(m.Label, linuxLabel):
		return errors.New("label and macos_label must differ: they choose between a Linux and a macOS VM")
	case m.CPUs < 2:
		return errors.New("macos_cpus must be at least 2")
	case m.MemoryMB < 4096:
		return errors.New("macos_memory_mb must be at least 4096")
	case m.Image != ImageAuto && m.Image != ImageOff && !imageRE.MatchString(m.Image):
		return fmt.Errorf("macos_image must be %s, %s or a name in a registry, such as ghcr.io/cirruslabs/macos-tahoe-xcode:latest", ImageAuto, ImageOff)
	case !imageRE.MatchString(m.LinuxImage):
		return errors.New("linux_image must be a name in a registry, such as ghcr.io/cirruslabs/ubuntu:24.04")
	case m.Login != "" && m.Login != LoginAutomatic && m.Login != LoginManual:
		return fmt.Errorf("login must be %q or %q", LoginAutomatic, LoginManual)
	}
	return nil
}

func (m *Mac) get(key string) (string, bool) {
	if m == nil {
		return "", false
	}
	switch key {
	case "macos_label":
		return m.Label, true
	case "macos_cpus":
		return strconv.Itoa(m.CPUs), true
	case "macos_memory_mb":
		return strconv.Itoa(m.MemoryMB), true
	case "macos_image":
		return m.Image, true
	case "linux_image":
		return m.LinuxImage, true
	case "login":
		return m.Login, true
	}
	return "", false
}

func (m *Mac) set(key, value string, number func(*int) error) error {
	switch key {
	case "macos_label":
		m.Label = value
	case "macos_cpus":
		return number(&m.CPUs)
	case "macos_memory_mb":
		return number(&m.MemoryMB)
	case "macos_image":
		m.Image = value
	case "linux_image":
		m.LinuxImage = value
	case "login":
		m.Login = value
	}
	return nil
}

// Pools lists the kinds of jobs this machine takes.
func (s Settings) Pools() []string {
	if s.Mac != nil && s.Mac.Image != ImageOff {
		return []string{"", PoolMacOS}
	}
	return append([]string{""}, s.SizeNames()...)
}

// PoolLabel is what runs-on says for a pool. Like PoolName, it also answers for a
// size that is not listed any more, whose registrations are still to be removed.
func (s Settings) PoolLabel(pool string) string {
	switch {
	case pool == PoolMacOS && s.Mac != nil:
		return s.Mac.Label
	case pool == "" || pool == PoolMacOS:
		return s.Label
	}
	return s.Label + "-" + pool
}

// PoolName is ScaleSetName for a pool. No pool's name may start with another's
// and a dash, because runners are told apart by such a beginning.
func (s Settings) PoolName(pool string) string {
	if pool == "" {
		return s.ScaleSetName()
	}
	return app.Name + "-" + pool + "-" + s.Machine
}

// Budget is the CPU and memory that all jobs share.
func (h Hardware) Budget() (cpus, memoryMB int) { return h.CPUs, h.MemoryMB - reserveMB }
