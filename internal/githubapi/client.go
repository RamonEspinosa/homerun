// Package githubapi is the small part of GitHub's REST API the program needs:
// checking repos and credentials, listing repos, and single-use runners for the
// polling fallback.
package githubapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/golang-jwt/jwt/v5"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// Client talks to the REST API with the machine's credential.
type Client struct {
	Base string // no trailing slash
	HTTP *http.Client
	cred credential.Credential
	// Public also reads the files and releases of a public repo without the credential,
	// if GitHub refuses that, such as after its last day. Set it before the first use.
	Public bool

	mu      sync.Mutex
	app     secret.Value // installation token, for a GitHub App
	appEnds time.Time
	expires time.Time // when a token credential stops working, if GitHub says so
	cache   map[string]cached
	repos   map[string]seenRepo // clear answers about whether they are public
	spent   map[string]*spent   // on looks at jobs, by repo
}

type cached struct {
	etag string
	body []byte
}

// DefaultBase is GitHub's API; tests point it at a stand-in.
var DefaultBase = "https://api.github.com"

func New(c credential.Credential) *Client {
	return &Client{
		Base:  DefaultBase,
		HTTP:  &http.Client{Timeout: 30 * time.Second, Transport: scaleset.DefaultTransport()},
		cred:  c,
		cache: map[string]cached{},
		repos: map[string]seenRepo{},
		spent: map[string]*spent{},
	}
}

// TokenExpires is the token's end date as last seen, or the zero time.
func (c *Client) TokenExpires() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.expires
}

// Error is a refusal by GitHub.
type Error struct {
	Status  int
	Message string
	// Wait is how long GitHub asked us to stay away, for a rate limit.
	Wait time.Duration
}

func (e *Error) Error() string { return fmt.Sprintf("GitHub answered %d: %s", e.Status, e.Message) }

// StatusOf returns the HTTP status of a refusal, or 0 when GitHub was not reached.
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func (c *Client) bearer(ctx context.Context) (secret.Value, error) {
	if !c.cred.IsApp() {
		return c.cred.Token, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Until(c.appEnds) > 2*time.Minute {
		return c.app, nil
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(c.cred.PrivateKey.Reveal()))
	if err != nil {
		return secret.Value{}, errors.New("the GitHub App's private key is not a valid RSA key in PEM format")
	}
	now := time.Now()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Issuer:    c.cred.ClientID,
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
	}).SignedString(key)
	if err != nil {
		return secret.Value{}, errors.New("cannot sign in with the GitHub App's private key")
	}
	var out struct {
		Token   string    `json:"token"`
		Expires time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", c.cred.InstallationID)
	if err := c.send(ctx, secret.New(signed), http.MethodPost, path, nil, &out); err != nil {
		return secret.Value{}, fmt.Errorf("cannot sign in as the GitHub App: %w", err)
	}
	c.app, c.appEnds = secret.New(out.Token), out.Expires
	return c.app, nil
}

// read calls ask with the credential and then, if that is refused and Public is set, with
// none. If that fails, too, the refusal is what a person can do something about.
func (c *Client) read(ctx context.Context, ask func(token secret.Value) error) error {
	token, err := c.bearer(ctx)
	refused := StatusOf(err) != 0 // GitHub no longer knows the App or its key
	if err == nil {
		err = ask(token)
		refused = StatusOf(err) == http.StatusUnauthorized
	}
	if !c.Public || !refused || err == nil || token.Empty() && !c.cred.IsApp() {
		return err
	}
	if ask(secret.Value{}) != nil {
		return err
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	token, err := c.bearer(ctx)
	if err != nil {
		return err
	}
	return c.send(ctx, token, method, path, in, out)
}

func (c *Client) send(ctx context.Context, token secret.Value, method, path string, in, out any) error {
	resp, raw, err := c.roundTrip(ctx, token, method, path, in, "")
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return refusal(resp, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("GitHub's answer could not be read: %w", err)
	}
	return nil
}

// roundTrip sends one request and reads the whole answer, whatever its status.
func (c *Client) roundTrip(ctx context.Context, token secret.Value, method, path string, in any, etag string) (*http.Response, []byte, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", app.Name)
	if !token.Empty() {
		req.Header.Set("Authorization", "Bearer "+token.Reveal())
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot reach GitHub: %w", err)
	}
	raw, err := readAll(resp, 32<<20)
	if err != nil {
		return nil, nil, err
	}
	if v := resp.Header.Get("Github-Authentication-Token-Expiration"); v != "" && !c.cred.IsApp() {
		for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700"} {
			if t, err := time.Parse(layout, v); err == nil {
				c.mu.Lock()
				c.expires = t
				c.mu.Unlock()
			}
		}
	}
	return resp, raw, nil
}

