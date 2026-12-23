package models

// AI endpoint policy types (instance-admin settings slice).

// AIAgentEndpoint is one entry of the instance AI endpoint policy: the
// provider identifier and its canonical HTTPS base URL. The shape is exact —
// there are no enabled/allowed extensions; membership in the list IS the
// allow decision.
//
// ProviderID is an opaque provider identifier (it is NOT required to match a
// model_provider row — endpoint policy and the provider catalog are separate
// concerns). BaseURL always holds the canonical value produced by
// config.CanonicalAIBaseURL: lowercase scheme and host, default port
// stripped, no trailing slash, HTTPS only, no userinfo, query, fragment,
// percent escape, backslash, or "."/".." path segments.
type AIAgentEndpoint struct {
	ProviderID string `json:"provider_id"`
	BaseURL    string `json:"base_url"`
}

// InstanceAIEndpoints is the instance-wide AI endpoint policy, exposed by
// the dedicated admin routes GET/PUT /api/v1/instance/settings/ai-endpoints
// (the JSON shape is exactly {endpoints:[{provider_id,base_url}]}). PUT is a
// FULL ATOMIC REPLACEMENT: an explicit empty list is the valid deny-all
// policy, a missing/null list is invalid, and a rejected PUT never modifies
// the stored policy. A fresh installation (no instance_setting row) reports
// the EMPTY, non-nil list — fail-closed until an admin authorizes an
// endpoint.
type InstanceAIEndpoints struct {
	Endpoints []AIAgentEndpoint `json:"endpoints"`
}
