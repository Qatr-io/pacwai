// Postgres-backed tests for provider-aware session startup
// (docs/provider-models-plan.md, "Contrat retenu" lines 16-20 and the
// "Test Design / Domaine" parity requirement).
//
// StartAgentSession must:
//   - resolve the nearest effective default model provider in the session
//     context {user, project, workspace} with a targeted lookup,
//   - use only that provider's effective key (own / inherited / nearest
//     override / cleared) — never the legacy user_secret.provider once a
//     default is resolved, even when the effective key is absent,
//   - keep the legacy user_secret.provider fallback (and no OpenCode
//     configuration) when no default provider exists,
//   - fail explicitly, BEFORE the session runner and without any fallback,
//     when the resolved default has an empty or all-disabled catalog or an
//     unreadable key blob,
//   - generate an OpenCode configuration that never contains the plaintext
//     or encrypted key (the key travels only as the runner's token channel),
//   - elect exactly the same default as ListEffectiveModelProviders'
//     IsEffectiveDefault across mixed scopes.
//
// The file also hosts direct targeted-resolution tests: the internal
// findDefaultModelProviderForContext seam that StartAgentSession relies on must
// agree with the public ListEffectiveModelProviders view field by field, across
// the four provider scopes, including the winning key metadata and blob.
//
// These tests are OPT-IN: they skip unless PACWAI_TEST_DB_URL is set to a DSN
// for a dedicated test database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:5432/pacwai_prov_pg_test?sslmode=disable' \
//	    go test ./internal/domain/ -run TestProviderSessionPG -v
//
// Fixtures come from providers_pg_test.go (newProviderPGService): every test
// runs inside its own freshly migrated, uniquely named schema that is dropped
// on cleanup; the application database is never touched. Assertions go through
// the PUBLIC StartAgentSession plus a recording fake runner, pinning the wire
// contract (SessionRequest.ProviderToken / SessionRequest.OpenCodeConfig)
// instead of internal helpers. Direct SQL is used only to corrupt blobs at
// rest (unreadable-ciphertext fixtures).
package domain

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// ---------- recording fake session runner ----------

// psxSessionRecorder records every SessionRequest handed to the session
// runner, so a test can assert exactly what a start would inject.
type psxSessionRecorder struct {
	starts []runner.SessionRequest
}

var _ runner.SessionRunner = (*psxSessionRecorder)(nil)

func (r *psxSessionRecorder) StartSession(_ context.Context, req runner.SessionRequest) (string, string, error) {
	r.starts = append(r.starts, req)
	return "psx-namespace", "psx-pod", nil
}

func (r *psxSessionRecorder) StopSession(_ context.Context, _, _ string) error { return nil }

func (r *psxSessionRecorder) SessionTarget(_ context.Context, _, _ string) (runner.SessionTarget, error) {
	return runner.SessionTarget{}, runner.ErrSessionTargetNotReady
}

func (r *psxSessionRecorder) lastRequest(t *testing.T) runner.SessionRequest {
	t.Helper()
	if len(r.starts) == 0 {
		t.Fatal("session runner received no StartSession call")
	}
	return r.starts[len(r.starts)-1]
}

func (r *psxSessionRecorder) startCount() int { return len(r.starts) }

// psxWireSessionRunner attaches a fresh recorder to the service.
func psxWireSessionRunner(t *testing.T, svc *Service) *psxSessionRecorder {
	t.Helper()
	rec := &psxSessionRecorder{}
	svc.SetSessionRunner(rec)
	return rec
}

// ---------- session / fixture helpers ----------

func psxCreateSession(t *testing.T, svc *Service, userID, projectID string) *models.AgentSession {
	t.Helper()
	sess, err := svc.CreateAgentSession(context.Background(), userID, projectID, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateAgentSession(%s, %s): %v", userID, projectID, err)
	}
	return sess
}

// psxStartOnce creates a session, starts it, stops it again (keeping the
// per-user running quota free for the next phase) and returns the recorded
// SessionRequest. It fails the test when the start itself fails.
func psxStartOnce(t *testing.T, svc *Service, rec *psxSessionRecorder, userID, projectID string) runner.SessionRequest {
	t.Helper()
	sess := psxCreateSession(t, svc, userID, projectID)
	if _, err := svc.StartAgentSession(context.Background(), userID, projectID, sess.ID); err != nil {
		t.Fatalf("StartAgentSession(%s, project %s, session %s): %v", userID, projectID, sess.ID, err)
	}
	if _, err := svc.StopAgentSession(context.Background(), userID, projectID, sess.ID); err != nil {
		t.Fatalf("StopAgentSession(%s): %v", sess.ID, err)
	}
	req := rec.lastRequest(t)
	if req.SessionID != sess.ID {
		t.Errorf("SessionRequest.SessionID = %q, want %q", req.SessionID, sess.ID)
	}
	return req
}

func psxStoreLegacyProviderSecret(t *testing.T, svc *Service, userID, token string) {
	t.Helper()
	if _, err := svc.CreateUserSecret(context.Background(), userID, models.SecretKindProvider, token); err != nil {
		t.Fatalf("CreateUserSecret(%s, provider): %v", userID, err)
	}
}

// psxCorruptBlob is long enough to pass the Decrypt length check but fails
// GCM authentication: any implementation that reads and decrypts it errors
// out instead of silently succeeding.
var psxCorruptBlob = []byte("psx-corrupted-blob-not-a-valid-gcm-ciphertext")

