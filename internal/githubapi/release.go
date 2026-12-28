package githubapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// RepoFile reads a file from a repo's default branch.
func (c *Client) RepoFile(ctx context.Context, t config.Target, path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	resp, err := c.open(ctx, "/repos/"+t.String()+"/contents/"+path, "application/vnd.github.raw+json", 0)
	if err != nil {
		return nil, err
	}
	return readAll(resp, 1<<20)
}

// CanSee reports whether the credential covers a repo at all.
func (c *Client) CanSee(ctx context.Context, t config.Target) error {
	return c.read(ctx, func(token secret.Value) error {
		return c.send(ctx, token, http.MethodGet, "/repos/"+t.String(), nil, nil)
	})
}

// Hidden reports whether GitHub shows a repo to nobody without a credential, as it
// does with private ones. If GitHub cannot be asked, the answer is no.
func Hidden(ctx context.Context, repo string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DefaultBase+"/repos/"+repo, nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusNotFound
}

// Asset is a file of a release.
type Asset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"` // "sha256:...", if GitHub worked it out
}

// Assets lists the files of the published release with a tag.
func (c *Client) Assets(ctx context.Context, t config.Target, tag string) ([]Asset, error) {
	var out struct {
		Assets []Asset `json:"assets"`
	}
	err := c.read(ctx, func(token secret.Value) error {
		return c.send(ctx, token, http.MethodGet, "/repos/"+t.String()+"/releases/tags/"+url.PathEscape(tag), nil, &out)
	})
	return out.Assets, err
}

// OpenAsset starts to download a file of a release, from an offset if the
// server allows it: then the answer's status is 206. The caller closes the body.
func (c *Client) OpenAsset(ctx context.Context, t config.Target, id, from int64) (*http.Response, error) {
	return c.open(ctx, fmt.Sprintf("/repos/%s/releases/assets/%d", t, id), "application/octet-stream", from)
}

// open is a GET whose answer may be large, so that only ctx limits its time.
func (c *Client) open(ctx context.Context, path, accept string, from int64) (resp *http.Response, err error) {
	err = c.read(ctx, func(token secret.Value) (err error) {
		resp, err = c.openWith(ctx, token, path, accept, from)
		return err
	})
	return resp, err
}

func (c *Client) openWith(ctx context.Context, token secret.Value, path, accept string, from int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", app.Name)
	if !token.Empty() {
		req.Header.Set("Authorization", "Bearer "+token.Reveal())
	}
	if from > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
	}
	// GitHub sends downloads on to a storage server, with a link that needs no
	// credential. It must not see ours.
	h := &http.Client{Transport: c.HTTP.Transport, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("too many redirects")
		}
		if next.URL.Host != req.URL.Host || next.URL.Scheme != req.URL.Scheme {
			next.Header.Del("Authorization")
		}
		if req.URL.Scheme == "https" && next.URL.Scheme != "https" {
			return errors.New("GitHub sent the download to an address without encryption")
		}
		return nil
	}}
	resp, err := h.Do(req)
	if err != nil {
		// Its text has the link, which lets anyone download the file for a while.
		var failed *url.Error
		if errors.As(err, &failed) {
			err = failed.Err
		}
		return nil, fmt.Errorf("cannot reach GitHub: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		raw, _ := readAll(resp, 64<<10)
		return nil, refusal(resp, raw)
	}
	return resp, nil
}
