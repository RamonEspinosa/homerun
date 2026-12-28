// Package fake is a stand-in for GitHub's releases, for tests. As at GitHub, the
// files come from a second server, which must not get the credential.
package fake

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// Token is the only credential that the server takes.
const Token = "sample-release-credential"

type Server struct {
	URL string

	mu      sync.Mutex
	index   []byte
	sig     []byte
	number  int64
	assets  map[string][]byte // "tag/name"
	ids     []string
	Hidden  bool // the credential does not cover the repo
	NoFiles bool // the credential lacks "Contents: read"
	Public  bool // the repo can be read without a credential, too
	// Cut ends each answer after so many bytes; 0 does not.
	Cut  int
	Hang bool // the second server never answers
	// Trickle is a wait after every byte that the second server sends.
	Trickle time.Duration
	// NoRange ignores requests for a part, and NoDigest hides GitHub's checksums.
	NoRange, NoDigest bool
	Requests          []string // for files, with the range asked for
	Leaked            bool     // the second server got the credential
}

// Set changes the server's behaviour.
func (s *Server) Set(f func(*Server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// New starts a server for the repo o/project, and lets this program use it.
func New(t testing.TB) *Server {
	open, signers := release.Open, release.Signers
	release.Open, release.Signers = "test", Owner().Line()
	t.Cleanup(func() { release.Open, release.Signers = open, signers })
	s := &Server{assets: map[string][]byte{}}
	storage := httptest.NewServer(http.HandlerFunc(s.file))
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.api(w, r, storage.URL) }))
	t.Cleanup(func() { api.Close(); storage.Close() })
	s.URL = api.URL
	return s
}

// Source is a client for the server.
func (s *Server) Source() release.Source {
	api := githubapi.New(credential.Credential{Token: secret.New(Token)})
	api.Base = s.URL
	return release.Source{API: api, Repo: config.Target{Owner: "o", Repo: "project"}, Stall: 300 * time.Millisecond}
}

// Put adds or replaces a file of a release, and returns what an index says of it.
func (s *Server) Put(tag, name string, content []byte) release.File {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tag + "/" + name
	if _, ok := s.assets[k]; !ok {
		s.ids = append(s.ids, k)
	}
	s.assets[k] = content
	sum := sha256.Sum256(content)
	return release.File{Asset: name, File: image.File{Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}}
}

// Publish replaces the index and signs it. Unless x says otherwise, it has the
// next number and is valid for an hour.
func (s *Server) Publish(x release.Index) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x.Format = release.Format
	if x.Number == 0 {
		x.Number = s.number + 1
	}
	if x.Expires == 0 {
		x.Expires = time.Now().Add(time.Hour).Unix()
	}
	s.number = max(s.number, x.Number)
	s.index, _ = json.Marshal(x)
	s.sig = Owner().Sign(s.index, release.Namespace)
}

// Files returns the index and its signature, and Replace puts others in their
// place, as somebody who can push may do.
func (s *Server) Files() (index, signature []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.index, s.sig
}

func (s *Server) Replace(index, signature []byte) {
	s.Set(func(s *Server) { s.index, s.sig = index, signature })
}

// Other is the kind of machine that this one is not.
func Other() string {
	if image.Arch() == "arm64" {
		return "x86_64"
	}
	return "arm64"
}

// Image makes a small image for this machine and puts it on the server.
func (s *Server) Image(version string, contract int, rootfs []byte) *release.Image {
	return s.ImageFor([]string{image.Arch()}, version, contract, rootfs)
}

// ImageFor makes one for some kinds of machines. The disk for another one than this has
// the name of its kind behind the content.
func (s *Server) ImageFor(arches []string, version string, contract int, rootfs []byte) *release.Image {
	i := &release.Image{Version: version, Tag: "image-" + version, Manifests: map[string]json.RawMessage{}}
	for _, arch := range arches {
		disk := rootfs
		if arch != image.Arch() {
			disk = append(bytes.Clone(rootfs), arch...)
		}
		i.Manifests[arch] = s.manifest(i.Tag, arch, version, contract, disk)
	}
	return i
}

func (s *Server) manifest(tag, arch, version string, contract int, rootfs []byte) json.RawMessage {
	m := map[string]any{"contract": contract, "arch": arch, "image_version": version, "boot_args": "quiet",
		"kernel_version": "6", "files": map[string]image.File{
			"vmlinux":    s.Put(tag, "vmlinux-"+arch, []byte("kernel "+version)).File,
			"rootfs.img": s.Put(tag, "rootfs-"+arch+".img", rootfs).File,
		}}
	if contract == image.OldestContract {
		m["runner_version"] = "2.1"
	} else {
		m["runner"] = image.Runner{Version: "2.300.0", File: image.File{Size: 7, SHA256: strings.Repeat("0", 64)}}
	}
	raw, _ := json.Marshal(m)
	return raw
}

