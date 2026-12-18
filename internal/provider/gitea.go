package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

// systemPath returns the host PATH for the git subprocess (git itself is
// the only external tool needed for push).
func systemPath() string {
	if p := os.Getenv("PATH"); p != "" {
		return p
	}
	return "/usr/bin:/bin"
}

// APIError is a non-2xx provider response. Callers branch on StatusCode
// (errors.As), never on message substrings: e.g. CreateRepo falls back to
// the user scope on 403/404, and S7 treats CreateBranch 409 as
// already-exists on re-run.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("provider: %d %s", e.StatusCode, e.Message)
}

// Gitea talks to a Gitea instance over its REST API v1.
type Gitea struct {
	// HTTPClient defaults to http.DefaultClient when nil.
	HTTPClient *http.Client
}

func (g *Gitea) client() *http.Client {
	if g.HTTPClient != nil {
		return g.HTTPClient
	}
	return http.DefaultClient
}

type giteaError struct {
	Message string `json:"message"`
}

// do performs one API call and decodes the JSON response into out (when
// non-nil). Non-2xx becomes an *APIError carrying the status code.
func (g *Gitea) do(ctx context.Context, method, baseURL, token, path string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(baseURL, "/")+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "token "+token)
	res, err := g.client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		var ge giteaError
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		_ = json.Unmarshal(b, &ge)
		if ge.Message == "" {
			ge.Message = res.Status
		}
		return &APIError{StatusCode: res.StatusCode, Message: ge.Message}
	}
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			return fmt.Errorf("gitea decode %s: %w", path, err)
		}
	}
	return nil
}

func repoPath(ref RepoRef) string {
	return "/repos/" + url.PathEscape(ref.Owner) + "/" + url.PathEscape(ref.Name)
}

