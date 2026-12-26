package tart

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test program is also the stand-in for tart. What it prints, its exit codes
// and which calls it refuses follow the source of Tart 2.43.0
// (github.com/openai/tart, commit 8d593cd): Sources/tart/Commands/*.swift and
// VMStorageHelper.swift. What a real Mac does beyond that is in
// docs/first-mac-run.md.
//
// A "VM" is a folder and a process. In place of the guest, a few commands of ours
// run on this machine, in that folder.
func TestMain(m *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "tart":
		os.Exit(fakeTart(os.Args[1:]))
	case "softnet":
		fmt.Println("softnet 0.26.0")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeVM is a VM's config.json here. Tart's own has other fields; the backend only
// looks whether the file is there.
type fakeVM struct {
	OS          string
	CPU, Memory int
	Disk        int
	Serial      string // a macOS VM's identity, which clone copies
}

// failure is how tart ends after an error: its text on stderr, and 1 or 2.
type failure struct {
	text string
	code int
}

func fakeTart(args []string) (code int) {
	home := os.Getenv("TART_HOME")
	defer func() {
		if f, ok := recover().(failure); ok {
			fmt.Fprintln(os.Stderr, f.text)
			code = f.code
		}
	}()
	fail := func(code int, text string, args ...any) { panic(failure{fmt.Sprintf(text, args...), code}) }
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("2.43.0")
		return 0
	}
	if home == "" {
		fail(1, "the tests must never use the user's own VMs")
	}
	note(home, strings.Join(args, " "))
	dir := func(name string) string { return filepath.Join(home, "vms", name) }
	open := func(name string) (vm fakeVM) {
		raw, err := os.ReadFile(filepath.Join(dir(name), "config.json"))
		if err != nil {
			fail(2, "the specified VM %q does not exist", name)
		}
		_ = json.Unmarshal(raw, &vm)
		return vm
	}
	write := func(name string, vm fakeVM) {
		raw, _ := json.Marshal(vm)
		_ = os.MkdirAll(dir(name), 0o755)
		_ = os.WriteFile(filepath.Join(dir(name), "config.json"), raw, 0o644)
	}
	pid := func(name string) int { // Tart asks who holds the lock of config.json
		raw, _ := os.ReadFile(filepath.Join(dir(name), "pid"))
		n, _ := strconv.Atoi(string(raw))
		if n == 0 || syscall.Kill(n, 0) != nil {
			return 0
		}
		return n
	}
	cached := func(ref string) string { return filepath.Join(home, "cache", "OCIs", ref) }
	switch args[0] {
	case "pull":
		if strings.Contains(args[1], "missing") {
			fail(1, "failed to pull")
		}
		_ = os.MkdirAll(cached(args[1]), 0o755)
		fmt.Println("pulling manifest...")
	case "fqn":
		if _, err := os.Stat(cached(args[1])); err != nil {
			fail(1, "not cached")
		}
		name, _, _ := strings.Cut(args[1], ":")
		fmt.Println(name + "@sha256:" + strings.Repeat("ab", 32))
	case "clone":
		vm := fakeVM{OS: "linux", Disk: 20}
		if strings.Contains(args[1], "/") {
			if strings.Contains(args[1], "macos") {
				vm.OS, vm.Serial = "darwin", "as downloaded"
			}
		} else {
			vm = open(args[1])
		}
		if _, err := os.Stat(dir(args[2])); err == nil {
			fail(1, "VM %q already exists", args[2])
		}
		write(args[2], vm)
	case "set":
		vm := open(args[1])
		rest := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--random-serial" })
		if len(rest) < len(args) && vm.OS == "darwin" {
			vm.Serial = rand.Text()
		}
		for i := 2; i+1 < len(rest); i += 2 {
			n, _ := strconv.Atoi(rest[i+1])
			switch rest[i] {
			case "--cpu":
				vm.CPU = n
			case "--memory":
				vm.Memory = n
			case "--disk-size":
				vm.Disk = n
			default:
				fail(64, "Error: Unknown option '%s'", rest[i])
			}
		}
		if vm.OS == "darwin" && (vm.CPU < 2 || vm.Memory < 4096) {
			fail(1, "LessThanMinimalResourcesError")
		}
		write(args[1], vm)
	case "rename":
		if _, err := os.Stat(dir(args[1])); err != nil {
			fail(64, "Error: failed to rename a non-existent local VM: %s", args[1])
		}
		if _, err := os.Stat(dir(args[2])); err == nil {
			fail(64, "Error: failed to rename VM %s, target VM %s already exists, delete it first!", args[1], args[2])
		}
		if err := os.Rename(dir(args[1]), dir(args[2])); err != nil {
			fail(1, "%v", err)
		}
		if flag(home, "slow-rename") {
			time.Sleep(300 * time.Millisecond)
		}
	case "delete":
		for _, name := range args[1:] {
			open(name)
			if flag(home, "delete-fails") {
				fail(1, "the disk does not answer")
			}
			if pid(name) != 0 {
				fail(2, "VM %q is running", name)
			}
			_ = os.RemoveAll(dir(name))
		}
	case "stop":
		open(args[1])
		p := pid(args[1])
		if p == 0 {
			fail(2, "VM %q is not running", args[1])
		}
		if args[2] != "--timeout" {
			fail(64, "Error: Unknown option '%s'", args[2])
		}
		seconds, _ := strconv.Atoi(args[3])
		_ = syscall.Kill(p, syscall.SIGINT)
		for end := time.Now().Add(time.Duration(seconds) * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if pid(args[1]) == 0 {
				return 0
			}
		}
		_ = syscall.Kill(p, syscall.SIGKILL)
	case "run":
		return fakeRun(home, dir(args[1]), open(args[1]), args[1:], fail)
	case "exec":
		rest := args[1:]
		interactive := rest[0] == "-i"
		if interactive {
			rest = rest[1:]
		}
		vm := open(rest[0])
		if pid(rest[0]) == 0 {
			fail(2, "VM %q is not running", rest[0])
		}
		if _, err := os.Stat(filepath.Join(dir(rest[0]), "agent")); err != nil {
			fail(1, "Failed to connect to the VM using its control socket: connection refused, is the Tart Guest Agent running?")
		}
		return fakeGuest(home, dir(rest[0]), vm, interactive, rest[1:])
	default:
		fail(64, "Error: Unexpected argument '%s'", args[0])
	}
	return 0
}

