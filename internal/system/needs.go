package system

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// The installed parts; tests replace them.
var libDir, readyFile = block.Lib, block.Ready

// NeedsRoot says why this version of the program cannot work with the parts that
// are installed for root on this machine, or "". Without any, it has nothing to
// fit: setup installs them.
func NeedsRoot() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	if _, err := os.Stat(libDir); errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	have, err := os.ReadFile(readyFile)
	switch {
	case err != nil:
		return "the installed network block is not running, so it cannot be compared"
	case string(have) != block.Protocol:
		return fmt.Sprintf("it needs version %s of the root helper, and version %s is installed", block.Protocol, have)
	}
	for _, name := range []string{"firecracker", "jailer"} {
		if _, err := image.Tool(libDir, name); err != nil {
			return "it brings another version of Firecracker, which isolates the jobs"
		}
	}
	return ""
}

// Unfixed says what the root helper that is installed does not stop yet, or "". An
// update of the program alone does not replace that helper, and works with it.
func Unfixed() string {
	raw, err := os.ReadFile(filepath.Join(libDir, filepath.Base(block.Helper)))
	switch {
	case errors.Is(err, fs.ErrNotExist): // nothing is installed
		return ""
	case err != nil:
		return fmt.Sprintf("the installed root helper cannot be read, so it is not certain that it has the latest security fixes: %v", err)
	case !bytes.Contains(raw, []byte(block.StrictARP)):
		return "a job can still cut this machine off from its network by flooding it"
	case !bytes.Contains(raw, []byte(block.LoadedAgain)):
		return "if another program removes the firewall rules while a job runs, they are not loaded again until the next one starts"
	}
	return ""
}

// CheckPrograms looks for what the root helper runs. Small server images lack
// some of it, and a failure half-way through setup would be harder to understand.
func CheckPrograms() error {
	return checkPrograms(filepath.SplitList("/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"))
}

func checkPrograms(folders []string) error {
	var missing []string
	for _, p := range []struct{ name, pkg string }{
		{"nft", "nftables"}, {"ip", "iproute2 (Fedora: iproute)"}, {"sysctl", "procps (Fedora: procps-ng)"}, {"systemctl", "systemd"},
	} {
		found := false
		for _, dir := range folders {
			info, err := os.Stat(filepath.Join(dir, p.name))
			found = found || err == nil && !info.IsDir()
		}
		if !found {
			missing = append(missing, fmt.Sprintf("%s, from the package %s", p.name, p.pkg))
		}
	}
	if missing == nil {
		return nil
	}
	return fmt.Errorf("this machine lacks %s. Install that with its package manager (apt or dnf) and run setup again", strings.Join(missing, "; "))
}