// gitRemoteURL builds the HTTPS remote for git operations: instance root +
// repo path, with the token as userinfo (single escape via url.User —
// git/curl decode it once, so special characters survive).
func gitRemoteURL(ref RepoRef, token string) (string, error) {
	u, err := url.Parse(strings.TrimRight(ref.BaseURL, "/"))
	if err != nil {
		return "", fmt.Errorf("bad base_url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("base_url must be http(s)")
	}
	u.User = url.User(token)
	u.Path = strings.TrimRight(u.Path, "/") + repoPath(ref)
	return u.String(), nil
}

// CreateRepo creates the repository under the token's user, falling back
// to the user scope when the owner is an organization the token cannot
// create in (403/404). It returns the ref actually created — on fallback
// the owner is the token's username, so callers (S7) can correct their
// records instead of 404ing on org-scoped calls later.
func (g *Gitea) CreateRepo(ctx context.Context, in CreateRepoIn) (RepoRef, error) {
	body := map[string]any{
		"name":      in.Ref.Name,
		"auto_init": in.AutoInit,
		"private":   true,
	}
	err := g.do(ctx, http.MethodPost, in.Ref.BaseURL, in.Token, "/orgs/"+url.PathEscape(in.Ref.Owner)+"/repos", body, nil)
	if err == nil {
		return in.Ref, nil
	}
	var ae *APIError
	if !errors.As(err, &ae) || (ae.StatusCode != 403 && ae.StatusCode != 404) {
		return RepoRef{}, err
	}
	if err := g.do(ctx, http.MethodPost, in.Ref.BaseURL, in.Token, "/user/repos", body, nil); err != nil {
		return RepoRef{}, err
	}
	// Resolve the token's username so the returned ref is accurate.
	var me struct {
		Username string `json:"username"`
	}
	if err := g.do(ctx, http.MethodGet, in.Ref.BaseURL, in.Token, "/user", nil, &me); err != nil {
		return RepoRef{}, err
	}
	return RepoRef{BaseURL: in.Ref.BaseURL, Owner: me.Username, Name: in.Ref.Name}, nil
}

// CreateBranch creates a branch from an existing ref (Gitea:
// new_branch_name + old_ref_name; 409 when it already exists).
func (g *Gitea) CreateBranch(ctx context.Context, in BranchIn) error {
	body := map[string]any{"new_branch_name": in.Branch}
	if in.FromRef != "" {
		body["old_ref_name"] = in.FromRef
	}
	return g.do(ctx, http.MethodPost, in.Ref.BaseURL, in.Token, repoPath(in.Ref)+"/branches", body, nil)
}

// Push pushes LocalDir's branch over HTTPS. The token is embedded in the
// remote URL for this call only (never persisted). The subprocess gets a
// minimal environment (no PACWAI_* secrets) and system/global git config
// is disabled — the checkout may have been touched during the untrusted
// agent phase (S5), so .git/config must not be trusted for execution.
func (g *Gitea) Push(ctx context.Context, in PushIn) error {
	if strings.HasPrefix(in.Branch, "-") {
		return fmt.Errorf("push: branch name must not start with '-'")
	}
	remote, err := gitRemoteURL(in.Ref, in.Token)
	if err != nil {
		return fmt.Errorf("push: %w", err)
	}
	args := []string{"-c", "credential.helper=", "push"}
	if in.Force {
		args = append(args, "--force")
	}
	args = append(args, "--", remote, in.Branch+":"+in.Branch)
	cmd := exec.CommandContext(ctx, "git", args...) // #nosec G204 — args are structured
	cmd.Dir = in.LocalDir
	cmd.Env = []string{
		"PATH=" + systemPath(),
		"HOME=/nonexistent",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("push %s: %s", in.Branch, maskToken(string(out), in.Token, remote))
	}
	return nil
}

// maskToken scrubs every encoding of the token (and the full remote URL)
// from a message that may quote the command line.
func maskToken(msg, token, remote string) string {
	msg = strings.ReplaceAll(msg, remote, remoteWithoutUser(remote))
	msg = strings.ReplaceAll(msg, url.QueryEscape(token), "***")
	msg = strings.ReplaceAll(msg, url.PathEscape(token), "***")
	msg = strings.ReplaceAll(msg, token, "***")
	return strings.TrimSpace(msg)
}

func remoteWithoutUser(remote string) string {
	if i := strings.Index(remote, "://"); i >= 0 {
		if at := strings.Index(remote[i+3:], "@"); at >= 0 {
			return remote[:i+3] + remote[i+3+at+1:]
		}
	}
	return remote
}

type giteaPR struct {
	Index   int    `json:"number"`
	HTMLURL string `json:"html_url"`
}

// CreatePR opens a pull request and returns its HTML URL.
func (g *Gitea) CreatePR(ctx context.Context, in PREIn) (string, error) {
	body := map[string]any{
		"head":  in.Head,
		"base":  in.Base,
		"title": in.Title,
		"body":  in.Body,
	}
	var pr giteaPR
	if err := g.do(ctx, http.MethodPost, in.Ref.BaseURL, in.Token, repoPath(in.Ref)+"/pulls", body, &pr); err != nil {
		return "", err
	}
	return pr.HTMLURL, nil
}

type giteaPRListEntry struct {
	Index   int    `json:"number"`
	State   string `json:"state"`
	Merged  bool   `json:"merged"`
	HTMLURL string `json:"html_url"`
	Head    struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"base"`
	} `json:"base"`
}

const prPageSize = 50

// ListPRs lists pull requests (open by default), optionally filtered by
// head branch. Gitea lists without a head filter, so filtering is
// client-side; pagination walks pages until a short one so the merge
// stage cannot miss a PR hidden past the first page.
func (g *Gitea) ListPRs(ctx context.Context, in PRListIn) ([]PRInfo, error) {
	state := in.State
	if state == "" {
		state = "open"
	}
	var out []PRInfo
	for page := 1; page <= 20; page++ { // hard cap: 1000 PRs
		q := url.Values{}
		q.Set("state", state)
		q.Set("limit", fmt.Sprint(prPageSize))
		q.Set("page", fmt.Sprint(page))
		var entries []giteaPRListEntry
		path := repoPath(in.Ref) + "/pulls?" + q.Encode()
		if err := g.do(ctx, http.MethodGet, in.Ref.BaseURL, in.Token, path, nil, &entries); err != nil {
			return nil, err
		}
		for _, e := range entries {
			if in.Head != "" && e.Head.Ref != in.Head {
				continue
			}
			out = append(out, PRInfo{Index: e.Index, Head: e.Head.Ref, Base: e.Base.Ref, State: e.State, Merged: e.Merged, HTMLURL: e.HTMLURL})
		}
		if len(entries) < prPageSize {
			break
		}
	}
	return out, nil
}

// SetStatus posts a commit status (success | failure | warning | error).
func (g *Gitea) SetStatus(ctx context.Context, in StatusIn) error {
	body := map[string]any{
		"state":       in.State,
		"context":     in.Context,
		"description": in.Description,
	}
	return g.do(ctx, http.MethodPost, in.Ref.BaseURL, in.Token, repoPath(in.Ref)+"/statuses/"+url.PathEscape(in.SHA), body, nil)
}

// Comment posts a comment on a pull request (Gitea: issue comments).
func (g *Gitea) Comment(ctx context.Context, in CommentIn) error {
	body := map[string]any{"body": in.Body}
	path := fmt.Sprintf("%s/issues/%d/comments", repoPath(in.Ref), in.IssueIndex)
	return g.do(ctx, http.MethodPost, in.Ref.BaseURL, in.Token, path, body, nil)
}
