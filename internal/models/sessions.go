package models

// M2 S11 session types (design m2-plan S10/S11): interactive agent
// sessions, the user's own credentials, and their VS Code profile.

const (
	// Agent session lifecycle. created = record only (no pod yet);
	// running = the workspace pod is up; stopped = the user (or idle
	// reaping) tore it down; error = the pod failed to start.
	SessionCreated = "created"
	SessionRunning = "running"
	SessionStopped = "stopped"
	SessionError   = "error"

	// user_secret kind — the one credential class a session is launched with
	// (the user's git PAT). The legacy provider class is retired: model-provider
	// credentials live in the shared model_provider definitions, not in a
	// personal secret.
	SecretKindGit = "git"
)

func NewAgentSessionID() string { return newDomainID("ses") }
func NewUserSecretID() string   { return newDomainID("usec") }

// AgentSession is one user's interactive code-agent session in a project.
// Owner-only: the row is scoped to its creator (user_id) and is invisible
// to everyone else — including project maintainers (the personal domain
// follows the user). The pod coordinates are filled by the S11a-ii
// lifecycle once the workspace container is started.
//
// Ref is stored verbatim (branch/tag/commit); it has no consumer yet, so
// format validation is an S11a-ii acceptance criterion — it must be
// sanitized/validated (git-ref, not shell) before the pod launch feeds it
// to clone/checkout (see @check S11a review).
type AgentSession struct {
	ID        string  `json:"id"`
	UserID    string  `json:"user_id"`
	ProjectID string  `json:"project_id"`
	AgentID   *string `json:"agent_id"`
	Title     string  `json:"title"`
	Ref       *string `json:"ref"`
	Status    string  `json:"status"`
	Saved     bool    `json:"saved"`
	// PersistentStorage selects the persistent workspace: a deterministic
	// ReadWriteOnce PVC per (user, project) pair instead of the historical
	// emptyDir (plan §1). False is the zero value and keeps the emptyDir
	// behaviour untouched. Never omitted from the JSON: the client always
	// sees the session's storage mode.
	PersistentStorage bool `json:"persistent_storage"`
	// StorageSize is the session's Kubernetes storage quantity (normalized,
	// e.g. "10Gi"): the requested size for a persistent session and the
	// effective PVC size once a persistent start recorded it. NULL (nil)
	// until a persistent start records one — serialized as null, never
	// omitted. The session PATCH cannot change it (plan §1: a size change
	// is an explicit growth at start, never a silent field edit).
	StorageSize  *string `json:"storage_size"`
	K8sNamespace *string `json:"k8s_namespace,omitempty"`
	K8sPod       *string `json:"k8s_pod,omitempty"`
	CreatedAt    any     `json:"created_at"`
	UpdatedAt    any     `json:"updated_at"`
}

// UserSecret is one of the user's stored credentials (the git PAT).
// TokenEncrypted is AES-256-GCM and json:"-" — it is never serialized.
// The plaintext is write-only: API responses never return it, and it is
// decrypted only for session-container injection (domain-internal).
type UserSecret struct {
	ID             string `json:"id"`
	UserID         string `json:"user_id"`
	Kind           string `json:"kind"`
	TokenEncrypted []byte `json:"-"`
	CreatedAt      any    `json:"created_at"`
	UpdatedAt      any    `json:"updated_at"`
}

// VSCodeProfile is the user's editor configuration, applied at
// openvscode-server launch (S10). Extensions is the overlay on the base
// image's common set; Settings is the user's settings.json.
type VSCodeProfile struct {
	UserID     string         `json:"user_id"`
	Extensions []string       `json:"extensions"`
	Settings   map[string]any `json:"settings"`
	CreatedAt  any            `json:"created_at"`
	UpdatedAt  any            `json:"updated_at"`
}