func psxCorruptProviderKeyAtRest(t *testing.T, pool *pgxpool.Pool, providerID string) {
	t.Helper()
	tag, err := pool.Exec(context.Background(),
		`UPDATE model_provider SET api_key_encrypted=$2 WHERE id=$1`, providerID, psxCorruptBlob)
	if err != nil {
		t.Fatalf("corrupt provider key blob: %v", err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("corrupt provider key blob: %d rows affected, want 1", tag.RowsAffected())
	}
}

func psxCorruptOverrideKeyAtRest(t *testing.T, pool *pgxpool.Pool, providerID string) {
	t.Helper()
	tag, err := pool.Exec(context.Background(),
		`UPDATE model_provider_key_override SET api_key_encrypted=$2, cleared=false WHERE provider_id=$1`,
		providerID, psxCorruptBlob)
	if err != nil {
		t.Fatalf("corrupt override key blob: %v", err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("corrupt override key blob: %d rows affected, want 1", tag.RowsAffected())
	}
}

func psxCorruptLegacySecretAtRest(t *testing.T, pool *pgxpool.Pool, userID string) {
	t.Helper()
	tag, err := pool.Exec(context.Background(),
		`UPDATE user_secret SET token_encrypted=$2 WHERE user_id=$1 AND kind=$3`,
		userID, psxCorruptBlob, models.SecretKindProvider)
	if err != nil {
		t.Fatalf("corrupt legacy secret blob: %v", err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("corrupt legacy secret blob: %d rows affected, want 1", tag.RowsAffected())
	}
}

func psxProviderKeyBlobAtRest(t *testing.T, pool *pgxpool.Pool, providerID string) []byte {
	t.Helper()
	var blob []byte
	if err := pool.QueryRow(context.Background(),
		`SELECT api_key_encrypted FROM model_provider WHERE id=$1`, providerID).Scan(&blob); err != nil {
		t.Fatalf("read provider key blob: %v", err)
	}
	return blob
}

func psxBool(v bool) *bool { return &v }

// psxSetCatalog gives a provider a single enabled default model.
func psxSetCatalog(t *testing.T, svc *Service, providerID, modelID string) {
	t.Helper()
	pmSet(t, svc, providerID, pmModel(modelID, true, true))
}

// ---------- targeted default resolution helpers ----------

// psxTargetedDefault resolves the default provider through the targeted lookup
// StartAgentSession uses: the internal seam the wire contract is built on.
func psxTargetedDefault(t *testing.T, svc *Service, c ProviderContext) *models.EffectiveModelProvider {
	t.Helper()
	got, err := svc.findDefaultModelProviderForContext(context.Background(), c)
	if err != nil {
		t.Fatalf("findDefaultModelProviderForContext(%+v): %v", c, err)
	}
	return got
}

// psxEffectiveDefault returns the single entry ListEffectiveModelProviders
// marks IsEffectiveDefault for c.
func psxEffectiveDefault(t *testing.T, svc *Service, c ProviderContext) models.EffectiveModelProvider {
	t.Helper()
	list, err := svc.ListEffectiveModelProviders(context.Background(), c)
	if err != nil {
		t.Fatalf("ListEffectiveModelProviders(%+v): %v", c, err)
	}
	var found models.EffectiveModelProvider
	count := 0
	for _, e := range list {
		if e.IsEffectiveDefault {
			found = e
			count++
		}
	}
	if count != 1 {
		t.Fatalf("ListEffectiveModelProviders(%+v) marked %d entries effective-default, want exactly 1", c, count)
	}
	return found
}

// psxAssertSameEffective pins the targeted-vs-effective parity field by field:
// identity, origin scope, inheritance, default flags, then the winning key
// metadata and encrypted blob.
func psxAssertSameEffective(t *testing.T, want models.EffectiveModelProvider, got *models.EffectiveModelProvider, label string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: targeted resolution returned nil, want %s", label, want.ID)
	}
	if got.ID != want.ID || got.Name != want.Name || got.Slug != want.Slug ||
		got.OriginScope != want.OriginScope || got.Inherited != want.Inherited ||
		got.IsDefault != want.IsDefault || !got.IsEffectiveDefault {
		t.Errorf("%s: targeted=%+v, effective-list default=%+v", label, *got, want)
	}
	if got.APIKeySet != want.APIKeySet || got.KeySource != want.KeySource {
		t.Errorf("%s: key metadata targeted=%t/%q, effective-list=%t/%q",
			label, got.APIKeySet, got.KeySource, want.APIKeySet, want.KeySource)
	}
	if !bytes.Equal(got.APIKeyEncrypted, want.APIKeyEncrypted) {
		t.Errorf("%s: winning encrypted key blobs differ", label)
	}
}

// ---------- OpenCode configuration assertions ----------

type psxOpenCodeModel struct {
	ModelID  string `json:"modelID"`
	Disabled bool   `json:"disabled,omitempty"`
}

type psxOpenCodeProvider struct {
	Package  string                      `json:"package"`
	Env      []string                    `json:"env,omitempty"`
	Settings map[string]string           `json:"settings"`
	Models   map[string]psxOpenCodeModel `json:"models"`
}

type psxOpenCodeConfig struct {
	Providers  map[string]psxOpenCodeProvider `json:"providers"`
	Model      string                         `json:"model,omitempty"`
	SmallModel string                         `json:"small_model,omitempty"`
}

type psxConfigWant struct {
	Slug         string
	BaseURL      string
	DefaultModel string
	WantKey      bool
	Forbidden    []string
}

// psxAssertOpenCodeConfig parses a generated configuration and pins the
// session wiring contract: exactly one pacwai-<slug> provider, the default
// model pointers, the key-placeholder rule, and no forbidden plaintext.
func psxAssertOpenCodeConfig(t *testing.T, configStr string, want psxConfigWant) {
	t.Helper()
	if configStr == "" {
		t.Fatal("OpenCodeConfig is empty, want a generated configuration")
	}
	var cfg psxOpenCodeConfig
	if err := json.Unmarshal([]byte(configStr), &cfg); err != nil {
		t.Fatalf("OpenCodeConfig is not valid JSON: %v\n%s", err, configStr)
	}
	if len(cfg.Providers) != 1 {
		t.Fatalf("config has %d providers, want exactly 1: %s", len(cfg.Providers), configStr)
	}
	providerKey := "pacwai-" + want.Slug
	prov, ok := cfg.Providers[providerKey]
	if !ok {
		t.Fatalf("config missing provider key %q: %s", providerKey, configStr)
	}
	if got := prov.Settings["baseURL"]; got != want.BaseURL {
		t.Errorf("settings.baseURL = %q, want %q", got, want.BaseURL)
	}
	if want.WantKey {
		if got := prov.Settings["apiKey"]; got != "{env:PACWAI_PROVIDER_TOKEN}" {
			t.Errorf("settings.apiKey = %q, want the {env:PACWAI_PROVIDER_TOKEN} placeholder", got)
		}
		if len(prov.Env) != 1 || prov.Env[0] != "PACWAI_PROVIDER_TOKEN" {
			t.Errorf("env = %v, want [PACWAI_PROVIDER_TOKEN]", prov.Env)
		}
	} else {
		if got, has := prov.Settings["apiKey"]; has {
			t.Errorf("settings.apiKey = %q, must be omitted when the effective key is absent", got)
		}
		if len(prov.Env) != 0 {
			t.Errorf("env = %v, must be empty when the effective key is absent", prov.Env)
		}
	}
	entry, ok := prov.Models[want.DefaultModel]
	if !ok {
		t.Errorf("default model %q missing from the config catalog", want.DefaultModel)
	} else {
		if entry.ModelID != want.DefaultModel {
			t.Errorf("model %q: modelID = %q, want %q", want.DefaultModel, entry.ModelID, want.DefaultModel)
		}
		if entry.Disabled {
			t.Errorf("default model %q is disabled in the config", want.DefaultModel)
		}
	}
	if cfg.Model != providerKey+"/"+want.DefaultModel {
		t.Errorf("model = %q, want %q", cfg.Model, providerKey+"/"+want.DefaultModel)
	}
	if cfg.SmallModel != providerKey+"/"+want.DefaultModel {
		t.Errorf("small_model = %q, want %q", cfg.SmallModel, providerKey+"/"+want.DefaultModel)
	}
	for _, forbidden := range want.Forbidden {
		if forbidden != "" && strings.Contains(configStr, forbidden) {
			t.Errorf("OpenCodeConfig contains forbidden plaintext %q", forbidden)
		}
	}
}

// ---------- tests ----------

// TestProviderSessionPGEffectiveKeyResolution walks one session context
// (alice @ prj-one) through the whole effective-key chain: own key, inherited
// key, nearest override winning over workspace/project/user scopes, cleared
// overrides stopping inheritance, and a keyless definition — while a legacy
// user_secret.provider exists and must never be read or injected.
func TestProviderSessionPGEffectiveKeyResolution(t *testing.T) {
	svc, _ := newProviderPGService(t)
	rec := psxWireSessionRunner(t, svc)
	ctx := context.Background()

	const (
		legacyToken = "psx-phase-legacy-key-1e90"
		ownKey      = "psx-phase-own-key-9f3e"
		instKey     = "psx-phase-inst-key-7a21"
		wsKey       = "psx-phase-ws-key-4c88"
		prjKey      = "psx-phase-prj-key-2d55"
		userKey     = "psx-phase-user-key-6b17"
	)
	forbidden := []string{legacyToken, ownKey, instKey, wsKey, prjKey, userKey}

	psxStoreLegacyProviderSecret(t, svc, pgTestUserAlice, legacyToken)

	ownScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
	wsScope := models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}
	prjScope := models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}

	own := pgCreateProvider(t, svc, pgTestUserAlice, ownScope, CreateModelProviderInput{
		Name: "Session Phase Own", Slug: "psx-phase-own", BaseURL: "https://psx-phase-own.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: ownKey, IsDefault: true,
	})
	psxSetCatalog(t, svc, own.ID, "psx-phase-own-model")

	checkPhase := func(label, wantToken string, want psxConfigWant) {
		t.Helper()
		req := psxStartOnce(t, svc, rec, pgTestUserAlice, pgTestPrjOne)
		if req.ProviderToken != wantToken {
			t.Errorf("%s: ProviderToken = %q, want %q", label, req.ProviderToken, wantToken)
		}
		if wantToken != "" && strings.Contains(req.OpenCodeConfig, wantToken) {
			t.Errorf("%s: OpenCodeConfig contains the effective key plaintext", label)
		}
		want.Forbidden = forbidden
		psxAssertOpenCodeConfig(t, req.OpenCodeConfig, want)
	}

	// Phase own: a personal default uses its OWN key.
	checkPhase("own key", ownKey, psxConfigWant{
		Slug: "psx-phase-own", BaseURL: own.BaseURL, DefaultModel: "psx-phase-own-model", WantKey: true,
	})

	// Phase inherited: demote the personal default, elect an instance default;
	// the project context inherits its key.
	if _, err := svc.PatchModelProviderInScope(ctx, own.ID, nil, nil, nil, nil, psxBool(false)); err != nil {
		t.Fatalf("demote personal default: %v", err)
	}
	inst := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Session Phase Inherited", Slug: "psx-phase-inh", BaseURL: "https://psx-phase-inh.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: instKey, IsDefault: true,
	})
	psxSetCatalog(t, svc, inst.ID, "psx-phase-inh-model")
	checkPhase("inherited key", instKey, psxConfigWant{
		Slug: "psx-phase-inh", BaseURL: inst.BaseURL, DefaultModel: "psx-phase-inh-model", WantKey: true,
	})

	// Nearest override wins: workspace, then project, then user scope.
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, wsScope, pgKey(wsKey), false); err != nil {
		t.Fatalf("upsert workspace override: %v", err)
	}
	checkPhase("workspace override", wsKey, psxConfigWant{
		Slug: "psx-phase-inh", BaseURL: inst.BaseURL, DefaultModel: "psx-phase-inh-model", WantKey: true,
	})

	if _, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, prjScope, pgKey(prjKey), false); err != nil {
		t.Fatalf("upsert project override: %v", err)
	}
	checkPhase("project override", prjKey, psxConfigWant{
		Slug: "psx-phase-inh", BaseURL: inst.BaseURL, DefaultModel: "psx-phase-inh-model", WantKey: true,
	})

	if _, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, ownScope, pgKey(userKey), false); err != nil {
		t.Fatalf("upsert user override: %v", err)
	}
	checkPhase("user override (nearest)", userKey, psxConfigWant{
		Slug: "psx-phase-inh", BaseURL: inst.BaseURL, DefaultModel: "psx-phase-inh-model", WantKey: true,
	})

	// A cleared user override stops inheritance: no key at all, and the legacy
	// secret is NOT resurrected even though it is still stored.
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, ownScope, nil, true); err != nil {
		t.Fatalf("clear user override: %v", err)
	}
	checkPhase("user override cleared", "", psxConfigWant{
		Slug: "psx-phase-inh", BaseURL: inst.BaseURL, DefaultModel: "psx-phase-inh-model", WantKey: false,
	})

	// Deleting the user override resumes inheritance one level at a time.
	if err := svc.DeleteModelProviderKeyOverride(ctx, inst.ID, ownScope); err != nil {
		t.Fatalf("delete user override: %v", err)
	}
	checkPhase("delete user override", prjKey, psxConfigWant{
		Slug: "psx-phase-inh", BaseURL: inst.BaseURL, DefaultModel: "psx-phase-inh-model", WantKey: true,
	})

	if _, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, prjScope, nil, true); err != nil {
		t.Fatalf("clear project override: %v", err)
	}
	checkPhase("project override cleared", "", psxConfigWant{
		Slug: "psx-phase-inh", BaseURL: inst.BaseURL, DefaultModel: "psx-phase-inh-model", WantKey: false,
	})

	if err := svc.DeleteModelProviderKeyOverride(ctx, inst.ID, prjScope); err != nil {
		t.Fatalf("delete project override: %v", err)
	}
	checkPhase("delete project override", wsKey, psxConfigWant{
		Slug: "psx-phase-inh", BaseURL: inst.BaseURL, DefaultModel: "psx-phase-inh-model", WantKey: true,
	})

	if err := svc.DeleteModelProviderKeyOverride(ctx, inst.ID, wsScope); err != nil {
		t.Fatalf("delete workspace override: %v", err)
	}
	checkPhase("delete workspace override", instKey, psxConfigWant{
		Slug: "psx-phase-inh", BaseURL: inst.BaseURL, DefaultModel: "psx-phase-inh-model", WantKey: true,
	})

	// A keyless definition is valid: no token, no apiKey entry, no fallback.
	if _, err := svc.PatchModelProviderInScope(ctx, inst.ID, nil, nil, nil, pgKey(""), nil); err != nil {
		t.Fatalf("clear the definition key: %v", err)
	}
	checkPhase("keyless definition", "", psxConfigWant{
		Slug: "psx-phase-inh", BaseURL: inst.BaseURL, DefaultModel: "psx-phase-inh-model", WantKey: false,
	})
}