// note appends a call to a file that tests read.
func note(home, line string) {
	f, err := os.OpenFile(filepath.Join(home, "calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		fmt.Fprintln(f, strings.ReplaceAll(line, "\n", "\\n"))
		f.Close()
	}
}

func flag(home, name string) bool { _, err := os.Stat(filepath.Join(home, name)); return err == nil }

// fakeRun is the process of a VM. It ends with 0 when the guest shuts down or
// after SIGINT, as tart does.
func fakeRun(home, dir string, vm fakeVM, args []string, fail func(int, string, ...any)) int {
	if flag(home, "key-locked") {
		fail(1, "Failed to generate keypair")
	}
	if vm.OS == "darwin" {
		var others []string
		all, _ := filepath.Glob(filepath.Join(home, "vms", "*", "agent"))
		for _, a := range all {
			var other fakeVM
			raw, _ := os.ReadFile(filepath.Join(filepath.Dir(a), "config.json"))
			_ = json.Unmarshal(raw, &other)
			if other.OS == "darwin" {
				others = append(others, filepath.Base(filepath.Dir(a)))
			}
		}
		if len(others) >= 2 {
			fail(1, "The number of VMs exceeds the system limit (other running VMs: %s)", strings.Join(others, ", "))
		}
	}
	interrupt := make(chan os.Signal, 1)
	if flag(home, "hangs") {
		signal.Ignore(syscall.SIGINT)
	} else {
		signal.Notify(interrupt, syscall.SIGINT)
	}
	_ = os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "args"), []byte(strings.Join(args, "\n")), 0o644)
	if !flag(home, "no-agent") {
		time.Sleep(20 * time.Millisecond) // it boots
		_ = os.WriteFile(filepath.Join(dir, "agent"), nil, 0o644)
	}
	defer os.Remove(filepath.Join(dir, "agent"))
	// Never left behind by a test that failed.
	for end := time.Now().Add(time.Minute); time.Now().Before(end); {
		select {
		case <-interrupt:
			return 0
		case <-time.After(5 * time.Millisecond):
		}
		if flag(dir, "guest-off") || !flag(dir, "config.json") {
			return 0
		}
	}
	return 1
}

