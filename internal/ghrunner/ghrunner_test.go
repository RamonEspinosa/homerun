package ghrunner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/image"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"2.340.0", "2.339.1", true}, {"2.339.10", "2.339.9", true}, {"2.339.1", "2.339.1", false}, {"2.9.0", "2.10.0", false},
		{"2.1.0", "", true}, {"", "2.1.0", false}, {"../x", "", false}, {"2.1", "", false}} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestOnlyACheckedArchiveOfGitHubIsTaken(t *testing.T) {
	const content = "the archive"
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	var reply, body string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Header.Get("Authorization") != "" {
			t.Error("a credential was sent")
		}
		switch q.URL.Path {
		case "/latest":
			fmt.Fprint(w, reply)
		case "/tags/v2.340.0":
		case "/tags/v2.341.0":
			http.NotFound(w, q)
		case "/tags/v2.500.0":
			http.Error(w, "", http.StatusBadGateway)
		case "/dl/v2.350.0/actions-runner-linux-" + arch() + "-2.350.0.tar.gz":
			fmt.Fprint(w, "the")
			w.(http.Flusher).Flush()
			<-q.Context().Done()
		case "/plain":
			http.Redirect(w, q, "http://example.invalid/", http.StatusFound)
		default:
			fmt.Fprint(w, body)
		}
	}))
	defer srv.Close()
	oldAPI, oldDownload, oldTransport := api, download, client.Transport
	defer func() { api, download, client.Transport = oldAPI, oldDownload, oldTransport }()
	api, download, client.Transport = srv.URL+"/latest", srv.URL+"/dl/", srv.Client().Transport

	name := "actions-runner-linux-" + arch() + "-2.340.0.tar.gz"
	answer := func(tag, name, url, digest string, size int) string {
		return fmt.Sprintf(`{"tag_name":%q,"published_at":"2026-12-16T14:41:58Z","assets":[{"name":%q,"browser_download_url":%q,"digest":%q,"size":%d}]}`, tag, name, url, digest, size)
	}
	good := srv.URL + "/dl/v2.340.0/" + name
	for what, r := range map[string]string{
		"no checksum":      answer("v2.340.0", name, good, "", 11),
		"another checksum": answer("v2.340.0", name, good, "sha512:"+sum, 11),
		"another place":    answer("v2.340.0", name, "https://example.invalid/"+name, "sha256:"+sum, 11),
		"another file":     answer("v2.340.0", "x"+name, good, "sha256:"+sum, 11),
		"a bad version":    answer("v2.340.0; rm -rf /", name, good, "sha256:"+sum, 11),
		"a huge file":      answer("v2.340.0", name, good, "sha256:"+sum, maxArchive+1),
		"nonsense":         "<html>",
	} {
		reply = r
		if got, err := Latest(t.Context()); err == nil {
			t.Errorf("%s: %+v", what, got)
		}
	}
	reply = answer("v2.340.0", name, good, "sha256:"+sum, len(content))
	r, err := Latest(t.Context())
	if err != nil || r.Version != "2.340.0" || r.Published.IsZero() {
		t.Fatal(r, err)
	}
	to := filepath.Join(t.TempDir(), "a")
	for _, body = range []string{"the archivE", content + "x", content[1:]} {
		if err := r.Fetch(t.Context(), to); err == nil {
			t.Errorf("%q was taken", body)
		}
		if _, err := os.Stat(to); err == nil {
			t.Error("it was left there")
		}
	}
	body = content
	old := syscall.Umask(0o077) // as the service has it
	defer syscall.Umask(old)
	if err := r.Fetch(t.Context(), to); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(to); len(raw) != 512 || !strings.HasPrefix(string(raw), content) {
		t.Errorf("%d bytes", len(raw))
	}
	if i, err := os.Stat(to); err != nil || i.Mode().Perm() != 0o644 {
		t.Errorf("a VM cannot read it: %v %v", i.Mode(), err)
	}
	for v, want := range map[string]bool{"2.340.0": false, "2.341.0": true} {
		if gone, err := Withdrawn(t.Context(), v); err != nil || gone != want {
			t.Error(v, gone, err)
		}
	}

	// The first runner of an image without one: the image names the checksum, and what
	// GitHub says of it does not count.
	reply = "<html>"
	pin := image.Runner{Version: "2.340.0", File: image.File{Size: int64(len(content)), SHA256: sum}}
	first, err := First(pin)
	if err != nil || first.URL != good {
		t.Fatal(first, err)
	}
	if err := first.Fetch(t.Context(), to); err != nil {
		t.Error(err)
	}
	// It is there, from a try that failed later, so nothing is downloaded. A damaged one is.
	first.URL = srv.URL + "/tags/v2.341.0"
	if err := first.Fetch(t.Context(), to); err != nil {
		t.Errorf("downloaded again: %v", err)
	}
	raw, _ := os.ReadFile(to)
	raw[0]++
	_ = os.WriteFile(to, raw, 0o644)
	if err := first.Fetch(t.Context(), to); !errors.Is(err, ErrGone) {
		t.Errorf("a damaged one was taken: %v", err)
	}
	pin.SHA256 = strings.Repeat("0", 64)
	other, _ := First(pin)
	if err := other.Fetch(t.Context(), to); !errors.Is(err, ErrWrong) {
		t.Errorf("a wrong checksum: %v", err)
	}
	if _, err := os.Stat(to); err == nil {
		t.Error("it was left there")
	}
	// One that stalls ends long before the time for all of it.
	stall = 100 * time.Millisecond
	defer func() { stall = time.Minute }()
	pin.Version = "2.350.0"
	slow, _ := First(pin)
	ended := make(chan error, 1)
	go func() { ended <- slow.Fetch(t.Context(), to) }()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "stalled") {
			t.Errorf("a download that stalls: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a download that stalls goes on")
	}
	other.URL = srv.URL + "/tags/v2.341.0"
	if err := other.Fetch(t.Context(), to); !errors.Is(err, ErrGone) {
		t.Errorf("not there: %v", err)
	}
	for _, bad := range []image.Runner{{Version: "../2.1.0", File: image.File{Size: 1, SHA256: sum}}, {Version: "2.1.0", File: image.File{Size: 1, SHA256: "x"}},
		{Version: "2.1.0", File: image.File{SHA256: sum}}, {Version: "2.1.0", File: image.File{Size: maxArchive + 1, SHA256: sum}}} {
		if r, err := First(bad); err == nil {
			t.Errorf("%+v was taken: %+v", bad, r)
		}
	}
	if gone, err := Withdrawn(t.Context(), "2.500.0"); err == nil || gone {
		t.Error("an unclear answer counts as withdrawn")
	}
	r.URL = srv.URL + "/plain"
	if err := r.Fetch(context.Background(), to); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Error("it left TLS:", err)
	}
}