// TestProviderSessionPGLegacyFallbackWithoutDefault pins the legacy behavior
// that must survive: with NO default provider, the user's stored
// user_secret.provider is injected as before and NO OpenCode configuration is
// generated. A non-default provider does not block the fallback.
func TestProviderSessionPGLegacyFallbackWithoutDefault(t *testing.T) {
	svc, _ := newProviderPGService(t)
	rec := psxWireSessionRunner(t, svc)

	const legacyToken = "psx-legacy-fallback-token-0123456789"

	t.Run("no providers: legacy secret injected, no config", func(t *testing.T) {
		psxStoreLegacyProviderSecret(t, svc, pgTestUserAlice, legacyToken)
		req := psxStartOnce(t, svc, rec, pgTestUserAlice, pgTestPrjOne)
		if req.ProviderToken != legacyToken {
			t.Errorf("ProviderToken = %q, want the legacy secret %q", req.ProviderToken, legacyToken)
		}
		if req.OpenCodeConfig != "" {
			t.Errorf("OpenCodeConfig = %q, want empty without a default provider", req.OpenCodeConfig)
		}
		if req.WorkspaceSlug != "ws-alpha" {
			t.Errorf("WorkspaceSlug = %q, want %q", req.WorkspaceSlug, "ws-alpha")
		}
	})

	t.Run("no providers and no secret: empty token, no config", func(t *testing.T) {
		req := psxStartOnce(t, svc, rec, pgTestUserCarol, pgTestPrjOne)
		if req.ProviderToken != "" {
			t.Errorf("ProviderToken = %q, want empty (carol stored no secret)", req.ProviderToken)
		}
		if req.OpenCodeConfig != "" {
			t.Errorf("OpenCodeConfig = %q, want empty", req.OpenCodeConfig)
		}
	})

	t.Run("a non-default provider does not block the fallback", func(t *testing.T) {
		pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
			Name: "Session Non Default", Slug: "psx-non-default", BaseURL: "https://psx-non-default.example.com/v1",
			ProviderType: models.ProviderTypeOpenAICompatible, APIKey: "psx-non-default-key",
		})
		const bobLegacy = "psx-legacy-bob-fallback-0123456789"
		psxStoreLegacyProviderSecret(t, svc, pgTestUserBob, bobLegacy)
		req := psxStartOnce(t, svc, rec, pgTestUserBob, pgTestPrjOne)
		if req.ProviderToken != bobLegacy {
			t.Errorf("ProviderToken = %q, want the legacy secret %q", req.ProviderToken, bobLegacy)
		}
		if req.OpenCodeConfig != "" {
			t.Errorf("OpenCodeConfig = %q, want empty while no default provider exists", req.OpenCodeConfig)
		}
	})
}

