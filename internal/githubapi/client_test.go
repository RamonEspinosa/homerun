package githubapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

func serve(t *testing.T, routes map[string]string) (*Client, map[string]int) {
	t.Helper()
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		if s := r.URL.Query().Get("status"); s != "" {
			key += "?" + s
		}
		hits[key]++
		if r.Header.Get("Authorization") != "Bearer sample" {
			w.WriteHeader(401)
			return
		}
		answer, ok := routes[key]
		if !ok {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"message":"Not Found"}`)
			return
		}
		status, body, _ := strings.Cut(answer, " ")
		etag := fmt.Sprintf(`"%x"`, len(body))
		w.Header().Set("ETag", etag)
		w.Header().Set("Github-Authentication-Token-Expiration", "2027-01-02 03:04:05 UTC")
		if r.Header.Get("If-None-Match") == etag {
			hits["304"]++
			w.WriteHeader(304)
			return
		}
		var code int
		fmt.Sscan(status, &code)
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	c := New(credential.Credential{Token: secret.New("sample")})
	c.Base = srv.URL
	return c, hits
}

func TestMissing(t *testing.T) {
	answers := map[string]string{
		"GET /user":         `200 {}`,
		"GET /repos/o/here": `200 {"private":true}`,
		"GET /repos/o/no":   `403 {}`,
		"GET /orgs/here":    `200 {}`, // but its runner groups are hidden
	}
	c, _ := serve(t, answers)
	for target, want := range map[string]bool{"o/here": false, "o/no": false, "o/gone": true, "here": false, "gone": true} {
		tg, _ := config.ParseTarget(target)
		if c.Missing(t.Context(), tg) != want {
			t.Errorf("%s: missing is %v", target, !want)
		}
	}
	// A credential that does not work proves nothing.
	delete(answers, "GET /user")
	if c.Missing(t.Context(), config.Target{Owner: "o", Repo: "gone"}) {
		t.Error("believed without a working credential")
	}
}

func TestCheckTarget(t *testing.T) {
	const token = "POST /repos/o/%s/actions/runners/registration-token"
	c, _ := serve(t, map[string]string{
		"GET /repos/o/private":                                 `200 {"private":true}`,
		fmt.Sprintf(token, "private"):                          `201 {"token":"registration-secret"}`,
		"GET /repos/o/public":                                  `200 {"private":false}`,
		fmt.Sprintf(token, "public"):                           `201 {}`,
		"GET /repos/o/odd":                                     `200 {}`,
		"GET /repos/o/readonly":                                `200 {"private":true}`,
		fmt.Sprintf(token, "readonly"):                         `403 {"message":"Resource not accessible by personal access token"}`,
		"GET /users/someone":                                   `200 {"type":"User"}`,
		"GET /orgs/open/actions/runner-groups":                 `200 {"runner_groups":[{"default":true,"allows_public_repositories":true}]}`,
		"GET /orgs/closed/actions/runner-groups":               `200 {"runner_groups":[{"default":true,"allows_public_repositories":false}]}`,
		"POST /orgs/closed/actions/runners/registration-token": `201 {}`,
	})
	for target, want := range map[string]string{
		"o/private": "", "closed": "",
		"o/public":   "public repos are refused",
		"o/odd":      "did not say whether", // no job, but no reason to end anything either
		"o/readonly": "Administration: read and write",
		"o/missing":  "cannot see o/missing",
		"someone":    "personal account",
		"open":       "Allow public repositories",
	} {
		tg, _ := config.ParseTarget(target)
		err := c.CheckTarget(context.Background(), tg)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v", target, err)
		}
		// The service ends idle runners only for this kind of error.
		public := target == "o/public" || target == "open"
		if e := new(PublicError); errors.As(err, &e) != public {
			t.Errorf("%s: strangers can send jobs: %v, but got %T", target, public, err)
		}
	}
	if got := c.TokenExpires(); !got.Equal(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("expiry %v", got)
	}
	bad := New(credential.Credential{Token: secret.New("old")})
	bad.Base = c.Base
	err := bad.CheckTarget(context.Background(), config.Target{Owner: "o", Repo: "private"})
	if err == nil || !strings.Contains(err.Error(), "login") || strings.Contains(err.Error(), "old") {
		t.Errorf("%v", err)
	}
}

func TestListRepos(t *testing.T) {
	c, _ := serve(t, map[string]string{"GET /user/repos": `200 [
		{"full_name":"o/a","private":true,"permissions":{"admin":true}},
		{"full_name":"o/public","private":false,"permissions":{"admin":true}},
		{"full_name":"o/old","private":true,"archived":true,"permissions":{"admin":true}},
		{"full_name":"o/readonly","private":true,"permissions":{"admin":false}}]`})
	got, err := c.ListRepos(context.Background())
	if err != nil || fmt.Sprint(got) != "[o/a]" {
		t.Fatalf("%v %v", got, err)
	}
}

func TestActiveJobsUsesETags(t *testing.T) {
	c, hits := serve(t, map[string]string{
		"GET /repos/o/r/actions/runs?queued":      `200 {"workflow_runs":[{"id":1}]}`,
		"GET /repos/o/r/actions/runs?in_progress": `200 {"workflow_runs":[{"id":1},{"id":2}]}`,
		"GET /repos/o/r/actions/runs/1/jobs":      `200 {"jobs":[{"id":10,"status":"queued","labels":["x"]},{"id":11,"status":"completed"}]}`,
		"GET /repos/o/r/actions/runs/2/jobs":      `200 {"jobs":[{"id":20,"status":"in_progress","runner_name":"n"}]}`,
	})
	for range 2 {
		jobs, err := c.ActiveJobs(context.Background(), config.Target{Owner: "o", Repo: "r"})
		if err != nil || len(jobs) != 2 || jobs[0].ID != 10 || jobs[1].Runner != "n" {
			t.Fatalf("%+v %v", jobs, err)
		}
	}
	if hits["304"] != 4 {
		t.Errorf("%d unchanged answers, want 4", hits["304"])
	}
}

func TestMissingActionsPermission(t *testing.T) {
	c, _ := serve(t, map[string]string{"GET /repos/o/r/actions/runs": `403 {"message":"no"}`, "GET /repos/o/r/actions/runs?queued": `403 {"message":"no"}`,
		"GET /repos/o/ok/actions/runs": `200 {}`})
	r := config.Target{Owner: "o", Repo: "r"}
	if err := c.CheckActions(context.Background(), r); !errors.Is(err, ErrNoActions) {
		t.Error(err)
	}
	if _, err := c.ActiveJobs(context.Background(), r); !errors.Is(err, ErrNoActions) {
		t.Error(err)
	}
	if err := c.CheckActions(context.Background(), config.Target{Owner: "o", Repo: "ok"}); err != nil {
		t.Error(err)
	}
}

func TestRemoveRunner(t *testing.T) {
	c, _ := serve(t, map[string]string{
		"DELETE /repos/o/r/actions/runners/1": "204 ",
		"DELETE /repos/o/r/actions/runners/2": `422 {"message":"busy"}`,
	})
	r := config.Target{Owner: "o", Repo: "r"}
	if err := c.RemoveRunner(context.Background(), r, 1); err != nil {
		t.Error(err)
	}
	if err := c.RemoveRunner(context.Background(), r, 2); !errors.Is(err, ErrBusy) {
		t.Error(err)
	}
	if err := c.RemoveRunner(context.Background(), r, 3); err != nil {
		t.Errorf("a runner that is gone: %v", err)
	}
}

func TestTokenLink(t *testing.T) {
	for _, l := range []string{TokenLink(nil, false), UpdateTokenLink()} {
		if !strings.Contains(l, "expires_in=365&") { // GitHub's form refuses 366
			t.Error(l)
		}
	}
	link := TokenLink([]config.Target{{Owner: "acme"}, {Owner: "acme", Repo: "x"}}, false)
	for _, want := range []string{"target_name=acme", "administration=write", "organization_self_hosted_runners=write", "actions=read"} {
		if !strings.Contains(link, want) {
			t.Errorf("%s lacks %s", link, want)
		}
	}
	if l := TokenLink(nil, false); strings.Contains(l, "contents") {
		t.Error("asks for more than is used:", l)
	}
	if l := TokenLink([]config.Target{{Owner: "acme", Repo: "x"}}, true); !strings.Contains(l, "contents=read") {
		t.Error("cannot read a private repo with updates:", l)
	}
	if l := TokenLink(nil, true); strings.Contains(l, "target_name") || !strings.Contains(l, "administration=write") || !strings.Contains(l, "actions=read") {
		t.Error(l)
	}
}

// Caches are found by this number, and who may read them depends on the other answer.
func TestARepoHasANumberAndIsPublicOrNot(t *testing.T) {
	c, _ := serve(t, map[string]string{
		"GET /repos/o/private": `200 {"id":7,"private":true}`,
		"GET /repos/o/public":  `200 {"id":7,"private":false}`,
		"GET /repos/o/none":    `200 {"private":true}`,
	})
	for repo, public := range map[string]bool{"o/private": false, "o/public": true} {
		if id, is, err := c.RepoID(t.Context(), repo); id != 7 || is != public || err != nil {
			t.Errorf("%s: %d %v %v", repo, id, is, err)
		}
	}
	if id, _, err := c.RepoID(t.Context(), "o/none"); id != 0 || err == nil {
		t.Errorf("%d %v", id, err)
	}
}

// Whether strangers' code waits for a person is only certain if GitHub says so.
func TestApprovalPolicy(t *testing.T) {
	const path = "GET /repos/o/r/actions/permissions/fork-pr-contributor-approval"
	for answer, want := range map[string]string{
		`200 {"approval_policy":"all_external_contributors"}`: ApproveAll,
		`200 {"approval_policy":"first_time_contributors"}`:   "first_time_contributors",
		`200 {}`: "",
		`403 {}`: "",
		`200 []`: "",
	} {
		c, _ := serve(t, map[string]string{path: answer})
		got, err := c.ApprovalPolicy(t.Context(), config.Target{Owner: "o", Repo: "r"})
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%s: %q %v", answer, got, err)
		}
	}
}

// Only GitHub's clear word makes a target public, which ends its idle runners and
// its registration, or private, which lets jobs in. A broken answer does neither.
func TestAnUnclearAnswerIsNeitherPublicNorPrivate(t *testing.T) {
	for name, answers := range map[string][2]string{ // of the repo, and of the organization
		"missing":    {`{"id":7}`, `{"runner_groups":[{"default":true}]}`},
		"null":       {`{"id":7,"private":null}`, `{"runner_groups":[{"default":true,"allows_public_repositories":null}]}`},
		"empty":      {``, ``},
		"nothing":    {`null`, `null`},
		"wrong type": {`{"id":7,"private":"false"}`, `{"runner_groups":[{"default":true,"allows_public_repositories":"true"}]}`},
		"a list":     {`[]`, `[]`},
		"no default": {`{}`, `{"runner_groups":[{"default":false,"allows_public_repositories":true}]}`},
	} {
		c, _ := serve(t, map[string]string{
			"GET /repos/o/r":                                     "200 " + answers[0],
			"GET /orgs/o/actions/runner-groups":                  "200 " + answers[1],
			"POST /repos/o/r/actions/runners/registration-token": `201 {}`,
			"POST /orgs/o/actions/runners/registration-token":    `201 {}`,
		})
		id, _, err := c.RepoID(t.Context(), "o/r")
		if id != 0 {
			t.Errorf("%s: a cache for repo %d", name, id)
		}
		for what, err := range map[string]error{
			"cache": err,
			"repo":  c.CheckPrivate(t.Context(), config.Target{Owner: "o", Repo: "r"}),
			"org":   c.CheckPrivate(t.Context(), config.Target{Owner: "o"}),
		} {
			if public := new(PublicError); err == nil || errors.As(err, &public) {
				t.Errorf("%s, %s: %v", name, what, err)
			}
		}
	}
}

// Strangers can queue thousands of jobs. Looking at them must not use up the requests
// that the other repos need, nor fill the memory.
func TestStrangersCannotUseUpTheRequests(t *testing.T) {
	c, hits := serve(t, map[string]string{
		"GET /repos/o/p":                          `200 {"id":7,"private":false}`,
		"GET /repos/o/p/actions/runs?queued":      `200 {"workflow_runs":[{"id":1}]}`,
		"GET /repos/o/p/actions/runs?in_progress": `200 {"workflow_runs":[]}`,
		"GET /repos/o/p/actions/runs/1/jobs":      `200 {"jobs":[` + strings.TrimSuffix(strings.Repeat(`{"id":1,"status":"queued","steps":"`+strings.Repeat("x", 100)+`"},`, 100), ",") + `]}`,
		"GET /repos/o/q/actions/runs?queued":      `200 {"workflow_runs":[]}`,
		"GET /repos/o/q/actions/runs?in_progress": `200 {"workflow_runs":[]}`,
	})
	p, q := config.Target{Owner: "o", Repo: "p"}, config.Target{Owner: "o", Repo: "q"}
	for range 3 {
		if err := c.CheckPrivate(t.Context(), p); !errors.As(err, new(*PublicError)) {
			t.Fatal(err)
		}
	}
	if hits["GET /repos/o/p"] != 1 {
		t.Errorf("asked %d times in a moment whether a public repo is public", hits["GET /repos/o/p"])
	}
	_, err := c.ActiveJobs(t.Context(), p) // this run's list never ends
	var spent *BudgetError
	if !errors.As(err, &spent) || spent.Wait <= 0 || spent.Wait > time.Hour {
		t.Fatal(err)
	}
	asked := func() int {
		return hits["GET /repos/o/p/actions/runs/1/jobs"] + hits["GET /repos/o/p/actions/runs?queued"]
	}
	if n := asked(); n != mostPublicLooks {
		t.Errorf("%d requests, want %d", n, mostPublicLooks)
	}
	if _, err := c.JobOn(t.Context(), "O/P", 1, "x"); err == nil || asked() != mostPublicLooks {
		t.Error("asked on for one job")
	}
	if _, err := c.ActiveJobs(t.Context(), q); err != nil {
		t.Errorf("the other repo: %v", err)
	}
	for path, x := range c.cache {
		if strings.Contains(string(x.body), "xxx") {
			t.Errorf("%s: keeps what nobody uses, %d bytes", path, len(x.body))
		}
	}
	c.spent["o/p"].since = time.Now().Add(-time.Hour)
	if _, err := c.JobOn(t.Context(), "o/p", 1, "x"); errors.As(err, &spent) {
		t.Error("still spent after an hour")
	}
}

// Polling finds jobs only by asking, and a busy repo has other answers every time.
func TestAPrivateRepoIsAskedAsOftenAsNeeded(t *testing.T) {
	c, _ := serve(t, map[string]string{
		"GET /repos/o/r":                          `200 {"id":7,"private":true}`,
		"GET /repos/o/r/actions/runs?queued":      `200 {"workflow_runs":[]}`,
		"GET /repos/o/r/actions/runs?in_progress": `200 {"workflow_runs":[]}`,
	})
	r := config.Target{Owner: "o", Repo: "r"}
	if err := c.CheckPrivate(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	for n := range 1500 {
		clear(c.cache) // so that every answer is a new one, and counts
		if _, err := c.ActiveJobs(t.Context(), r); err != nil {
			t.Fatalf("after %d requests: %v", 2*n, err)
		}
	}
}