// fakeGuest answers a command in the guest. Only job.sh really runs; it must not
// get near this machine's own sudo.
func fakeGuest(home, dir string, vm fakeVM, interactive bool, command []string) int {
	if slices.Equal(command, []string{"true"}) {
		return 0
	}
	script, rest := command[2], command[3:]
	want := []string{"/bin/bash", "-lc"}
	if vm.OS == "darwin" {
		want = []string{"/bin/zsh", "-lc"}
		script, rest = command[3], command[4:]
	}
	if !slices.Equal(command[:2], want) {
		fmt.Fprintln(os.Stderr, "no such shell")
		return 127
	}
	switch script {
	case jobScript:
		guest := filepath.Join(dir, "guest")
		_ = os.MkdirAll(filepath.Join(guest, "actions-runner"), 0o755)
		runner := filepath.Join(guest, "actions-runner", "run.sh")
		body, err := os.ReadFile(filepath.Join(home, "run.sh"))
		if err != nil {
			body = []byte("#!/bin/sh\nexit 0\n")
		}
		_ = os.WriteFile(runner, body, 0o755)
		script = strings.ReplaceAll(jobScript, "sudo -n shutdown -h now", "touch '"+dir+"/guest-off'")
		if strings.Contains(script, "sudo") || strings.Contains(script, "shutdown") {
			fmt.Fprintln(os.Stderr, "the test would touch this machine")
			return 1
		}
		cmd := exec.Command("/bin/bash", "-c", script)
		cmd.Env = []string{"HOME=" + guest, "PATH=/usr/bin:/bin"}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if interactive {
			cmd.Stdin = os.Stdin
		}
		if err := cmd.Run(); err != nil {
			return cmd.ProcessState.ExitCode()
		}
		return 0
	case prepareLinux, prepareMacOS:
		rest = rest[len(rest)-2:]
		if (script == prepareMacOS) != (vm.OS == "darwin") || flag(home, "prepare-fails") {
			fmt.Println("E: Unable to locate package")
			return 100
		}
		_ = os.WriteFile(filepath.Join(dir, "prepared"), []byte(strings.Join(rest, "\n")), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "guest-off"), nil, 0o644)
		fmt.Println("== DNS\nprepared")
		return 0
	}
	if interactive {
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
	// The network check, or the test job: say what the test wants to hear.
	token := ""
	for line := range strings.Lines(script) {
		f := strings.Fields(line)
		if v, ok := strings.CutPrefix(line, "token="); ok {
			token = strings.TrimSpace(v)
		}
		if len(f) > 3 && f[0] == "try" && !strings.HasPrefix(f[1], "$") {
			result := "blocked"
			if f[2] == "web" || flag(home, "open") {
				result = "reached"
			}
			fmt.Println("proof", token, "probe", f[1], result)
		}
		if len(f) > 1 && f[0] == "finish" && f[1] != "()" {
			fmt.Println("proof", token, "end", f[1])
		}
	}
	if strings.Contains(script, "== Xcode") {
		if flag(home, "test-fails") {
			fmt.Println("docker: not found")
			return 127
		}
		fmt.Println("passed", token)
	}
	return 0
}