// Program puts a version of the program on the server.
func (s *Server) Program(version string, at time.Time, content map[string][]byte) *release.Program {
	files := map[string]release.File{}
	for name, raw := range content {
		files[name] = s.Put(version, name+"-"+release.Platform(), raw)
	}
	return &release.Program{Version: version, Tag: version, Commit: strings.Repeat("a", 40), Time: at.Unix(),
		Files: map[string]map[string]release.File{release.Platform(): files}}
}

func (s *Server) api(w http.ResponseWriter, r *http.Request, storage string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	refuse := func(code int, text string) {
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"message":%q}`, text)
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/repos/o/project")
	switch {
	case r.Header.Get("Authorization") == "" && !s.Public:
		refuse(404, "Not Found") // as GitHub hides private repos
	case r.Header.Get("Authorization") != "" && r.Header.Get("Authorization") != "Bearer "+Token:
		refuse(401, "Bad credentials")
	case !ok || s.Hidden:
		refuse(404, "Not Found")
	case path == "":
		fmt.Fprint(w, `{"private":true}`)
	case s.NoFiles:
		refuse(403, "Resource not accessible by personal access token")
	case path == "/contents/"+release.IndexPath && s.index != nil && strings.Contains(r.Header.Get("Accept"), "raw"):
		_, _ = w.Write(s.index)
	case path == "/contents/"+release.SignaturePath && s.sig != nil:
		_, _ = w.Write(s.sig)
	case strings.HasPrefix(path, "/releases/tags/"):
		tag := strings.TrimPrefix(path, "/releases/tags/")
		type asset struct { // in GitHub's order, which ./install relies on
			URL string `json:"url"`
			githubapi.Asset
		}
		var out struct {
			URL    string  `json:"url"`
			Name   string  `json:"name"`
			Assets []asset `json:"assets"`
		}
		out.URL, out.Name = "http://"+r.Host+r.URL.Path, tag
		for i, k := range s.ids {
			if name, ok := strings.CutPrefix(k, tag+"/"); ok {
				sum := sha256.Sum256(s.assets[k])
				a := githubapi.Asset{ID: int64(i + 1), Name: name, Size: int64(len(s.assets[k])), Digest: "sha256:" + hex.EncodeToString(sum[:])}
				if s.NoDigest {
					a.Digest = ""
				}
				out.Assets = append(out.Assets, asset{fmt.Sprintf("http://%s/repos/o/project/releases/assets/%d", r.Host, a.ID), a})
			}
		}
		if out.Assets == nil {
			refuse(404, "Not Found")
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	case strings.HasPrefix(path, "/releases/assets/") && r.Header.Get("Accept") == "application/octet-stream":
		http.Redirect(w, r, storage+"/"+strings.TrimPrefix(path, "/releases/assets/"), http.StatusFound)
	default:
		refuse(404, "Not Found")
	}
}

func (s *Server) file(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	var id int
	_, _ = fmt.Sscanf(r.URL.Path, "/%d", &id)
	if r.Header.Get("Authorization") != "" {
		s.Leaked = true
	}
	content, name, cut := s.assets[s.ids[id-1]], s.ids[id-1], s.Cut
	s.Requests = append(s.Requests, name+" "+r.Header.Get("Range"))
	if s.NoRange {
		r.Header.Del("Range")
	}
	hang, trickle := s.Hang, s.Trickle
	s.mu.Unlock()
	if hang {
		<-r.Context().Done()
		return
	}
	for i := 0; trickle > 0 && i < len(content) && r.Context().Err() == nil; i++ {
		_, _ = w.Write(content[i : i+1])
		w.(http.Flusher).Flush()
		time.Sleep(trickle)
	}
	if trickle > 0 {
		return
	}
	if cut > 0 {
		w = &cutter{w, cut}
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(content))
}

// cutter breaks the connection after some bytes.
type cutter struct {
	http.ResponseWriter
	left int
}

func (c *cutter) Write(b []byte) (int, error) {
	if len(b) > c.left {
		_, _ = c.ResponseWriter.Write(b[:c.left])
		c.ResponseWriter.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	c.left -= len(b)
	return c.ResponseWriter.Write(b)
}
