package githubapi

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// Without a credential, only what everybody may read is asked for, and only after a
// clear refusal of the credential.
func TestPublicFilesWithoutTheCredential(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app := credential.Credential{ClientID: "x", InstallationID: 7, PrivateKey: secret.New(string(pem.EncodeToMemory(
		&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))}
	token := credential.Credential{Token: secret.New("sample")}
	repo := config.Target{Owner: "o", Repo: "project"}
	for _, x := range []struct {
		name   string
		cred   credential.Credential
		answer int // to the credential
		asks   string
		ok     bool
	}{
		{"it works", token, 200, "with", true},
		{"it has ended", token, 401, "with without", true},
		{"it may not", token, 403, "with", false},
		{"GitHub has a fault", token, 502, "with", false},
		{"an App that is gone", app, 404, "with without", true},
		{"none", credential.Credential{}, 0, "without", true},
	} {
		var asks []string
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				asks = append(asks, "without")
				_, _ = io.WriteString(w, "text")
				return
			}
			asks = append(asks, "with")
			w.WriteHeader(x.answer)
			_, _ = io.WriteString(w, "text")
		}))
		c := New(x.cred)
		c.Base, c.Public = hub.URL, true
		raw, err := c.RepoFile(context.Background(), repo, "file")
		if got := strings.Join(asks, " "); got != x.asks || (err == nil) != x.ok || x.ok && string(raw) != "text" {
			t.Errorf("%s: asked %q, not %q: %q %v", x.name, got, x.asks, raw, err)
		}
		if !x.ok && StatusOf(err) != x.answer {
			t.Errorf("%s: %v", x.name, err)
		}
		// What changes something, or is about jobs, never goes without it.
		asks = nil
		_, _ = c.ListRepos(context.Background())
		if x.cred != (credential.Credential{}) && strings.Contains(strings.Join(asks, " "), "without") {
			t.Errorf("%s: asked for the repos without the credential", x.name)
		}
		hub.Close()
	}
}