func readAll(resp *http.Response, limit int64) ([]byte, error) {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("GitHub's answer was cut off: %w", err)
	}
	return raw, nil
}

func refusal(resp *http.Response, raw []byte) error {
	var body struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &body)
	e := &Error{Status: resp.StatusCode, Message: body.Message}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	if d, err := time.ParseDuration(resp.Header.Get("Retry-After") + "s"); err == nil {
		e.Wait = d
	} else if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if at, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			e.Wait = max(time.Second, time.Until(time.Unix(at, 0)))
		}
	}
	return e
}

// getCached is a GET that sends the last ETag: unchanged answers are free.
func (c *Client) getCached(ctx context.Context, path string, out any) (free bool, err error) {
	token, err := c.bearer(ctx)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	old, seen := c.cache[path]
	c.mu.Unlock()
	resp, raw, err := c.roundTrip(ctx, token, http.MethodGet, path, nil, old.etag)
	if err != nil {
		return false, err
	}
	switch {
	case resp.StatusCode == http.StatusNotModified && seen:
		return true, json.Unmarshal(old.body, out)
	case resp.StatusCode != http.StatusOK:
		return false, refusal(resp, raw)
	case resp.Header.Get("ETag") != "":
		etag := resp.Header.Get("ETag")
		if err := json.Unmarshal(raw, out); err != nil {
			return false, err
		}
		// Only what is used of it: long lists of jobs would else take 100 MB.
		if raw, err = json.Marshal(out); err != nil {
			return false, err
		}
		c.mu.Lock()
		c.cache[path] = cached{etag, raw}
		c.mu.Unlock()
		return false, nil
	}
	return false, json.Unmarshal(raw, out)
}

// Repo is a repository as GitHub lists it.
type Repo struct {
	FullName    string `json:"full_name"`
	Private     bool   `json:"private"`
	Archived    bool   `json:"archived"`
	Permissions struct {
		Admin bool `json:"admin"`
	} `json:"permissions"`
}

// PublicError refuses a target that strangers could send jobs to, because GitHub
// said so. An answer that does not say is another error: it is no reason to end or
// unregister anything, and none to let jobs in.
type PublicError struct {
	Target string
	ID     int64 // of a repo, if GitHub said it
	// Group means an organization whose default runner group takes public repos.
	Group bool
	// Polling means that this way of finding jobs is not for public repos.
	Polling bool
}

func (e *PublicError) Error() string {
	if e.Group {
		return fmt.Sprintf("%s lets public repos use its default runner group, so strangers could run code on this machine. Turn off \"Allow public repositories\" at https://github.com/organizations/%s/settings/actions/runner-groups", e.Target, e.Target)
	}
	if e.Polling {
		return fmt.Sprintf("%s is public, and with dispatch=polling public repos are refused: strangers could make it ask GitHub too much. Run `%s config dispatch scaleset`", e.Target, app.Name)
	}
	return fmt.Sprintf("%s is public. Anyone on the internet could run code on this machine through it, so public repos are refused until you allow them one by one. Make the repo private, leave it on GitHub's runners, or read the risks and allow it: `%s repo add %s --public`", e.Target, app.Name, e.Target)
}

// private takes GitHub's word for a repo. Only a clear yes is nil.
func private(repo string, id int64, answer *bool) error {
	if answer == nil {
		return fmt.Errorf("GitHub did not say whether %s is private, so nothing is run for it until it does", repo)
	}
	if !*answer {
		return &PublicError{Target: repo, ID: id}
	}
	return nil
}

