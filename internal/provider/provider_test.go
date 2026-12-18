package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMockDeliveryFlow(t *testing.T) {
	ctx := context.Background()
	m := NewMock()
	ref := RepoRef{BaseURL: "https://git.example.com", Owner: "acme", Name: "api"}

	created, err := m.CreateRepo(ctx, CreateRepoIn{Ref: ref, AutoInit: true})
	if err != nil || created.Name != "api" {
		t.Fatal(err, created)
	}
	if _, err := m.CreateRepo(ctx, CreateRepoIn{Ref: ref}); err == nil {
		t.Fatal("duplicate repo accepted")
	}
	if err := m.CreateBranch(ctx, BranchIn{Ref: ref, Branch: "feat/x", FromRef: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateBranch(ctx, BranchIn{Ref: ref, Branch: "feat/x"}); err == nil {
		t.Fatal("duplicate branch accepted")
	}
	if err := m.Push(ctx, PushIn{Ref: ref, LocalDir: "/tmp/wd", Branch: "feat/x"}); err != nil {
		t.Fatal(err)
	}
	url, err := m.CreatePR(ctx, PREIn{Ref: ref, Head: "feat/x", Base: "main", Title: "T", Body: "B"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(url, "/acme/api/pulls/1") {
		t.Fatalf("pr url = %q", url)
	}
	// ListPRs: head filter + state filter.
	prs, err := m.ListPRs(ctx, PRListIn{Ref: ref, Head: "other"})
	if err != nil || len(prs) != 0 {
		t.Fatalf("head filter: %v %v", prs, err)
	}
	prs, err = m.ListPRs(ctx, PRListIn{Ref: ref, Head: "feat/x"})
	if err != nil || len(prs) != 1 || prs[0].Index != 1 {
		t.Fatalf("head filter hit: %v %v", prs, err)
	}
	if err := m.SetStatus(ctx, StatusIn{Ref: ref, SHA: "abc", State: "success", Context: "ci"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Comment(ctx, CommentIn{Ref: ref, IssueIndex: 1, Body: "lgtm"}); err != nil {
		t.Fatal(err)
	}
	if len(m.Statuses()) != 1 || len(m.Comments()) != 1 || len(m.Pushes()) != 1 {
		t.Fatalf("recorded: statuses=%d comments=%d pushes=%d", len(m.Statuses()), len(m.Comments()), len(m.Pushes()))
	}
	calls := m.Calls()
	// 2 CreateRepo (1 dup rejected) + 2 CreateBranch (1 dup rejected) +
	// Push + CreatePR + 2 ListPRs + SetStatus + Comment.
	if len(calls) != 10 {
		t.Fatalf("calls = %v", calls)
	}
}

func TestMockFidelity(t *testing.T) {
	ctx := context.Background()
	m := NewMock()
	ref := RepoRef{BaseURL: "https://git.example.com", Owner: "acme", Name: "api"}
	// Push and CreatePR fail on unknown repos (Gitea parity).
	if err := m.Push(ctx, PushIn{Ref: ref, Branch: "x"}); err == nil {
		t.Fatal("push to unknown repo accepted")
	}
	if _, err := m.CreatePR(ctx, PREIn{Ref: ref, Head: "x", Base: "main"}); err == nil {
		t.Fatal("PR on unknown repo accepted")
	}
	if _, err := m.CreateRepo(ctx, CreateRepoIn{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	// CreatePR fails on unknown head branch.
	if _, err := m.CreatePR(ctx, PREIn{Ref: ref, Head: "nope", Base: "main"}); err == nil {
		t.Fatal("PR on unknown head branch accepted")
	}
	if err := m.CreateBranch(ctx, BranchIn{Ref: ref, Branch: "feat"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreatePR(ctx, PREIn{Ref: ref, Head: "feat", Base: "main"}); err != nil {
		t.Fatal(err)
	}
}

func TestNewFactory(t *testing.T) {
	if _, err := New("gitea"); err != nil {
		t.Fatal(err)
	}
	if _, err := New("mock"); err != nil {
		t.Fatal(err)
	}
	// Empty kind must NOT silently default to mock: production forgetfulness
	// would ship in-memory delivery.
	if _, err := New(""); err == nil {
		t.Fatal("empty kind accepted")
	}
	if _, err := New("svn"); err == nil {
		t.Fatal("unknown kind accepted")
	}
}

func TestGitRemoteURL(t *testing.T) {
	ref := RepoRef{BaseURL: "https://git.example.com/", Owner: "acme", Name: "api"}
	got, err := gitRemoteURL(ref, "tok+1/2=")
	if err != nil {
		t.Fatal(err)
	}
	// Token single-escaped in userinfo (RFC 3986 sub-delims stay literal,
	// '/' is escaped — git/curl decode once); repo path appended; no
	// double escape.
	if !strings.HasPrefix(got, "https://tok+1%2F2=@git.example.com/repos/acme/api") {
		t.Fatalf("remote = %q", got)
	}
	if strings.Contains(got, "%25") {
		t.Fatalf("double escape in remote = %q", got)
	}
	if _, err := gitRemoteURL(RepoRef{BaseURL: "ftp://x", Owner: "o", Name: "n"}, "t"); err == nil {
		t.Fatal("non-http base_url accepted")
	}
}

func TestMaskToken(t *testing.T) {
	token := "tok+1/2="
	remote := "https://tok+1%2F2=@git.example.com/repos/acme/api"
	msg := "fatal: " + remote + " and " + token + " and " + url.QueryEscape(token)
	out := maskToken(msg, token, remote)
	if strings.Contains(out, token) || strings.Contains(out, url.QueryEscape(token)) || strings.Contains(out, "@") {
		t.Fatalf("credentials leaked in masked message: %q", out)
	}
	// The credential-free remote stays for debugging, the token is masked.
	if !strings.Contains(out, "***") || !strings.Contains(out, "https://git.example.com/repos/acme/api") {
		t.Fatalf("mask marker or clean url missing: %q", out)
	}
}

func TestGiteaPushRejectsDashBranch(t *testing.T) {
	g := &Gitea{}
	err := g.Push(context.Background(), PushIn{
		Ref:      RepoRef{BaseURL: "https://git.example.com", Owner: "o", Name: "n"},
		LocalDir: "/tmp", Branch: "--receive-pack=evil",
	})
	if err == nil || !strings.Contains(err.Error(), "must not start with '-'") {
		t.Fatalf("err = %v", err)
	}
}

func TestGiteaCreateRepoOrgFallbackReturnsTokenUser(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/orgs/"):
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"message":"forbidden"}`))
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"username":"tok-user"}`))
		default:
			w.WriteHeader(201)
		}
	}))
	t.Cleanup(srv.Close)
	g := &Gitea{HTTPClient: srv.Client()}
	created, err := g.CreateRepo(context.Background(), CreateRepoIn{
		Ref: RepoRef{BaseURL: srv.URL, Owner: "acme", Name: "api"}, AutoInit: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Owner != "tok-user" || created.Name != "api" {
		t.Fatalf("created = %v", created)
	}
	if len(paths) != 3 || paths[0] != "/orgs/acme/repos" || paths[1] != "/user/repos" || paths[2] != "/user" {
		t.Fatalf("paths = %v", paths)
	}
}

func TestGiteaAPIErrorTyped(t *testing.T) {
	h := newGiteaHarness(t, 409, map[string]any{"message": "conflicted"})
	g := &Gitea{HTTPClient: h.srv.Client()}
	err := g.CreateBranch(context.Background(), BranchIn{
		Ref: RepoRef{BaseURL: h.srv.URL, Owner: "o", Name: "n"}, Branch: "x",
	})
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 409 {
		t.Fatalf("err = %v (%T)", err, err)
	}
	// A message containing "403" must NOT trigger the CreateRepo fallback.
	h2 := newGiteaHarness(t, 500, map[string]any{"message": "error 403 upstream"})
	g2 := &Gitea{HTTPClient: h2.srv.Client()}
	if _, err := g2.CreateRepo(context.Background(), CreateRepoIn{Ref: RepoRef{BaseURL: h2.srv.URL, Owner: "o", Name: "n"}}); err == nil {
		t.Fatal("500 with 403 in message triggered fallback")
	}
	if len(h2.requests) != 1 {
		t.Fatalf("fallback fired: %v", h2.requests)
	}
}

func TestGiteaListPRsPaginationAndMerged(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages = append(pages, r.URL.Query().Get("page"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			entries := make([]map[string]any, 0, prPageSize)
			for i := 0; i < prPageSize; i++ {
				entries = append(entries, map[string]any{
					"number": i + 1, "state": "closed", "merged": false, "html_url": "u",
					"head": map[string]any{"ref": "other"}, "base": map[string]any{"ref": "main"},
				})
			}
			_ = json.NewEncoder(w).Encode(entries)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"number": 51, "state": "closed", "merged": true, "html_url": "u51",
				"head": map[string]any{"ref": "feat/x"}, "base": map[string]any{"ref": "main"}},
		})
	}))
	t.Cleanup(srv.Close)
	g := &Gitea{HTTPClient: srv.Client()}
	prs, err := g.ListPRs(context.Background(), PRListIn{
		Ref: RepoRef{BaseURL: srv.URL, Owner: "o", Name: "n"}, Head: "feat/x", State: "all",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 || prs[0].Index != 51 || !prs[0].Merged {
		t.Fatalf("prs = %v", prs)
	}
	if len(pages) != 2 || pages[0] != "1" || pages[1] != "2" {
		t.Fatalf("pages = %v", pages)
	}
}

// giteaHarness spins an httptest server that records requests and serves
// canned Gitea responses.
type giteaHarness struct {
	t        *testing.T
	srv      *httptest.Server
	requests []recordedRequest
	status   int
	response any
}

type recordedRequest struct {
	Method string
	Path   string
	Auth   string
	Body   map[string]any
}

func newGiteaHarness(t *testing.T, status int, response any) *giteaHarness {
	h := &giteaHarness{t: t, status: status, response: response}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := recordedRequest{Method: r.Method, Path: r.URL.Path + r.URL.RawQuery, Auth: r.Header.Get("Authorization")}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&rec.Body)
		}
		h.requests = append(h.requests, rec)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(h.status)
		if h.response != nil {
			_ = json.NewEncoder(w).Encode(h.response)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func TestGiteaCreateBranchRequestShape(t *testing.T) {
	h := newGiteaHarness(t, 201, map[string]any{"name": "feat/x"})
	g := &Gitea{HTTPClient: h.srv.Client()}
	err := g.CreateBranch(context.Background(), BranchIn{
		Ref:     RepoRef{BaseURL: h.srv.URL, Owner: "acme", Name: "api"},
		Token:   "tok123",
		Branch:  "feat/x",
		FromRef: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.requests) != 1 {
		t.Fatalf("requests = %d", len(h.requests))
	}
	r := h.requests[0]
	if r.Method != http.MethodPost || r.Path != "/repos/acme/api/branches" {
		t.Fatalf("request = %s %s", r.Method, r.Path)
	}
	if r.Auth != "token tok123" {
		t.Fatalf("auth = %q", r.Auth)
	}
	if r.Body["new_branch_name"] != "feat/x" || r.Body["old_ref_name"] != "main" {
		t.Fatalf("body = %v", r.Body)
	}
}

func TestGiteaCreatePRReturnsURL(t *testing.T) {
	h := newGiteaHarness(t, 201, map[string]any{"number": 7, "html_url": "https://git.example.com/acme/api/pulls/7"})
	g := &Gitea{HTTPClient: h.srv.Client()}
	url, err := g.CreatePR(context.Background(), PREIn{
		Ref:   RepoRef{BaseURL: h.srv.URL, Owner: "acme", Name: "api"},
		Token: "tok", Head: "feat/x", Base: "main", Title: "T",
	})
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://git.example.com/acme/api/pulls/7" {
		t.Fatalf("url = %q", url)
	}
	r := h.requests[0]
	if r.Path != "/repos/acme/api/pulls" {
		t.Fatalf("path = %q", r.Path)
	}
	if r.Body["head"] != "feat/x" || r.Body["base"] != "main" {
		t.Fatalf("body = %v", r.Body)
	}
}

func TestGiteaSetStatusAndComment(t *testing.T) {
	h := newGiteaHarness(t, 201, map[string]any{})
	g := &Gitea{HTTPClient: h.srv.Client()}
	ref := RepoRef{BaseURL: h.srv.URL, Owner: "acme", Name: "api"}
	if err := g.SetStatus(context.Background(), StatusIn{Ref: ref, Token: "t", SHA: "abc123", State: "success", Context: "pacwai"}); err != nil {
		t.Fatal(err)
	}
	if err := g.Comment(context.Background(), CommentIn{Ref: ref, Token: "t", IssueIndex: 3, Body: "hi"}); err != nil {
		t.Fatal(err)
	}
	if h.requests[0].Path != "/repos/acme/api/statuses/abc123" {
		t.Fatalf("status path = %q", h.requests[0].Path)
	}
	if h.requests[1].Path != "/repos/acme/api/issues/3/comments" {
		t.Fatalf("comment path = %q", h.requests[1].Path)
	}
	if h.requests[1].Body["body"] != "hi" {
		t.Fatalf("comment body = %v", h.requests[1].Body)
	}
}

func TestGiteaListPRsHeadFilter(t *testing.T) {
	h := newGiteaHarness(t, 200, []map[string]any{
		{"number": 1, "state": "open", "html_url": "u1", "head": map[string]any{"ref": "feat/x"}, "base": map[string]any{"ref": "main"}},
		{"number": 2, "state": "open", "html_url": "u2", "head": map[string]any{"ref": "other"}, "base": map[string]any{"ref": "main"}},
	})
	g := &Gitea{HTTPClient: h.srv.Client()}
	prs, err := g.ListPRs(context.Background(), PRListIn{
		Ref: RepoRef{BaseURL: h.srv.URL, Owner: "acme", Name: "api"}, Head: "feat/x",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 || prs[0].Index != 1 || prs[0].Head != "feat/x" {
		t.Fatalf("prs = %v", prs)
	}
	if !strings.Contains(h.requests[0].Path, "state=open") {
		t.Fatalf("query = %q", h.requests[0].Path)
	}
}

func TestGiteaErrorPropagation(t *testing.T) {
	h := newGiteaHarness(t, 409, map[string]any{"message": " conflicted "})
	g := &Gitea{HTTPClient: h.srv.Client()}
	err := g.CreateBranch(context.Background(), BranchIn{
		Ref: RepoRef{BaseURL: h.srv.URL, Owner: "o", Name: "n"}, Branch: "x",
	})
	if err == nil || !strings.Contains(err.Error(), "conflicted") {
		t.Fatalf("err = %v", err)
	}
}
