//go:build vm && linux

package firecracker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/cache"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/network/rootless"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// What a typical web project does: install its packages, and build an image that
// installs them again. The script stands for the runner, so it calls the hook.
const workload = `
exec > >(sudo tee /dev/ttyS0 >/dev/null) 2>&1
set -eu
trap 'echo "FAILED: $BASH_COMMAND"' ERR
work=/opt/actions-runner/_work
mkdir -p $work/_temp $work/r/r
now() { date +%s%N; }
step() { echo "STEP $1 $((($(now) - since) / 1000000)) ms"; since=$(now); }
since=$(now)
GITHUB_JOB=x GITHUB_WORKFLOW_REF=y GITHUB_WORKSPACE=$work/r/r /usr/lib/ci-runners/job-started.sh
step cache
cd $work/r/r
test -z "$(ls -A)"
test -z "$(docker ps -aq)$(docker volume ls -q)"
test ! -e $work/_ci/pnpm/evil || echo "EVIL found"
cat > package.json <<'J'
{"name":"sample","private":true,"dependencies":{"react":"19.2.0","react-dom":"19.2.0"},
"devDependencies":{"typescript":"5.9.3","vite":"7.1.12","vitest":"4.0.3","prettier":"3.6.2"}}
J
npm install --silent --no-fund --no-audit --prefix ~/tools pnpm@10.20.0 >/dev/null
step tools
~/tools/node_modules/.bin/pnpm install --silent --ignore-scripts --no-frozen-lockfile
step pnpm
cat > Dockerfile <<'D'
FROM node:24-alpine
WORKDIR /app
COPY package.json ./
RUN npm install --silent --ignore-scripts --no-fund --no-audit
COPY source.txt ./
RUN cp source.txt built.txt
D
date > source.txt # every run changes the source, as a real one does
docker build --progress plain -t sample . > ~/build.txt 2>&1 || { tail -n 15 ~/build.txt; false; }
step docker
docker run -d --name left -v left:/data sample sleep 1000 >/dev/null
EXTRA
# More than one cache may take, in a container. It reserves the space only.
docker run --rm sample fallocate -l ROOMMBM /app/coverage
echo "ROOM $(df -m --output=avail $work/r | tail -n 1) MB"
df -m $work/r | tail -n 1
step end
head -c EXTRAMBM /dev/urandom > $work/_ci/pnpm/big
step "to write EXTRAMB MB more"
echo "WORKED $(date +%s.%N)"
sleep 1
`