// CheckPrivate makes sure a target cannot receive jobs from the public.
func (c *Client) CheckPrivate(ctx context.Context, t config.Target) error {
	if !t.IsOrg() {
		if x := c.known(t.String()); x.public && time.Since(x.at) < time.Minute {
			return &PublicError{Target: t.String(), ID: x.id} // asked for each of its jobs
		}
		var r struct {
			ID      int64 `json:"id"`
			Private *bool `json:"private"`
		}
		if err := c.do(ctx, http.MethodGet, "/repos/"+t.String(), nil, &r); err != nil {
			return explain(t, err)
		}
		if r.Private != nil {
			c.mu.Lock()
			c.repos[strings.ToLower(t.String())] = seenRepo{r.ID, !*r.Private, time.Now()}
			c.mu.Unlock()
		}
		return private(t.String(), r.ID, r.Private)
	}
	var groups struct {
		Groups []struct {
			Default     bool  `json:"default"`
			AllowPublic *bool `json:"allows_public_repositories"`
		} `json:"runner_groups"`
	}
	if err := c.do(ctx, http.MethodGet, "/orgs/"+t.Owner+"/actions/runner-groups?per_page=100", nil, &groups); err != nil {
		var who struct {
			Type string `json:"type"`
		}
		if c.do(ctx, http.MethodGet, "/users/"+t.Owner, nil, &who) == nil && who.Type == "User" {
			return fmt.Errorf("%s is a personal account, not an organization; list its repos one by one as %s/repo", t.Owner, t.Owner)
		}
		return explain(t, err)
	}
	for _, g := range groups.Groups {
		if g.Default {
			if g.AllowPublic == nil {
				return fmt.Errorf("GitHub did not say whether %s lets public repos use its default runner group, so nothing is run for it until it does", t.Owner)
			}
			if *g.AllowPublic {
				return &PublicError{Target: t.Owner, Group: true}
			}
			return nil
		}
	}
	return fmt.Errorf("GitHub did not return %s's default runner group, so it is not certain that public repos are kept out", t.Owner)
}

// Missing reports whether GitHub shows the credential no such target, although
// the credential itself works. The target is then deleted, or no longer included.
func (c *Client) Missing(ctx context.Context, t config.Target) bool {
	// Not CheckPrivate: for an organization, that asks for something only its owners
	// may see, and GitHub answers others with the same 404.
	path := "/repos/" + t.String()
	if t.IsOrg() {
		path = "/orgs/" + t.Owner
	}
	if StatusOf(c.do(ctx, http.MethodGet, path, nil, nil)) != http.StatusNotFound {
		return false
	}
	path = "/user"
	if c.cred.IsApp() {
		path = "/installation/repositories?per_page=1"
	}
	return c.do(ctx, http.MethodGet, path, nil, nil) == nil
}

// CheckTarget also proves that the credential may register runners.
func (c *Client) CheckTarget(ctx context.Context, t config.Target) error {
	if err := c.CheckPrivate(ctx, t); err != nil {
		return err
	}
	return c.CheckRunners(ctx, t)
}

// CheckRunners proves that the credential may register runners.
func (c *Client) CheckRunners(ctx context.Context, t config.Target) error {
	// Asking for a registration token needs exactly the permission the service
	// needs. The answer is dropped; it expires unused.
	return explain(t, c.do(ctx, http.MethodPost, runnersPath(t)+"/registration-token", nil, nil))
}

// ApproveAll is the ApprovalPolicy under which no code of strangers runs unseen.
const ApproveAll = "all_external_contributors"

// ApprovalPolicy says whose pull requests from forks wait for a person's approval
// before their workflows run in a public repo.
func (c *Client) ApprovalPolicy(ctx context.Context, t config.Target) (string, error) {
	var r struct {
		Policy string `json:"approval_policy"`
	}
	err := c.do(ctx, http.MethodGet, "/repos/"+t.String()+"/actions/permissions/fork-pr-contributor-approval", nil, &r)
	if err == nil && r.Policy == "" {
		err = errors.New("GitHub did not say")
	}
	return r.Policy, err
}