// TestProviderSessionPGDefaultProviderSkipsLegacySecret proves the precedence
// rule: once a default provider is resolved, the legacy user_secret.provider
// is neither READ (an unreadable blob must not fail the start) nor injected
// (a valid sentinel must never surface).
func TestProviderSessionPGDefaultProviderSkipsLegacySecret(t *testing.T) {
	svc, pool := newProviderPGService(t)
	rec := psxWireSessionRunner(t, svc)

	const instKey = "psx-skip-legacy-key-0123456789"
	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Session Skip Legacy", Slug: "psx-skip-legacy", BaseURL: "https://psx-skip-legacy.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: instKey, IsDefault: true,
	})
	psxSetCatalog(t, svc, p.ID, "psx-skip-legacy-model")

	t.Run("an unreadable legacy blob is never decrypted", func(t *testing.T) {
		const aliceLegacy = "psx-legacy-alice-sentinel-0123456789"
		psxStoreLegacyProviderSecret(t, svc, pgTestUserAlice, aliceLegacy)
		psxCorruptLegacySecretAtRest(t, pool, pgTestUserAlice)
		// A correct implementation never reads user_secret.provider here, so
		// the corrupted blob must not fail the start.
		req := psxStartOnce(t, svc, rec, pgTestUserAlice, pgTestPrjOne)
		if req.ProviderToken != instKey {
			t.Errorf("ProviderToken = %q, want the provider key %q", req.ProviderToken, instKey)
		}
		if strings.Contains(req.OpenCodeConfig, aliceLegacy) {
			t.Error("OpenCodeConfig contains the legacy sentinel")
		}
	})

	t.Run("a valid legacy secret is never injected", func(t *testing.T) {
		const bobLegacy = "psx-legacy-bob-sentinel-0123456789"
		psxStoreLegacyProviderSecret(t, svc, pgTestUserBob, bobLegacy)
		req := psxStartOnce(t, svc, rec, pgTestUserBob, pgTestPrjOne)
		if req.ProviderToken != instKey {
			t.Errorf("ProviderToken = %q, want the provider key %q (not the legacy %q)", req.ProviderToken, instKey, bobLegacy)
		}
		if strings.Contains(req.OpenCodeConfig, bobLegacy) {
			t.Error("OpenCodeConfig contains the legacy sentinel")
		}
	})
}

