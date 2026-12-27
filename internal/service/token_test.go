package service

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

func TestRefusedTokenIsNoticed(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	no := &githubapi.Error{Status: 401}
	c := newTokenCheck()
	for i, step := range []struct {
		err  error
		want bool
	}{
		{nil, false}, {no, false}, {nil, false}, // one refusal may be a fault at GitHub
		{no, false}, {errors.New("no internet"), false}, {no, true},
		{errors.New("no internet"), true}, {&githubapi.Error{Status: 500}, true}, {nil, false},
	} {
		if c.note(step.err, log); c.refused != step.want {
			t.Fatalf("step %d: %v", i, c.refused)
		}
	}
	if c.note(no, log); time.Until(c.next) > tokenAgain {
		t.Error("waits long to ask again after a first refusal")
	}
	if (Status{TokenRefused: true}).CanTakeJobs() || !(Status{TokenRefused: true}).HoldsPings() {
		t.Error("a machine whose token is refused counts as healthy")
	}
}

func TestTokenIsAskedAbout(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rate_limit" {
			t.Error(r.URL.Path)
		}
		asked.Add(1)
		w.WriteHeader(401)
	}))
	defer srv.Close()
	api := githubapi.New(credential.Credential{Token: secret.New("sample")})
	api.Base = srv.URL
	c := newTokenCheck()
	c.every, c.again = time.Hour, time.Millisecond
	for end := time.Now().Add(10 * time.Second); !c.refused; time.Sleep(time.Millisecond) {
		if c.look(t.Context(), api, slog.New(slog.DiscardHandler)); time.Now().After(end) {
			t.Fatal("not noticed")
		}
	}
	if n := asked.Load(); n != 2 {
		t.Errorf("asked %d times", n)
	}
}