// ApprovalNote warns if code of strangers may run before a person has seen it.
func (c *Client) ApprovalNote(ctx context.Context, t config.Target) string {
	where := fmt.Sprintf("At %s/settings/actions, choose \"Require approval for all external contributors\"", t.URL())
	switch policy, err := c.ApprovalPolicy(ctx, t); {
	case err != nil:
		return fmt.Sprintf("could not look whose pull requests to %s wait for your approval (%v). %s", t, err, where)
	case policy != ApproveAll:
		return fmt.Sprintf("GitHub runs pull requests to %s without asking you, except for some newcomers. %s", t, where)
	}
	return ""
}

// CheckActions reports whether the credential may read a repo's workflow runs.
// Polling needs that. With scale sets, only extras do, such as noticing jobs
// that GitHub left behind.
func (c *Client) CheckActions(ctx context.Context, t config.Target) error {
	if t.IsOrg() {
		return nil // granted per repo there; it shows when a repo is read
	}
	err := c.do(ctx, http.MethodGet, "/repos/"+t.String()+"/actions/runs?per_page=1", nil, nil)
	if code := StatusOf(err); code == http.StatusForbidden || code == http.StatusNotFound {
		return ErrNoActions
	}
	return err
}

// ErrNoActions means the credential lacks a permission that is optional with
// scale sets.
var ErrNoActions = errors.New(`the credential lacks the permission "Actions: read"`)

func runnersPath(t config.Target) string {
	if t.IsOrg() {
		return "/orgs/" + t.Owner + "/actions/runners"
	}
	return "/repos/" + t.String() + "/actions/runners"
}

// explain turns a refusal into what to do next.
func explain(t config.Target, err error) error {
	if err == nil {
		return nil
	}
	permission := `"Administration: read and write" on this repo`
	if t.IsOrg() {
		permission = `the organization permission "Self-hosted runners: read and write"`
	}
	var e *Error
	if !errors.As(err, &e) || e.Wait > 0 {
		return err
	}
	switch e.Status {
	case http.StatusUnauthorized:
		return fmt.Errorf("GitHub no longer accepts the credential, probably because it expired or was revoked. Run `%s login`: %w", app.Name, err)
	case http.StatusNotFound:
		return fmt.Errorf("the credential cannot see %s. Check the spelling, and that the credential includes it: %w", t, err)
	case http.StatusForbidden:
		return fmt.Errorf("the credential may not manage runners for %s. It needs %s: %w", t, permission, err)
	}
	return err
}

// CheckCredential asks only whether GitHub accepts the credential. The question does
// not count towards the rate limit.
func (c *Client) CheckCredential(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/rate_limit", nil, nil)
}

// ListRepos returns the private repos the credential could serve.
func (c *Client) ListRepos(ctx context.Context) ([]string, error) {
	var names []string
	for page := 1; page <= 20; page++ {
		var batch []Repo
		if c.cred.IsApp() {
			var out struct {
				Repos []Repo `json:"repositories"`
			}
			if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), nil, &out); err != nil {
				return nil, err
			}
			batch = out.Repos
		} else if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/user/repos?visibility=private&sort=pushed&per_page=100&page=%d", page), nil, &batch); err != nil {
			return nil, err
		}
		for _, r := range batch {
			// An App's own permissions are not the user's, so "admin" is absent there.
			if r.Private && !r.Archived && (c.cred.IsApp() || r.Permissions.Admin) {
				names = append(names, r.FullName)
			}
		}
		if len(batch) < 100 {
			break
		}
	}
	return names, nil
}

// ClockSlack is how far this machine's clock may be from GitHub's. Certificates,
// sign-ins as a GitHub App and the times in job logs need it to be about right.
const ClockSlack = 5 * time.Minute

// Job is a workflow job that wants, or has, a runner.
type Job struct {
	ID         int64     `json:"id"`
	Run        int64     `json:"run_id"`
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"` // once it has ended
	Labels     []string  `json:"labels"`
	Runner     string    `json:"runner_name"`
	Created    time.Time `json:"created_at"`
	Started    time.Time `json:"started_at"`
	Completed  time.Time `json:"completed_at"`
	URL        string    `json:"html_url"`
}