// TestProviderSessionPGDefaultWithoutEnabledModelsFails pins the hard-fail
// rule: a resolved default with an empty (post-migration) or all-disabled
// catalog fails StartAgentSession explicitly, BEFORE the runner, and never
// falls back to the legacy secret.
func TestProviderSessionPGDefaultWithoutEnabledModelsFails(t *testing.T) {
	svc, _ := newProviderPGService(t)
	rec := psxWireSessionRunner(t, svc)
	ctx := context.Background()

	psxStoreLegacyProviderSecret(t, svc, pgTestUserAlice, "psx-legacy-no-fallback-0123456789")
	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Session Empty Catalog", Slug: "psx-empty-catalog", BaseURL: "https://psx-empty-catalog.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: "psx-empty-catalog-key", IsDefault: true,
	})

	startFailsBeforeRunner := func(label, wantError string) {
		t.Helper()
		if rec.startCount() != 0 {
			t.Fatalf("%s: runner already called %d time(s)", label, rec.startCount())
		}
		sess := psxCreateSession(t, svc, pgTestUserAlice, pgTestPrjOne)
		got, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, sess.ID)
		if err == nil {
			t.Fatalf("%s: StartAgentSession succeeded, want an explicit failure", label)
		}
		if !strings.Contains(err.Error(), wantError) {
			t.Errorf("%s: StartAgentSession error = %v, want it to contain %q", label, err, wantError)
		}
		if got != nil {
			t.Errorf("%s: StartAgentSession returned a session with an error: %+v", label, got)
		}
		if rec.startCount() != 0 {
			t.Errorf("%s: session runner was called %d time(s); the catalog failure must happen before the runner and never fall back to the legacy secret",
				label, rec.startCount())
		}
		after, gerr := svc.GetAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, sess.ID)
		if gerr != nil {
			t.Fatalf("%s: reload session: %v", label, gerr)
		}
		if after.Status != models.SessionCreated {
			t.Errorf("%s: session status = %q, want %q after a failed start", label, after.Status, models.SessionCreated)
		}
	}

	// models=[] is exactly the post-migration state of every existing row.
	startFailsBeforeRunner("empty catalog", "no enabled models")

	pmSet(t, svc, p.ID, pmModel("psx-model-off", false, false))
	startFailsBeforeRunner("all models disabled", "no enabled models")
}