// TestCacheInVMs measures the same work without a cache, on a first run and on a
// second, and checks that a pull request changes nothing. GitHub's answers are faked.
//
//	HOMERUN_IMAGE_DIR=... HOMERUN_TOOLS_DIR=... go test -tags vm -v -timeout 60m -run Cache ./internal/firecracker
//
// HOMERUN_VM_EXTRA_MB lets each job add that much to its cache at the very end,
// and HOMERUN_VM_FIRST_ONLY=1 ends the test after the job without a cache.
// With TMPDIR=/dev/shm all disks are in memory; HOMERUN_VM_KEEP_MB=1024 then
// makes do with less free space than the usual 3 GB. It takes about 3.5 GB of memory.
// Jobs behind the real network block may use 256 MB more than their VM's memory,
// disk buffers included, which slows down such writes. To see that without root:
//
//	systemd-run --user --scope -p MemoryMax=2304M -p MemorySwapMax=0 go test ...
func TestCacheInVMs(t *testing.T) {
	tools, dir := os.Getenv("HOMERUN_TOOLS_DIR"), t.TempDir()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	n := rootless.New(filepath.Join(dir, "net"), func() (string, error) { return image.Tool(tools, "slirp4netns") }, []string{"o/r"})
	keep := 3 << 10
	if mb, err := strconv.Atoi(os.Getenv("HOMERUN_VM_KEEP_MB")); err == nil {
		keep = mb
	}
	b := New(Options{Net: n, Dir: dir, KeepDiskMB: keep, Log: log, Files: func() (f Files, err error) {
		if f.Image, err = image.Open(os.Getenv("HOMERUN_IMAGE_DIR")); err == nil {
			f.Firecracker, err = image.Tool(tools, "firecracker")
		}
		return f, err
	}})
	store := filepath.Join(dir, CacheDir)
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	limit, most, size, err := cache.Sizes(store, MaxScratchMB)
	if err != nil {
		t.Fatal(err)
	}
	saved := &watch{seen: map[string]time.Time{}}
	caches, err := cache.Open(cache.Options{Dir: store, LimitMB: limit, MaxMB: most, DiskMB: size, KeepDiskMB: keep, Log: slog.New(saved),
		Trusted: func(ctx context.Context, j runner.Job) error { return cache.Trusted(ctx, answers{}, j) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	if p, err := b.ProveBlocked(t.Context()); err != nil {
		t.Fatal(err)
	} else if err := p.Check(); err != nil {
		t.Fatal(err)
	}
	if err := b.Configure(runner.Setup{Limit: 1, CPUs: 2, MemoryMB: 2048, Cache: true, Targets: []string{"o/r"}}); err != nil {
		t.Fatal(err)
	}
	more := os.Getenv("HOMERUN_VM_EXTRA_MB")
	if more == "" {
		more = "0"
	}
	run := func(name, event, extra string) string {
		t.Helper()
		room := "16" // without a cache, it is what the machine has
		if b.o.Cache != nil {
			room = strconv.Itoa(most + 1024) // not limit: that is for all caches, and on a large disk more than a job's disk has
		}
		v, err := b.boot(t.Context(), b.newID(), 2, 2048)
		if err != nil {
			t.Fatal(err)
		}
		v.Runner, v.Target = name, "o/r"
		j := runner.Job{Repo: "o/r", Workflow: "o/r/.github/workflows/ci.yml@refs/heads/main", Name: "check", Event: event, Run: 1}
		b.JobStarted(name, j)
		if err := v.run(t.Context(), request{Script: strings.NewReplacer("ROOMMB", room, "EXTRAMB", more, "EXTRA", extra).Replace(workload), LateCache: true}); err != nil {
			t.Fatal(err)
		}
		// Copy the console while it is there: the VM's folder goes with it.
		waited := v.Wait(t.Context())
		ended := time.Now()
		console, _ := os.ReadFile(filepath.Join(v.Dir, "console.log"))
		j.Result = "succeeded"
		b.JobEnded(name, j)
		if err := v.Destroy(t.Context()); err != nil {
			t.Error(err)
		}
		if b.o.Cache != nil && event == "push" {
			for at := range 600 {
				if when, ok := saved.at("cache updated"); ok && when.After(ended) {
					t.Logf("%s: saved after %.1f s", name, when.Sub(ended).Seconds())
					break
				}
				if at == 599 {
					t.Error("not saved")
				}
				time.Sleep(time.Second)
			}
		}
		if !strings.Contains(string(console), "STEP end") {
			t.Fatalf("%s: the work failed (the VM's end: %v):\n%s", name, waited, console)
		}
		if at := regexp.MustCompile(`ROOM +([0-9]+) MB`).FindSubmatch(console); at != nil && b.o.Cache != nil {
			// The file system itself takes about 1/60, also of a scratch disk.
			if left, _ := strconv.Atoi(string(at[1])); left < MaxScratchMB-MaxScratchMB/60 {
				t.Errorf("%s: only %d MB were left for the job", name, left)
			}
		}
		if at := regexp.MustCompile(`WORKED ([0-9.]+)`).FindSubmatch(console); at != nil {
			seconds, _ := strconv.ParseFloat(string(at[1]), 64)
			t.Logf("%s: the VM ended %.1f s after its work", name, float64(ended.UnixMilli())/1000-seconds)
		}
		if waited != nil || !v.clean && b.o.Cache != nil {
			t.Errorf("%s: %v, clean %v\n%s", name, waited, v.clean, console)
		}
		for _, line := range regexp.MustCompile(`(?m)^(STEP|ROOM|Cache:|EVIL|/dev|going on|FAILED).*$`).FindAllString(string(console), -1) {
			t.Logf("%s: %s", name, strings.TrimSpace(line))
		}
		for _, p := range []string{"*/*.img", "*/*.next"} {
			found, _ := filepath.Glob(filepath.Join(store, "disks", p))
			for _, f := range found {
				t.Logf("%s: the cache takes %d MB", name, allocated(f)>>20)
			}
		}
		return string(console)
	}
	run("none", "push", "")
	if os.Getenv("HOMERUN_VM_FIRST_ONLY") != "" {
		return
	}
	b.o.Cache = caches
	const evil = "touch $work/_ci/pnpm/evil; docker tag sample evil"
	run("first", "push", "")
	run("second", "push", "")
	run("pull-request", "pull_request", evil)
	out := run("third", "push", "docker images -q evil | sed 's/^/EVIL image /'")
	if strings.Contains(out, "EVIL") {
		t.Error("a pull request changed the cache")
	}
	if !strings.Contains(out, "found the cache") {
		t.Error("the third run had no cache")
	}
}

// answers are what GitHub would say: its part is faked here, the decision is not.
type answers struct{}

func (answers) DefaultBranch(context.Context, string) (string, error) { return "main", nil }
func (answers) Run(_ context.Context, repo string, id int64) (r githubapi.Run, err error) {
	r.ID, r.Event, r.HeadBranch, r.Path = id, "push", "main", ".github/workflows/ci.yml"
	r.HeadRepository.FullName = repo
	return r, nil
}

// watch notes when the cache logs something.
type watch struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (w *watch) at(message string) (time.Time, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	when, ok := w.seen[message]
	return when, ok
}
func (w *watch) Enabled(context.Context, slog.Level) bool { return true }
func (w *watch) WithAttrs([]slog.Attr) slog.Handler       { return w }
func (w *watch) WithGroup(string) slog.Handler            { return w }
func (w *watch) Handle(ctx context.Context, r slog.Record) error {
	w.mu.Lock()
	w.seen[r.Message] = r.Time
	w.mu.Unlock()
	return slog.NewTextHandler(os.Stderr, nil).Handle(ctx, r)
}