// Job looks up one job.
func (c *Client) Job(ctx context.Context, t config.Target, id int64) (j Job, err error) {
	err = c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/actions/jobs/%d", t, id), nil, &j)
	return j, err
}

// JobOn finds the job of a workflow run that a runner had. Runners here have one job
// each, and names that are never used again.
func (c *Client) JobOn(ctx context.Context, repo string, run int64, runner string) (Job, error) {
	pages := 10 // GitHub allows 256 jobs per matrix, and re-runs count, too
	if c.known(repo).public {
		pages = 1
	}
	for page := 1; page <= pages; page++ {
		if err := c.spend(repo); err != nil {
			return Job{}, err
		}
		var out struct {
			Jobs []Job `json:"jobs"`
		}
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?filter=all&per_page=100&page=%d", repo, run, page), nil, &out); err != nil {
			return Job{}, err
		}
		for _, j := range out.Jobs {
			if j.Runner == runner {
				return j, nil
			}
		}
		if len(out.Jobs) < 100 {
			break
		}
	}
	return Job{}, fmt.Errorf("GitHub lists no job of run %d for the runner %s", run, runner)
}

// ActiveJobs lists the queued and running jobs of a repo.
func (c *Client) ActiveJobs(ctx context.Context, t config.Target) ([]Job, error) {
	var jobs []Job
	seen := map[int64]bool{}
	for _, status := range []string{"queued", "in_progress"} {
		var runs struct {
			Runs []struct {
				ID int64 `json:"id"`
			} `json:"workflow_runs"`
		}
		if err := c.look(ctx, t.String(), "/repos/"+t.String()+"/actions/runs?per_page=100&status="+status, &runs); err != nil {
			if e := new(Error); errors.As(err, &e) && e.Status == http.StatusForbidden && e.Wait == 0 {
				return nil, fmt.Errorf("%w: %w", ErrNoActions, err)
			}
			return nil, err
		}
		for _, r := range runs.Runs {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			for page := 1; ; page++ {
				var out struct {
					Jobs []Job `json:"jobs"`
				}
				if err := c.look(ctx, t.String(), fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?filter=latest&per_page=100&page=%d", t, r.ID, page), &out); err != nil {
					return nil, err
				}
				for _, j := range out.Jobs {
					if j.Status == "queued" || j.Status == "in_progress" {
						jobs = append(jobs, j)
					}
				}
				if len(out.Jobs) < 100 {
					break
				}
			}
		}
	}
	c.forget(t, seen)
	return jobs, nil
}

// Run is a workflow run.
type Run struct {
	ID             int64  `json:"id"`
	Event          string `json:"event"`
	Path           string `json:"path"` // of the workflow file
	HeadBranch     string `json:"head_branch"`
	HeadRepository struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	// Called lists the reusable workflows it uses, also those that they call.
	Called []struct {
		Path string `json:"path"` // "owner/repo/path@ref"
	} `json:"referenced_workflows"`
}

// Run describes one workflow run of "owner/repo".
func (c *Client) Run(ctx context.Context, repo string, id int64) (r Run, err error) {
	err = c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/actions/runs/%d", repo, id), nil, &r)
	return r, err
}

// CancelRun asks GitHub to end a whole workflow run: it cannot cancel single
// jobs. GitHub refuses if the run has ended, or if the credential lacks
// "Actions: write", which nothing else here needs.
func (c *Client) CancelRun(ctx context.Context, t config.Target, id int64) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/actions/runs/%d/cancel", t, id), nil, nil)
}

// DefaultBranch names the default branch of "owner/repo".
func (c *Client) DefaultBranch(ctx context.Context, repo string) (string, error) {
	var r struct {
		Branch string `json:"default_branch"`
	}
	err := c.do(ctx, http.MethodGet, "/repos/"+repo, nil, &r)
	return r.Branch, err
}