// TestProviderSessionPGDecryptFailureFailsBeforeRunner pins the explicit
// failure on unreadable key blobs: a corrupted definition key or a corrupted
// winning override key fails the start before the runner, with no fallback.
// Restoring a valid blob must make the start succeed again, proving the
// failure came from the corrupted blob.
func TestProviderSessionPGDecryptFailureFailsBeforeRunner(t *testing.T) {
	svc, pool := newProviderPGService(t)
	rec := psxWireSessionRunner(t, svc)
	ctx := context.Background()

	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Session Decrypt Failure", Slug: "psx-decrypt-fail", BaseURL: "https://psx-decrypt-fail.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: "psx-decrypt-original-key", IsDefault: true,
	})
	psxSetCatalog(t, svc, p.ID, "psx-decrypt-model")

	startFailsBeforeRunner := func(label, wantError string) {
		t.Helper()
		before := rec.startCount()
		sess := psxCreateSession(t, svc, pgTestUserAlice, pgTestPrjOne)
		got, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, sess.ID)
		if err == nil {
			t.Fatalf("%s: StartAgentSession succeeded, want an explicit decryption failure", label)
		}
		if !strings.Contains(err.Error(), wantError) {
			t.Errorf("%s: StartAgentSession error = %v, want it to contain %q", label, err, wantError)
		}
		if got != nil {
			t.Errorf("%s: StartAgentSession returned a session with an error: %+v", label, got)
		}
		if rec.startCount() != before {
			t.Errorf("%s: session runner was called despite the decryption failure", label)
		}
		after, gerr := svc.GetAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, sess.ID)
		if gerr != nil {
			t.Fatalf("%s: reload session: %v", label, gerr)
		}
		if after.Status != models.SessionCreated {
			t.Errorf("%s: session status = %q, want %q after a failed start", label, after.Status, models.SessionCreated)
		}
	}

	// 1. Corrupted definition blob.
	psxCorruptProviderKeyAtRest(t, pool, p.ID)
	startFailsBeforeRunner("corrupted definition key blob", "decrypt effective model provider credential")

	// 2. Restored key: the start must succeed again with the restored key.
	if _, err := svc.PatchModelProviderInScope(ctx, p.ID, nil, nil, nil, pgKey("psx-decrypt-restored-key"), nil); err != nil {
		t.Fatalf("restore provider key: %v", err)
	}
	req := psxStartOnce(t, svc, rec, pgTestUserAlice, pgTestPrjOne)
	if req.ProviderToken != "psx-decrypt-restored-key" {
		t.Errorf("ProviderToken = %q, want %q after restoring the key", req.ProviderToken, "psx-decrypt-restored-key")
	}

	// 3. Corrupted winning override blob (user scope, nearest for alice).
	userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, p.ID, userScope, pgKey("psx-decrypt-override-key"), false); err != nil {
		t.Fatalf("create key override: %v", err)
	}
	psxCorruptOverrideKeyAtRest(t, pool, p.ID)
	startFailsBeforeRunner("corrupted override key blob", "decrypt effective model provider credential")

	// 4. Restored override: the start succeeds with the override key.
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, p.ID, userScope, pgKey("psx-decrypt-override-key-2"), false); err != nil {
		t.Fatalf("re-create key override: %v", err)
	}
	req = psxStartOnce(t, svc, rec, pgTestUserAlice, pgTestPrjOne)
	if req.ProviderToken != "psx-decrypt-override-key-2" {
		t.Errorf("ProviderToken = %q, want %q", req.ProviderToken, "psx-decrypt-override-key-2")
	}
}

// TestProviderSessionPGOpenCodeConfigNeverContainsSecrets pins the security
// rule: the generated OpenCode configuration never contains the plaintext
// key, the encrypted blob, or the legacy secret. The plaintext travels only
// through the runner's token channel (SessionRequest.ProviderToken).
func TestProviderSessionPGOpenCodeConfigNeverContainsSecrets(t *testing.T) {
	svc, pool := newProviderPGService(t)
	rec := psxWireSessionRunner(t, svc)

	const (
		legacyToken = "psx-config-legacy-sentinel-0123456789"
		plainKey    = "psx-config-plain-key-0123456789"
	)
	psxStoreLegacyProviderSecret(t, svc, pgTestUserAlice, legacyToken)
	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, CreateModelProviderInput{
		Name: "Session Config Secrets", Slug: "psx-config", BaseURL: "https://psx-config.example.com/v1",
		ProviderType: models.ProviderTypeAnthropic, APIKey: plainKey, IsDefault: true,
	})
	psxSetCatalog(t, svc, p.ID, "psx-config-model")

	req := psxStartOnce(t, svc, rec, pgTestUserAlice, pgTestPrjOne)
	if req.ProviderToken != plainKey {
		t.Errorf("ProviderToken = %q, want the effective key %q", req.ProviderToken, plainKey)
	}
	psxAssertOpenCodeConfig(t, req.OpenCodeConfig, psxConfigWant{
		Slug: "psx-config", BaseURL: p.BaseURL, DefaultModel: "psx-config-model", WantKey: true,
		Forbidden: []string{plainKey, legacyToken},
	})
	blob := psxProviderKeyBlobAtRest(t, pool, p.ID)
	if len(blob) == 0 {
		t.Fatal("fixture lost the encrypted key blob")
	}
	if strings.Contains(req.OpenCodeConfig, string(blob)) {
		t.Error("OpenCodeConfig contains the encrypted key blob")
	}
}

