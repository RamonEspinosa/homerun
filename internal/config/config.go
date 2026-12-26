// Package config holds the settings file, the folders the program uses and the
// job limit derived from the machine.
package config

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/RamonEspinosa/homerun/internal/app"
)

// Paths are the folders of one installation, all outside the repository.
type Paths struct {
	ConfigDir string // settings and credential
	StateDir  string // what the service must remember
}

// DefaultPaths follows the XDG folders. The CONFIG_DIR and STATE_DIR variables
// of app.Env override them.
func DefaultPaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("cannot find your home folder: %w", err)
	}
	pick := func(override, xdg string, fallback ...string) string {
		if v := os.Getenv(app.Env(override)); v != "" {
			return v
		}
		if v := os.Getenv(xdg); filepath.IsAbs(v) {
			return filepath.Join(v, app.Name)
		}
		return filepath.Join(append([]string{home}, append(fallback, app.Name)...)...)
	}
	p := Paths{
		ConfigDir: pick("CONFIG_DIR", "XDG_CONFIG_HOME", ".config"),
		StateDir:  pick("STATE_DIR", "XDG_STATE_HOME", ".local", "state"),
	}
	if p.ConfigDir, err = filepath.Abs(p.ConfigDir); err != nil {
		return Paths{}, err
	}
	p.StateDir, err = filepath.Abs(p.StateDir)
	return p, err
}

func (p Paths) SettingsFile() string   { return filepath.Join(p.ConfigDir, "settings.json") }
func (p Paths) CredentialFile() string { return filepath.Join(p.ConfigDir, "credential.json") }
func (p Paths) StateFile() string      { return filepath.Join(p.StateDir, "state.json") }
func (p Paths) LogFile() string        { return filepath.Join(p.StateDir, "service.log") }
func (p Paths) LockFile() string       { return filepath.Join(p.StateDir, "service.lock") }

const (
	PrestartAuto = "auto"
	PrestartOff  = "off"

	CacheAuto = "auto"
	CacheOff  = "off"

	UpdatesAuto = "auto"
	UpdatesOff  = "off"

	DispatchScaleSet = "scaleset"
	DispatchPolling  = "polling"
)

// Settings is the content of the one settings file.
type Settings struct {
	// Machine is a random ID that keeps this machine's names on GitHub apart
	// from other machines'. It is not the hostname, which would be published.
	Machine string `json:"machine"`
	// Repos lists "owner/repo" for single repos and "org" for organizations.
	Repos []string `json:"repos"`
	// Public has those of them that may send jobs although they are public, in small
	// letters, with GitHub's number. It is in a file of its own; see PublicFile.
	Public map[string]int64 `json:"-"`
	// PublicProblem says why that file could not be read.
	PublicProblem string `json:"-"`
	// Label is what workflows put in runs-on.
	Label string `json:"label"`
	// MaxJobs limits jobs running at once on this machine; 0 derives it.
	MaxJobs     int `json:"max_jobs"`
	JobCPUs     int `json:"job_cpus"`
	JobMemoryMB int `json:"job_memory_mb"`
	// Prestart keeps one VM booted and waiting, for jobs to start sooner.
	Prestart string `json:"prestart"`
	// Cache lets jobs start with what earlier ones left; see Caches.
	Cache    string `json:"cache"`
	Dispatch string `json:"dispatch"`
	// Mac holds what only a Mac needs; nil elsewhere. The settings above are
	// then for its Linux jobs.
	Mac *Mac `json:"mac,omitempty"`
	// Updates says whether newer releases are installed without being asked.
	Updates string `json:"updates"`
	// RunnerUpdates is UpdatesOff if GitHub's runner must stay as it is. Otherwise it is
	// empty and not in the file: earlier versions refuse one with it.
	RunnerUpdates string `json:"runner_updates,omitempty"`
	// Sizes are for jobs that ask for them with a label of their own. Earlier
	// versions refuse a file with it, so it is only there if someone made one.
	Sizes map[string]Size `json:"sizes,omitempty"`
}