// A slow line gets the archive in several tries, each from where the last one ended.
func TestADownloadGoesOnWhereItEnded(t *testing.T) {
	content := strings.Repeat("0123456789", 300)
	pin := func(version, text string) Release {
		return Release{Version: version, Size: int64(len(text)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(text)))}
	}
	var ranges []string
	var cut int          // the answer ends after so many bytes, 0 for none
	var ignore, odd bool // the range is ignored, or answered with another one
	var status int       // instead of an answer
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		ranges = append(ranges, q.Header.Get("Range"))
		if status != 0 {
			http.Error(w, "", status)
			status = 0
			return
		}
		if ignore {
			q.Header.Del("Range")
		}
		at := 0
		if _, err := fmt.Sscanf(q.Header.Get("Range"), "bytes=%d-", &at); err == nil {
			said := at
			if odd {
				said, at = 0, 0
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", said, len(content)-1, len(content)))
			w.Header().Set("Content-Length", fmt.Sprint(len(content)-at))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		}
		if cut > 0 && at+cut < len(content) {
			fmt.Fprint(w, content[at:at+cut])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		fmt.Fprint(w, content[at:])
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	defer srv.Close()
	transport := client.Transport
	defer func() { client.Transport = transport }()
	client.Transport = srv.Client().Transport

	for name, c := range map[string]struct {
		change func()
		asked  string
	}{
		"in parts":            {func() {}, "[ bytes=1000- bytes=2000-]"},
		"the range is unread": {func() { cut, ignore = 0, true }, "[ bytes=1000-]"},
		"another range":       {func() { cut, odd = 0, true }, "[ bytes=1000- ]"},
		"no such range":       {func() { cut, status = 0, http.StatusRequestedRangeNotSatisfiable }, "[ bytes=1000- ]"},
	} {
		dir := t.TempDir()
		to := filepath.Join(dir, "a")
		r := pin("2.340.0", content)
		r.URL = srv.URL
		ranges, cut, ignore, odd, status = nil, 1000, false, false, 0
		if err := r.Fetch(t.Context(), to); err == nil {
			t.Fatalf("%s: it was cut", name)
		}
		if _, err := os.Stat(to); err == nil {
			t.Errorf("%s: a part is taken for the whole", name)
		}
		c.change()
		for range 2 {
			if r.Fetch(t.Context(), to) == nil {
				break
			}
		}
		if raw, err := os.ReadFile(to); err != nil || !strings.HasPrefix(string(raw), content) || int64(len(raw)) != r.size() {
			t.Errorf("%s: %d bytes, %v", name, len(raw), err)
		}
		if got := fmt.Sprint(ranges); got != c.asked {
			t.Errorf("%s: asked for %s, not %s", name, got, c.asked)
		}
		if left, _ := os.ReadDir(dir); len(left) != 1 {
			t.Errorf("%s: left %v", name, left)
		}
	}

	// A part that was damaged says nothing against the file at GitHub.
	dir := t.TempDir()
	to := filepath.Join(dir, "a")
	r := pin("2.340.0", content)
	r.URL = srv.URL
	cut, ignore, odd, status = 1000, false, false, 0
	_ = r.Fetch(t.Context(), to)
	parts, _ := filepath.Glob(to + ".*")
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	_ = os.WriteFile(parts[0], []byte(strings.Repeat("x", 1000)), 0o600)
	cut = 0
	if err := r.Fetch(t.Context(), to); err != nil {
		t.Error(err)
	}
	// A wrong file is refused, whether it came at once or in parts, and leaves nothing.
	wrong := pin("2.341.0", strings.Repeat("9", len(content)))
	wrong.URL = srv.URL
	cut = 1000
	for range 3 {
		if err := wrong.Fetch(t.Context(), to); err == nil {
			t.Fatal("a wrong file was taken")
		}
	}
	cut = 0
	if err := wrong.Fetch(t.Context(), to); !errors.Is(err, ErrWrong) {
		t.Error(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	// The part of another version goes when the next one comes.
	cut = 1000
	_ = wrong.Fetch(t.Context(), to)
	cut = 0
	if err := r.Fetch(t.Context(), to); err != nil {
		t.Error(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("left %v", left)
	}
	_ = os.WriteFile(filepath.Join(dir, ArchiveFile+".x.part"), nil, 0o600)
	_ = os.Remove(to)
	if err := Uninstall(dir); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("a part survives uninstall")
	}
}

func TestStoreKeepsOnlyWhatItNames(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runner")
	s := Open(dir)
	put := func(v string) *Runner {
		if err := os.MkdirAll(filepath.Dir(s.Path(v)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.Path(v), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
		sum, err := image.Sum(s.Path(v))
		if err != nil {
			t.Fatal(err)
		}
		return &Runner{Version: v, Disk: sum}
	}
	a, b, c := put("2.1.0"), put("2.2.0"), put("2.3.0")
	if err := s.Change(func(st *State) {
		st.Good, st.Next = b, c
		st.Bad = map[string]time.Time{"2.0.0": time.Now().Add(-time.Hour), "2.4.0": time.Now().Add(time.Hour)}
	}); err != nil {
		t.Fatal(err)
	}
	if s.Usable(a) == nil || s.Usable(b) != nil || s.Usable(c) != nil {
		t.Error("the wrong disks are there")
	}
	st := s.Read()
	if len(st.Bad) != 1 || st.Bad["2.4.0"].IsZero() {
		t.Error(st.Bad)
	}
	for own, want := range map[string]string{"2.1.0": "2.2.0", "2.2.0": "2.2.0", "2.9.0": "2.9.0"} {
		if got, r := st.Best(own); got != want || (r != nil) != (own == "2.1.0") {
			t.Error(own, got, r)
		}
	}
	// The version names a folder.
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"good":{"version":"../../x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if s.Read().Good != nil {
		t.Error("a strange version was believed")
	}
	mine := filepath.Join(dir, "mine")
	_ = os.WriteFile(mine, nil, 0o600)
	if err := Uninstall(dir); err != nil {
		t.Error(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Error(left)
	}
	_ = os.Remove(mine)
	if err := Uninstall(dir); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the folder is still there")
	}
}

// A script must not get anything but a version and a checksum from GitHub's answer.
func TestScripts(t *testing.T) {
	r := Release{Version: "2.340.0", SHA256: strings.Repeat("a", 64), Size: 5}
	if s := r.Build(); !strings.HasPrefix(s, "size=5 sum=aaaa") || !strings.Contains(s, "sha256sum --check") {
		t.Error(s)
	}
	if s := Try("2.340.0"); !strings.HasPrefix(s, "version=2.340.0\n") || !strings.Contains(s, `echo "works $version"`) {
		t.Error(s)
	}
}