// TestProviderSessionPGTargetedDefaultParity is the parity test required by
// the plan: the targeted default selection used by StartAgentSession must
// elect exactly the provider that ListEffectiveModelProviders marks
// IsEffectiveDefault, across mixed scopes (defaults at instance, workspace,
// project and user; four session contexts) and through stepwise demotions,
// ending in the no-default legacy fallback.
func TestProviderSessionPGTargetedDefaultParity(t *testing.T) {
	svc, _ := newProviderPGService(t)
	rec := psxWireSessionRunner(t, svc)
	ctx := context.Background()

	const (
		instKey     = "psx-parity-inst-key-0123456789"
		wsKey       = "psx-parity-ws-key-0123456789"
		prjKey      = "psx-parity-prj-key-0123456789"
		aliceKey    = "psx-parity-alice-key-0123456789"
		bobKey      = "psx-parity-bob-key-0123456789"
		aliceLegacy = "psx-parity-alice-legacy-0123456789"
		bobLegacy   = "psx-parity-bob-legacy-0123456789"
	)
	psxStoreLegacyProviderSecret(t, svc, pgTestUserAlice, aliceLegacy)
	psxStoreLegacyProviderSecret(t, svc, pgTestUserBob, bobLegacy)

	newParityProvider := func(name, slug, baseURL, key, modelID string, scope models.ProviderScope) *models.ModelProvider {
		t.Helper()
		p := pgCreateProvider(t, svc, pgTestUserAlice, scope, CreateModelProviderInput{
			Name: name, Slug: slug, BaseURL: baseURL,
			ProviderType: models.ProviderTypeOpenAICompatible, APIKey: key, IsDefault: true,
		})
		psxSetCatalog(t, svc, p.ID, modelID)
		return p
	}
	inst := newParityProvider("Parity Instance", "psx-parity-inst", "https://psx-parity-inst.example.com/v1", instKey, "psx-parity-inst-model", models.ProviderScope{})
	ws := newParityProvider("Parity Workspace", "psx-parity-ws", "https://psx-parity-ws.example.com/v1", wsKey, "psx-parity-ws-model", models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)})
	prj := newParityProvider("Parity Project", "psx-parity-prj", "https://psx-parity-prj.example.com/v1", prjKey, "psx-parity-prj-model", models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)})
	usrAlice := newParityProvider("Parity Alice", "psx-parity-alice", "https://psx-parity-alice.example.com/v1", aliceKey, "psx-parity-alice-model", models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)})
	usrBob := pgCreateProvider(t, svc, pgTestUserBob, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserBob)}, CreateModelProviderInput{
		Name: "Parity Bob", Slug: "psx-parity-bob", BaseURL: "https://psx-parity-bob.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: bobKey, IsDefault: true,
	})
	psxSetCatalog(t, svc, usrBob.ID, "psx-parity-bob-model")

	keys := map[string]string{inst.ID: instKey, ws.ID: wsKey, prj.ID: prjKey, usrAlice.ID: aliceKey, usrBob.ID: bobKey}

	// assertParity derives the expected default from
	// ListEffectiveModelProviders (IsEffectiveDefault) and compares it with
	// what StartAgentSession injects for the matching session context.
	assertParity := func(label, userID, projectID, workspaceID, legacyToken string) {
		t.Helper()
		pc := ProviderContext{UserID: userID, WorkspaceID: workspaceID, ProjectID: projectID}
		list, err := svc.ListEffectiveModelProviders(ctx, pc)
		if err != nil {
			t.Fatalf("%s: ListEffectiveModelProviders: %v", label, err)
		}
		defaults := 0
		var want *models.EffectiveModelProvider
		for i := range list {
			if list[i].IsEffectiveDefault {
				defaults++
				want = &list[i]
			}
		}
		if defaults > 1 {
			t.Fatalf("%s: effective list elects %d defaults, want at most 1", label, defaults)
		}
		req := psxStartOnce(t, svc, rec, userID, projectID)
		if want == nil {
			if req.OpenCodeConfig != "" {
				t.Errorf("%s: no effective default but OpenCodeConfig was generated: %q", label, req.OpenCodeConfig)
			}
			if req.ProviderToken != legacyToken {
				t.Errorf("%s: ProviderToken = %q, want the legacy secret %q", label, req.ProviderToken, legacyToken)
			}
			return
		}
		forbidden := []string{legacyToken}
		if k := keys[want.ID]; k != "" {
			forbidden = append(forbidden, k)
		}
		psxAssertOpenCodeConfig(t, req.OpenCodeConfig, psxConfigWant{
			Slug: want.Slug, BaseURL: want.BaseURL, DefaultModel: want.DefaultModel(), WantKey: keys[want.ID] != "",
			Forbidden: forbidden,
		})
		if got := keys[want.ID]; req.ProviderToken != got {
			t.Errorf("%s: ProviderToken = %q, want the effective key %q of default %q", label, req.ProviderToken, got, want.Slug)
		}
	}

	demote := func(p *models.ModelProvider) {
		t.Helper()
		if _, err := svc.PatchModelProviderInScope(ctx, p.ID, nil, nil, nil, nil, psxBool(false)); err != nil {
			t.Fatalf("demote default %q: %v", p.Slug, err)
		}
	}

	// Defaults at all four scopes: the nearest wins per context.
	assertParity("user default beats all for alice in prj-one", pgTestUserAlice, pgTestPrjOne, pgTestWsAlpha, aliceLegacy)
	assertParity("bob elects his own personal default", pgTestUserBob, pgTestPrjOne, pgTestWsAlpha, bobLegacy)

	// Demote the personal default: the project default takes over for prj-one.
	demote(usrAlice)
	assertParity("project default after personal demotion", pgTestUserAlice, pgTestPrjOne, pgTestWsAlpha, aliceLegacy)

	// A sibling project does NOT see the prj-one definition: the workspace
	// default wins there instead.
	assertParity("sibling project falls through to the workspace default", pgTestUserAlice, pgTestPrjTwo, pgTestWsAlpha, aliceLegacy)

	// Demote the project default: the workspace default wins in prj-one.
	demote(prj)
	assertParity("workspace default after project demotion", pgTestUserAlice, pgTestPrjOne, pgTestWsAlpha, aliceLegacy)

	// Cross-workspace: alice in ws-beta sees only the instance default
	// (ws-alpha definitions stay out), even before the workspace demotion.
	assertParity("cross-workspace context elects the instance default", pgTestUserAlice, pgTestPrjBeta, pgTestWsBeta, aliceLegacy)

	// Demote the workspace default: the instance default wins.
	demote(ws)
	assertParity("instance default after workspace demotion", pgTestUserAlice, pgTestPrjOne, pgTestWsAlpha, aliceLegacy)

	// Demote the last default: no default anywhere for alice -> legacy
	// fallback parity (no config, legacy token).
	demote(inst)
	assertParity("no default left: legacy fallback parity", pgTestUserAlice, pgTestPrjOne, pgTestWsAlpha, aliceLegacy)

	// Bob is unaffected by alice's demotions.
	assertParity("bob keeps his default after alice's demotions", pgTestUserBob, pgTestPrjOne, pgTestWsAlpha, bobLegacy)
}