// RepoID is GitHub's number for "owner/repo". Unlike the name, it never passes
// to another repo. It also says whether the repo is public: its jobs may then be
// those of strangers, who must not read what is kept for it.
func (c *Client) RepoID(ctx context.Context, repo string) (id int64, public bool, err error) {
	var r struct {
		ID      int64 `json:"id"`
		Private *bool `json:"private"`
	}
	err = c.do(ctx, http.MethodGet, "/repos/"+repo, nil, &r)
	if err == nil {
		err = private(repo, r.ID, r.Private)
		if public = errors.As(err, new(*PublicError)); public {
			err = nil
		}
	}
	if err == nil && r.ID == 0 {
		err = errors.New("GitHub did not say which repo " + repo + " is")
	}
	if err != nil {
		return 0, false, err
	}
	return r.ID, public, nil
}

// forget drops cached job lists of runs that ended.
func (c *Client) forget(t config.Target, active map[int64]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := "/repos/" + t.String() + "/actions/runs/"
	for path := range c.cache {
		var id int64
		if rest, ok := strings.CutPrefix(path, prefix); ok {
			if _, err := fmt.Sscanf(rest, "%d/", &id); err == nil && !active[id] {
				delete(c.cache, path)
			}
		}
	}
}

// CreateRunner registers a single-use runner and returns its configuration.
func (c *Client) CreateRunner(ctx context.Context, t config.Target, name, label string) (int64, secret.Value, error) {
	in := map[string]any{"name": name, "runner_group_id": 1, "labels": []string{label}, "work_folder": "_work"}
	var out struct {
		Runner struct {
			ID int64 `json:"id"`
		} `json:"runner"`
		Config string `json:"encoded_jit_config"`
	}
	err := c.do(ctx, http.MethodPost, runnersPath(t)+"/generate-jitconfig", in, &out)
	return out.Runner.ID, secret.New(out.Config), explain(t, err)
}

// ErrBusy means a runner is running a job and was not removed.
var ErrBusy = errors.New("the runner is running a job")

// RemoveRunner removes a runner's registration. One that is gone is fine.
func (c *Client) RemoveRunner(ctx context.Context, t config.Target, id int64) error {
	err := c.do(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", runnersPath(t), id), nil, nil)
	switch StatusOf(err) {
	case http.StatusNotFound:
		return nil
	case http.StatusUnprocessableEntity:
		return ErrBusy
	}
	return err
}

// Runner is a registration as GitHub lists it.
type Runner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Busy   bool   `json:"busy"`
}

// Runners lists a target's registered runners.
func (c *Client) Runners(ctx context.Context, t config.Target) ([]Runner, error) {
	var out struct {
		Runners []Runner `json:"runners"`
	}
	err := c.do(ctx, http.MethodGet, runnersPath(t)+"?per_page=100", nil, &out)
	return out.Runners, explain(t, err)
}

// TokenLink opens GitHub's token form with everything filled in except the
// choice of repos, which the form cannot take from a link. files is for updates
// from a private repo of the same owner: every token can read public ones.
func TokenLink(targets []config.Target, files bool) string {
	q := url.Values{
		"name":        {app.Name},
		"description": {"Lets " + app.Name + " run GitHub Actions jobs on your own machine"},
		"expires_in":  {tokenDays},
		"actions":     {"read"},
	}
	if files {
		q.Set("contents", "read")
	}
	if len(targets) == 0 {
		q.Set("administration", "write")
	} else {
		q.Set("administration", "read")
		q.Set("target_name", targets[0].Owner)
	}
	for _, t := range targets {
		if t.IsOrg() {
			q.Set("organization_self_hosted_runners", "write")
		} else {
			q.Set("administration", "write")
		}
	}
	return tokenForm + q.Encode()
}

const tokenForm = "https://github.com/settings/personal-access-tokens/new?"

// tokenDays is the most that GitHub's form takes. With 366 it shows an error.
const tokenDays = "365"

// UpdateTokenLink is the form for a token that can read this project's
// releases, and nothing else.
func UpdateTokenLink() string {
	owner, _, _ := strings.Cut(app.Project(), "/")
	return tokenForm + url.Values{
		"name": {app.Name + "-updates"}, "description": {"Lets " + app.Name + " download its own updates"},
		"expires_in": {tokenDays}, "contents": {"read"}, "target_name": {owner},
	}.Encode()
}
