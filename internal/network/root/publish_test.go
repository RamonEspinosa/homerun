//go:build linux

package root

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// The service's user and Firecracker's user each control one side.
func TestOnlyTheOpenedSocketIsPublished(t *testing.T) {
	jail, box, secret := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "secret")
	folder, err := os.OpenRoot(box)
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := filepath.Join(jail, "v.sock")
	empty := func(what string) {
		t.Helper()
		if entries, _ := os.ReadDir(box); len(entries) != 0 {
			t.Errorf("%s: %v appeared in the VM's folder", what, entries)
		}
	}

	if ok, err := publish(at, "v.sock", folder, os.Getuid()); ok || err != nil {
		t.Errorf("no socket yet: %v %v", ok, err)
	}
	if err := os.Symlink(secret, at); err != nil {
		t.Fatal(err)
	}
	if ok, err := publish(at, "v.sock", folder, os.Getuid()); ok || err == nil {
		t.Error("a link was published")
	}
	empty("a link")
	if err := os.Rename(secret, at); err != nil {
		t.Fatal(err)
	}
	if ok, err := publish(at, "v.sock", folder, os.Getuid()); ok || err == nil {
		t.Error("a file was published")
	}
	empty("a file")
	if err := os.Remove(at); err != nil {
		t.Fatal(err)
	}

	l, err := net.Listen("unix", at)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// Something that already has the name stays as it is, and is not given away.
	if err := os.WriteFile(filepath.Join(box, "v.sock"), []byte("planted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := publish(at, "v.sock", folder, os.Getuid()); ok || err == nil {
		t.Error("a planted file was taken for the socket")
	}
	if raw, _ := os.ReadFile(filepath.Join(box, "v.sock")); string(raw) != "planted" {
		t.Errorf("the planted file changed: %q", raw)
	}
	if err := os.Remove(filepath.Join(box, "v.sock")); err != nil {
		t.Fatal(err)
	}
	if ok, err := publish(at, "v.sock", folder, os.Getuid()); !ok || err != nil {
		t.Fatalf("a socket was not published: %v %v", ok, err)
	}
	c, err := net.Dial("unix", filepath.Join(box, "v.sock"))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestSharedFilesMustBeReadOnlyForTheVM(t *testing.T) {
	dir, uid, gid := t.TempDir(), os.Getuid(), os.Getgid()
	folder, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	if err := checkShared(folder, uid, gid); err != nil {
		t.Error("they are optional here:", err)
	}
	for _, name := range []string{"vmlinux", "rootfs.img", "runner.img", "cache-base.img"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, x := range []struct {
			mode          os.FileMode
			owner, vmUser int
			ok            bool
		}{
			{0o644, uid, gid, true}, {0o444, uid, gid, true},
			{0o664, uid, gid + 1, true}, // the group is not the VM's
			{0o664, uid, gid, false}, {0o646, uid, gid + 1, false}, {0o644, uid + 1, gid, false},
		} {
			if err := os.Chmod(path, x.mode); err != nil {
				t.Fatal(err)
			}
			if err := checkShared(folder, x.owner, x.vmUser); (err == nil) != x.ok {
				t.Errorf("%s %+v: %v", name, x, err)
			}
			if i, _ := os.Stat(path); i.Mode() != x.mode {
				t.Errorf("%s was changed to %v", name, i.Mode())
			}
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc/passwd", path); err != nil {
			t.Fatal(err)
		}
		if err := checkShared(folder, uid, gid); err == nil {
			t.Errorf("%s may be a link", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}