// Defaults returns settings for a new machine.
func Defaults() Settings {
	id := make([]byte, 4)
	_, _ = rand.Read(id)
	var mac *Mac
	if runtime.GOOS == "darwin" {
		mac = DefaultMac()
	}
	return Settings{
		Mac:         mac,
		Machine:     hex.EncodeToString(id),
		Repos:       []string{},
		Label:       defaultLabel(runtime.GOARCH),
		JobCPUs:     2,
		JobMemoryMB: 3072,
		Prestart:    PrestartAuto,
		Cache:       CacheAuto,
		Dispatch:    DispatchScaleSet,
		Updates:     UpdatesAuto,
	}
}

// defaultLabel names Linux jobs, which run on a Mac, too.
func defaultLabel(goarch string) string {
	if goarch == "amd64" {
		goarch = "x64"
	}
	return "ci-linux-" + goarch
}

// Load reads the settings; a missing file returns fs.ErrNotExist.
func Load(p Paths) (Settings, error) {
	raw, err := os.ReadFile(p.SettingsFile())
	if err != nil {
		return Settings{}, err
	}
	s := Defaults()
	s.Machine = ""
	file := struct {
		*Settings
		Mode any `json:"mode"` // written by earlier versions; means nothing now
	}{Settings: &s}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return Settings{}, fmt.Errorf("the settings file %s is not valid: %w", p.SettingsFile(), err)
	}
	if err := s.Validate(); err != nil {
		return Settings{}, fmt.Errorf("the settings file %s is not valid: %w", p.SettingsFile(), err)
	}
	s.loadPublic(p)
	return s, nil
}

// LoadOrDefault returns defaults for a new machine when there is no file yet.
func LoadOrDefault(p Paths) (Settings, error) {
	s, err := Load(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Defaults(), nil
	}
	return s, err
}

// Save validates and atomically replaces the settings file.
func Save(p Paths, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if err := s.savePublic(p); err != nil {
		return err
	}
	return WriteJSON(p.SettingsFile(), s)
}

// WriteJSON is WriteFile for a value.
func WriteJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(path, append(raw, '\n'))
}

// WriteFile atomically writes a file only the current user can read, creating
// its folder as private too.
func WriteFile(path string, data []byte) error { return writeFile(path, data, true) }

// WriteJSONUnsynced is WriteJSON without waiting for the disk, which can take
// half a minute while a slow one is busy. The file outlives this process, but
// after a power cut it may be missing or empty.
func WriteJSONUnsynced(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(raw, '\n'), false)
}

