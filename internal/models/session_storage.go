package models

// Session persistent-storage types (plan "Sessions VS Code — PVC persistant
// et clonage multi-dépôts", §1; migration 0017).

// InstanceSessionStorageSettings is the instance-wide persistent-session
// storage policy, exposed by the dedicated admin routes
// GET/PUT /api/v1/instance/settings/session-storage (plan §1). The shape is
// exact — there are no fixed global thresholds: the admin fixes the whole
// interval. PUT is a FULL ATOMIC REPLACEMENT:
//
//   - a missing row (fresh installation) is {enabled:false, bounds:null};
//     a GET never resurrects fixed defaults;
//   - enabled=true requires both bounds non-null: positive Kubernetes
//     quantities (resource.Quantity-normalized — "10240Mi" stores as
//     "10Gi", quantities are never compared as strings) with
//     min_storage_size <= max_storage_size;
//   - enabled=false stores and returns {false, null, null} — deactivation
//     erases no PVC and touches no pod, it only refuses future persistent
//     starts (including reattach) until an admin re-enables with explicit
//     bounds again.
//
// Bounds are pointers so the JSON distinguishes absent/null from a value;
// when enabled they are always non-nil.
type InstanceSessionStorageSettings struct {
	Enabled        bool    `json:"enabled"`
	MinStorageSize *string `json:"min_storage_size"`
	MaxStorageSize *string `json:"max_storage_size"`
}

// InstanceGitCloneSettings is the instance-admin HTTPS host allowlist for
// cloning with the personal PAT, exposed by the dedicated admin routes
// GET/PUT /instance/settings/git-clone (plan §1/§3). Entries are canonical
// EXACT hosts ("host" or "host:port") — no wildcard, no suffix, no scheme,
// no path. The initial list is empty and fail-closed: no host may receive
// the PAT until an admin has explicitly authorized it.
type InstanceGitCloneSettings struct {
	AllowedHosts []string `json:"allowed_hosts"`
}
