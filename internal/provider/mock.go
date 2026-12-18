package provider

import (
	"context"
	"fmt"
	"sync"
)

// Mock is an in-memory Provider for CI/dev/local (PACWAI_GIT_PROVIDER=mock).
// It records every call so tests can assert on the delivery flow without
// a git host. Not safe for concurrent use beyond the mutex below.
type Mock struct {
	mu       sync.Mutex
	repos    map[string]bool // "owner/name" -> exists
	branches map[string]bool // "owner/name:branch" -> exists
	prs      []PRInfo
	prSeq    int
	statuses []StatusIn
	comments []CommentIn
	pushes   []PushIn
	calls    []string // call log, e.g. "CreatePR owner/name"
}

// NewMock builds an empty mock provider.
func NewMock() *Mock {
	return &Mock{
		repos:    map[string]bool{},
		branches: map[string]bool{},
	}
}

func repoKey(ref RepoRef) string { return ref.Owner + "/" + ref.Name }

// Calls returns the recorded call log (for test assertions).
func (m *Mock) Calls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.calls))
	copy(out, m.calls)
	return out
}

// PRs returns the recorded pull requests.
func (m *Mock) PRs() []PRInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PRInfo, len(m.prs))
	copy(out, m.prs)
	return out
}

// Statuses returns the recorded commit statuses.
func (m *Mock) Statuses() []StatusIn {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]StatusIn, len(m.statuses))
	copy(out, m.statuses)
	return out
}

// Comments returns the recorded PR comments.
func (m *Mock) Comments() []CommentIn {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CommentIn, len(m.comments))
	copy(out, m.comments)
	return out
}

// Pushes returns the recorded pushes.
func (m *Mock) Pushes() []PushIn {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PushIn, len(m.pushes))
	copy(out, m.pushes)
	return out
}

func (m *Mock) CreateRepo(_ context.Context, in CreateRepoIn) (RepoRef, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, "CreateRepo "+repoKey(in.Ref))
	if m.repos[repoKey(in.Ref)] {
		return RepoRef{}, fmt.Errorf("mock: repo %s already exists", repoKey(in.Ref))
	}
	m.repos[repoKey(in.Ref)] = true
	return in.Ref, nil
}

func (m *Mock) CreateBranch(_ context.Context, in BranchIn) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, "CreateBranch "+repoKey(in.Ref)+":"+in.Branch)
	key := repoKey(in.Ref) + ":" + in.Branch
	if m.branches[key] {
		return fmt.Errorf("mock: branch %s already exists", in.Branch)
	}
	m.branches[key] = true
	return nil
}

func (m *Mock) Push(_ context.Context, in PushIn) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, "Push "+repoKey(in.Ref)+":"+in.Branch)
	// Fidelity with Gitea: pushing an unknown repository fails.
	if !m.repos[repoKey(in.Ref)] {
		return fmt.Errorf("mock: repo %s not found", repoKey(in.Ref))
	}
	m.pushes = append(m.pushes, in)
	return nil
}

func (m *Mock) CreatePR(_ context.Context, in PREIn) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, "CreatePR "+repoKey(in.Ref))
	// Fidelity with Gitea: the repo and the head branch must exist.
	if !m.repos[repoKey(in.Ref)] {
		return "", fmt.Errorf("mock: repo %s not found", repoKey(in.Ref))
	}
	if !m.branches[repoKey(in.Ref)+":"+in.Head] {
		return "", fmt.Errorf("mock: head branch %s not found", in.Head)
	}
	m.prSeq++
	html := fmt.Sprintf("%s/%s/pulls/%d", in.Ref.BaseURL, repoKey(in.Ref), m.prSeq)
	m.prs = append(m.prs, PRInfo{
		Index:   m.prSeq,
		Head:    in.Head,
		Base:    in.Base,
		State:   "open",
		HTMLURL: html,
	})
	return html, nil
}

func (m *Mock) ListPRs(_ context.Context, in PRListIn) ([]PRInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, "ListPRs "+repoKey(in.Ref))
	state := in.State
	if state == "" {
		state = "open"
	}
	var out []PRInfo
	for _, p := range m.prs {
		if in.Head != "" && p.Head != in.Head {
			continue
		}
		if state != "all" && p.State != state {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func (m *Mock) SetStatus(_ context.Context, in StatusIn) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, "SetStatus "+repoKey(in.Ref)+"@"+in.SHA)
	m.statuses = append(m.statuses, in)
	return nil
}

func (m *Mock) Comment(_ context.Context, in CommentIn) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, fmt.Sprintf("Comment %s#%d", repoKey(in.Ref), in.IssueIndex))
	m.comments = append(m.comments, in)
	return nil
}

// Compile-time interface checks.
var (
	_ Provider = (*Gitea)(nil)
	_ Provider = (*Mock)(nil)
)