func writeFile(path string, data []byte, sync bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil && sync {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

var (
	machineRE = regexp.MustCompile(`^[a-z0-9]{4,16}$`)
	labelRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	ownerRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,38}$`)
	repoRE    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	// Labels that GitHub gives its own runners, or every self-hosted one.
	hostedRE = regexp.MustCompile(`(?i)^(ubuntu|windows|macos)-|^self-hosted$`)
)

func (s Settings) Validate() error {
	if !machineRE.MatchString(s.Machine) {
		return errors.New("machine must be 4 to 16 lowercase letters or digits")
	}
	if !labelRE.MatchString(s.Label) {
		return errors.New("label may hold letters, digits, dots, dashes and underscores, up to 64")
	}
	if hostedRE.MatchString(s.Label) {
		return fmt.Errorf("label %q is used by GitHub's own runners; pick another, such as ci-linux-arm64", s.Label)
	}
	seen := map[string]bool{}
	for _, r := range s.Repos {
		if _, err := ParseTarget(r); err != nil {
			return err
		}
		k := strings.ToLower(r)
		if seen[k] {
			return fmt.Errorf("%s is listed twice", r)
		}
		seen[k] = true
	}
	switch {
	case s.MaxJobs < 0 || s.MaxJobs > 1000:
		return errors.New("max_jobs must be between 1 and 1000, or auto")
	case s.JobCPUs < 1:
		return errors.New("job_cpus must be at least 1")
	case s.JobMemoryMB < 1024:
		return errors.New("job_memory_mb must be at least 1024")
	case s.Prestart != PrestartAuto && s.Prestart != PrestartOff:
		return fmt.Errorf("prestart must be %q or %q", PrestartAuto, PrestartOff)
	case s.Cache != CacheAuto && s.Cache != CacheOff:
		return fmt.Errorf("cache must be %q or %q", CacheAuto, CacheOff)
	case s.Dispatch != DispatchScaleSet && s.Dispatch != DispatchPolling:
		return fmt.Errorf("dispatch must be %q or %q", DispatchScaleSet, DispatchPolling)
	case s.RunnerUpdates != "" && s.RunnerUpdates != UpdatesOff:
		return fmt.Errorf("runner_updates must be %q or %q", UpdatesAuto, UpdatesOff)
	case s.Updates != UpdatesAuto && s.Updates != UpdatesOff:
		return fmt.Errorf("updates must be %q or %q", UpdatesAuto, UpdatesOff)
	}
	if err := s.validateSizes(); err != nil {
		return err
	}
	if s.Mac != nil {
		return s.Mac.validate(s.Label)
	}
	return nil
}

// Key describes one setting the config command can change.
type Key struct{ Name, Help string }

var Keys = []Key{
	{"max_jobs", "jobs at once, over all repos: a number, or auto"},
	{"job_cpus", "CPU cores per job, unless its label asks for another size"},
	{"job_memory_mb", "memory per job, in MB, likewise"},
	{"prestart", "auto (keep one VM waiting when memory allows) or off"},
	{"cache", "auto (jobs start with the packages and Docker layers of earlier ones) or off"},
	{"label", "what workflows put in runs-on"},
	{"dispatch", "how jobs are found: scaleset (recommended) or polling, which works without caches"},
	{"updates", "auto (install new versions of this program when no job runs) or off"},
	{"runner_updates", "auto (get new versions of GitHub's runner) or off, and then GitHub stops giving jobs after about two months"},
}

func (s Settings) Get(key string) (string, error) {
	switch key {
	case "max_jobs":
		if s.MaxJobs == 0 {
			return "auto", nil
		}
		return strconv.Itoa(s.MaxJobs), nil
	case "job_cpus":
		return strconv.Itoa(s.JobCPUs), nil
	case "job_memory_mb":
		return strconv.Itoa(s.JobMemoryMB), nil
	case "prestart":
		return s.Prestart, nil
	case "cache":
		if s.Mac == nil {
			return s.Cache, nil
		}
	case "label":
		return s.Label, nil
	case "mode": // of earlier versions
		return "", errors.New("there is no setting \"mode\" any more: every job starts fresh, in a new VM")
	case "dispatch":
		return s.Dispatch, nil
	case "updates":
		return s.Updates, nil
	case "runner_updates":
		if s.Mac == nil {
			return map[bool]string{true: UpdatesAuto, false: UpdatesOff}[s.KeepsRunner()], nil
		}
	}
	if v, ok := s.Mac.get(key); ok {
		return v, nil
	}
	names := make([]string, len(Keys))
	for i, k := range Keys {
		names[i] = k.Name
	}
	return "", fmt.Errorf("there is no setting %q; choose one of: %s", key, strings.Join(names, ", "))
}

// Caches reports whether jobs may start with what earlier ones left. VMs on a
// Mac keep nothing yet, so a Mac has no such setting.
func (s Settings) Caches() bool { return s.Mac == nil && s.Cache != CacheOff }

// KeepsRunner reports whether newer versions of GitHub's runner are fetched. It does not
// depend on Updates. A Mac's runners come with its images.
func (s Settings) KeepsRunner() bool { return s.Mac == nil && s.RunnerUpdates != UpdatesOff }

func (s *Settings) Set(key, value string) error {
	if _, err := s.Get(key); err != nil {
		return err
	}
	next := *s
	if s.Mac != nil {
		mac := *s.Mac
		next.Mac = &mac
	}
	number := func(dst *int) error {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return fmt.Errorf("%s must be a whole number of at least 1", key)
		}
		*dst = n
		return nil
	}
	var err error
	switch key {
	case "max_jobs":
		if value == "auto" {
			next.MaxJobs = 0
		} else {
			err = number(&next.MaxJobs)
		}
	case "job_cpus":
		err = number(&next.JobCPUs)
	case "job_memory_mb":
		err = number(&next.JobMemoryMB)
	case "prestart":
		next.Prestart = value
	case "cache":
		next.Cache = value
	case "label":
		next.Label = value
	case "dispatch":
		next.Dispatch = value
	case "updates":
		next.Updates = value
	case "runner_updates":
		if next.RunnerUpdates = value; value == UpdatesAuto {
			next.RunnerUpdates = ""
		}
	default:
		err = next.Mac.set(key, value, number)
	}
	if err == nil {
		err = next.Validate()
	}
	if err != nil {
		return err
	}
	*s = next
	return nil
}

// ScaleSetName names this machine's scale set, and prefixes its runners.
func (s Settings) ScaleSetName() string { return app.Name + "-" + s.Machine }

// HasRepo reports whether the target is listed.
func (s Settings) HasRepo(name string) bool { return s.index(name) >= 0 }

func (s Settings) index(name string) int {
	return slices.IndexFunc(s.Repos, func(r string) bool { return strings.EqualFold(r, name) })
}

// AddRepo reports false when the target is already listed.
func (s *Settings) AddRepo(name string) bool {
	if s.HasRepo(name) {
		return false
	}
	s.Repos = append(slices.Clone(s.Repos), name)
	return true
}

// RemoveRepo returns the listed spelling, or "" when it is not listed.
func (s *Settings) RemoveRepo(name string) string {
	i := s.index(name)
	if i < 0 {
		return ""
	}
	found := s.Repos[i]
	s.Repos = slices.Delete(slices.Clone(s.Repos), i, i+1)
	s.AllowPublic(found, 0)
	return found
}

// Target is one listed repo or organization. Pool tells apart the kinds of jobs
// that a machine takes from it: PoolMacOS, or the name of a size. It is empty for
// Linux jobs of the usual size, and never typed by users.
type Target struct{ Owner, Repo, Pool string }

// PoolMacOS is the pool of jobs that run in a macOS VM.
const PoolMacOS = "macos"

// ID is the target's name with its pool, to tell registrations apart.
func (t Target) ID() string {
	if t.Pool == "" {
		return t.String()
	}
	return t.String() + "@" + t.Pool
}

// In returns the target for another pool.
func (t Target) In(pool string) Target {
	t.Pool = pool
	return t
}

// ParseID reads what ID wrote.
func ParseID(id string) (Target, error) {
	name, pool, has := strings.Cut(id, "@")
	if has && !sizeRE.MatchString(pool) || pool == "linux" {
		return Target{}, fmt.Errorf("%q names an unknown kind of job", id)
	}
	t, err := ParseTarget(name)
	return t.In(pool), err
}

func (t Target) IsOrg() bool { return t.Repo == "" }

func (t Target) String() string {
	if t.IsOrg() {
		return t.Owner
	}
	return t.Owner + "/" + t.Repo
}

func (t Target) URL() string { return "https://github.com/" + t.String() }

// ParseTarget accepts "owner/repo", "org" or a github.com link to either.
func ParseTarget(in string) (Target, error) {
	s := strings.TrimSpace(in)
	for _, prefix := range []string{"https://github.com/", "http://github.com/", "github.com/", "git@github.com:"} {
		s = strings.TrimPrefix(s, prefix)
	}
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
	owner, repo, isRepo := strings.Cut(s, "/")
	if !ownerRE.MatchString(owner) || isRepo && (!repoRE.MatchString(repo) || repo == "." || repo == "..") {
		return Target{}, fmt.Errorf("%q is not a repo or organization; write owner/repo, or just the organization's name", in)
	}
	return Target{Owner: owner, Repo: repo}, nil
}