// TestProviderSessionPGTargetedDefaultParityWithEffectiveList pins the shared
// visibility and nearest-default contract across all four scopes. The targeted
// query must agree with the public effective list, including user isolation.
func TestProviderSessionPGTargetedDefaultParityWithEffectiveList(t *testing.T) {
	svc, _ := newProviderPGService(t)
	instance := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Parity Instance", Slug: "parity-instance", BaseURL: "https://instance.example.com/v1",
		APIKey: "instance-key", IsDefault: true,
	})
	workspace := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, CreateModelProviderInput{
		Name: "Parity Workspace", Slug: "parity-workspace", BaseURL: "https://workspace.example.com/v1",
		APIKey: "workspace-key", IsDefault: true,
	})
	project := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, CreateModelProviderInput{
		Name: "Parity Project", Slug: "parity-project", BaseURL: "https://project.example.com/v1",
		APIKey: "project-key", IsDefault: true,
	})
	user := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, CreateModelProviderInput{
		Name: "Parity User", Slug: "parity-user", BaseURL: "https://user.example.com/v1",
		APIKey: "user-key", IsDefault: true,
	})

	for _, tt := range []struct {
		name    string
		context ProviderContext
		want    *models.ModelProvider
	}{
		{"user context sees user over instance", ProviderContext{UserID: pgTestUserAlice}, user},
		{"another user's user context falls back to instance", ProviderContext{UserID: pgTestUserBob}, instance},
		{"another user cannot see Alice's user default in a project", ProviderContext{UserID: pgTestUserBob, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}, project},
		{"workspace context sees workspace over instance", ProviderContext{UserID: pgTestUserBob, WorkspaceID: pgTestWsAlpha}, workspace},
		{"project context sees project over workspace and instance", ProviderContext{UserID: pgTestUserBob, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}, project},
		{"full context sees user over project", ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}, user},
		{"user default remains visible in another project of the same workspace", ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjTwo}, user},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := psxEffectiveDefault(t, svc, tt.context)
			if want.ID != tt.want.ID {
				t.Fatalf("effective-list default = %s (%s), want %s", want.ID, want.Name, tt.want.ID)
			}
			got := psxTargetedDefault(t, svc, tt.context)
			psxAssertSameEffective(t, want, got, tt.name)
		})
	}
}

// TestProviderSessionPGTargetedDefaultSelectsOwnKey covers a same-scope
// definition: its key is reported as own rather than inherited.
func TestProviderSessionPGTargetedDefaultSelectsOwnKey(t *testing.T) {
	svc, _ := newProviderPGService(t)
	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, CreateModelProviderInput{
		Name: "Own Key User", Slug: "own-key-user", BaseURL: "https://own.example.com/v1",
		APIKey: "user-own-key", IsDefault: true,
	})
	c := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}
	got := psxTargetedDefault(t, svc, c)
	if got == nil || got.ID != p.ID {
		t.Fatalf("targeted default = %+v, want %s", got, p.ID)
	}
	if !got.APIKeySet || got.KeySource != "own" {
		t.Errorf("own key metadata = %t/%q, want true/own", got.APIKeySet, got.KeySource)
	}
	if !bytes.Equal(got.APIKeyEncrypted, p.APIKeyEncrypted) {
		t.Error("own effective key blob is not the definition's stored blob")
	}
}

// TestProviderSessionPGTargetedDefaultSelectsWinningOverride walks one default
// through inherited, project, user and cleared override selection. Each targeted
// result is compared with the public effective view and decrypted when expected.
func TestProviderSessionPGTargetedDefaultSelectsWinningOverride(t *testing.T) {
	svc, _ := newProviderPGService(t)
	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Override Chain", Slug: "override-chain", BaseURL: "https://override.example.com/v1",
		APIKey: "instance-own-key", IsDefault: true,
	})
	c := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}
	userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}

	assertStage := func(label, wantSource string, wantSet bool, wantKey string) {
		t.Helper()
		want := psxEffectiveDefault(t, svc, c)
		got := psxTargetedDefault(t, svc, c)
		psxAssertSameEffective(t, want, got, label)
		if got.APIKeySet != wantSet || got.KeySource != wantSource {
			t.Fatalf("%s: targeted key metadata = %t/%q, want %t/%q", label, got.APIKeySet, got.KeySource, wantSet, wantSource)
		}
		if wantKey == "" {
			if len(got.APIKeyEncrypted) != 0 {
				t.Errorf("%s: cleared/keyless result retained encrypted bytes", label)
			}
			return
		}
		plain, err := crypto.Decrypt(svc.encKey, got.APIKeyEncrypted)
		if err != nil {
			t.Fatalf("%s: decrypt winning key: %v", label, err)
		}
		if plain != wantKey {
			t.Errorf("%s: winning key = %q, want %q", label, plain, wantKey)
		}
	}

	assertStage("instance definition without overrides", "inherited", true, "instance-own-key")

	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID,
		models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, pgKey("workspace-override-key"), false); err != nil {
		t.Fatalf("upsert workspace override: %v", err)
	}
	assertStage("workspace override beats inherited own key", "override", true, "workspace-override-key")

	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID,
		models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, nil, true); err != nil {
		t.Fatalf("upsert project cleared override: %v", err)
	}
	assertStage("project cleared override beats workspace key", "none", false, "")

	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID, userScope, pgKey("user-override-key"), false); err != nil {
		t.Fatalf("upsert user override: %v", err)
	}
	assertStage("user override beats project cleared override", "override", true, "user-override-key")

	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID, userScope, nil, true); err != nil {
		t.Fatalf("re-upsert user override as cleared: %v", err)
	}
	assertStage("cleared user override remains effective", "none", false, "")
}
