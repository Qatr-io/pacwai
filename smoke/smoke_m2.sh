#!/bin/bash
# pacwai M2 slice smoke tests — one section per delivered slice, run against
# a running instance. Started at S1 (model providers); S2+ append sections.
#
# Usage: ./smoke/smoke_m2.sh [base-url]   (default: http://127.0.0.1:8080)
#
# The target instance must run with PACWAI_OPEN_REGISTER=true and a FRESH
# database (the first registered user becomes the instance admin).
# The S3 (scheduler), S4 (engine) and S5c (write-only PATs) sections
# additionally need:
#   - PACWAI_SCHEDULER_INTERVAL=1s on the server (polls wait up to 12s),
#   - PACWAI_SMOKE_DB=<dbname> for the SQL that forces due times and
#     inspects run/approval state (defaults to "pacwai"; SQL runs via
#     docker exec pacwai-smoke-db). S5c uses it to stage an existing PAT
#     row (the API can no longer mint one).
# The S5 Q section (internal report endpoints) needs the server started
# with a KNOWN PACWAI_SECRET_KEY (the smoke forges HS256 GSA tokens with
# it) — export the same value in the environment before running.
set -u
B="${1:-http://127.0.0.1:8080}/api/v1"
J='Content-Type: application/json'
A=/tmp/smoke_m2_a; BO=/tmp/smoke_m2_b; CA=/tmp/smoke_m2_ca
rm -f "$A" "$BO" "$CA"
pass=0; fail=0
ck() { # ck <expected> <actual> <label>
  if [ "$1" = "$2" ]; then pass=$((pass+1)); echo "ok  - $3"
  else fail=$((fail+1)); echo "FAIL - $3 (want $1, got $2)"; fi
}
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

# ================================================================ S1: providers

echo "== S1: model providers =="

# --- bootstrap ---
curl -s -c "$A" -H "$J" -d '{"email":"ada@example.com","password":"password123","display_name":"Ada"}' $B/auth/register | grep -q '"org_role":"admin"' && ck y y "ada = instance admin" || ck y n "ada register"

# --- instance provider create (write-only key; response is metadata only) ---
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Main Gateway","slug":"main-gw","base_url":"https://gw.example.com/v1","api_key":"sk-instance-1","is_default":true}' $B/instance/model-providers)
echo "$R" | grep -q '"api_key_set":true' && ! echo "$R" | grep -q 'sk-instance-1' && ck y y "create instance provider: key stored without plaintext" || ck y n "create: $R"
echo "$R" | grep -q '"api_key_set":true' && ck y y "create: api_key_set true" || ck y n "api_key_set missing"
echo "$R" | grep -q 'encrypted' && ck n n "encrypted blob leaked" || ck y y "no encrypted blob leaked"
PID1=$(echo "$R" | grep -o '"id":"mp_[^"]*"' | head -1 | cut -d'"' -f4)

# --- list: never the key ---
R=$(curl -s -b "$A" $B/instance/model-providers)
echo "$R" | grep -q 'sk-instance-1' && ck n n "list leaks key" || ck y y "list never contains key"

# --- second default demotes first (same scope) ---
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Backup","slug":"backup-gw","base_url":"https://gw2.example.com","api_key":"sk-2","is_default":true}' $B/instance/model-providers)
PID_BACKUP=$(echo "$R" | grep -o '"id":"mp_[^"]*"' | head -1 | cut -d'"' -f4)
R=$(curl -s -b "$A" $B/instance/model-providers)
N=$(echo "$R" | grep -o '"is_default":true' | wc -l)
ck 1 "$N" "one default per scope after promoting second"
ROW=$(echo "$R" | grep -o '"slug":"backup-gw"[^}]*}')
echo "$ROW" | grep -q '"is_default":true' && ck y y "second provider is default" || ck y n "second not default"
ROW=$(echo "$R" | grep -o '"slug":"main-gw"[^}]*}')
echo "$ROW" | grep -q '"is_default":false' && ck y y "first provider demoted" || ck y n "first not demoted"

# Session lifecycle starts use the nearest instance default after the scoped
# defaults are removed below. Give that provider an enabled model up front.
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"models":[{"id":"claude-sonnet-4-5","enabled":true,"is_default":true}]}' "$B/model-providers/$PID_BACKUP/models")" "seed nearest default provider model catalog"

# --- get: api_key_set only ---
R=$(curl -s -b "$A" $B/model-providers/$PID1)
echo "$R" | grep -q '"api_key_set":true' && ck y y "get: api_key_set" || ck y n "get missing api_key_set"
echo "$R" | grep -q 'sk-instance-1' && ck n n "get leaks key" || ck y y "get never returns key"

# --- validation ---
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"X","slug":"bad-url","base_url":"ftp://x","api_key":"k"}' $B/instance/model-providers)" "non-http base_url rejected"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"X","slug":"BAD SLUG","base_url":"https://x.example.com","api_key":"k"}' $B/instance/model-providers)" "invalid slug rejected"
ck 409 "$(code -b "$A" -H "$J" -d '{"name":"X","slug":"main-gw","base_url":"https://x.example.com","api_key":"k"}' $B/instance/model-providers)" "duplicate slug 409"
ck 201 "$(code -b "$A" -H "$J" -d '{"name":"X","slug":"no-key","base_url":"https://x.example.com","api_key":""}' $B/instance/model-providers)" "keyless provider creation accepted"
R=$(curl -s -b "$A" $B/instance/model-providers)
echo "$R" | grep -q '"slug":"no-key"' && echo "$R" | grep -q '"api_key_set":false' && ck y y "keyless provider has no key metadata" || ck y n "keyless provider: $R"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"X","slug":"cred-url","base_url":"https://user:pass@gw.example.com","api_key":"k"}' $B/instance/model-providers)" "base_url with credentials rejected"

# --- rotation stores a new key without returning it ---
R=$(curl -s -b "$A" -H "$J" -d '{"api_key":"sk-rotated-9"}' -X PATCH $B/model-providers/$PID1)
echo "$R" | grep -q '"api_key_set":true' && ! echo "$R" | grep -q 'sk-rotated-9' && ck y y "rotation stores key without plaintext" || ck y n "rotation: $R"

# --- workspaces + ws-scope provider + isolation ---
curl -s -b "$A" -H "$J" -d '{"slug":"acme","name":"Acme"}' $B/instance/workspaces >/dev/null
curl -s -b "$A" -H "$J" -d '{"slug":"other","name":"Other"}' $B/instance/workspaces >/dev/null
R=$(curl -s -b "$A" -H "$J" -d '{"name":"WS Gateway","slug":"ws-gw","base_url":"https://wsgw.example.com","api_key":"sk-ws-1","is_default":true}' $B/workspaces/acme/model-providers)
echo "$R" | grep -q '"api_key_set":true' && ck y y "ws provider create" || ck y n "ws create: $R"
PWID=$(echo "$R" | grep -o '"id":"mp_[^"]*"' | head -1 | cut -d'"' -f4)

# isolation as a NON-INSTANCE-ADMIN member of another workspace (instance
# admins legitimately see every workspace — same as policy definitions)
curl -s -c "$CA" -H "$J" -d '{"email":"carol@example.com","password":"password123","display_name":"Carol"}' $B/auth/register >/dev/null
curl -s -b "$A" -H "$J" -d '{"email":"carol@example.com","role":"member"}' $B/workspaces/other/members >/dev/null
ck 404 "$(code -b "$CA" $B/model-providers/$PWID)" "cross-ws get 404 (other-ws member)"

# non-admin member: 403
curl -s -c "$BO" -H "$J" -d '{"email":"bob@example.com","password":"password123","display_name":"Bob"}' $B/auth/register >/dev/null
curl -s -b "$A" -H "$J" -d '{"email":"bob@example.com","role":"member"}' $B/workspaces/acme/members >/dev/null
ck 403 "$(code -b "$BO" $B/workspaces/acme/model-providers)" "non-admin ws list 403"
ck 403 "$(code -b "$BO" -H "$J" -d '{"name":"X","slug":"x","base_url":"https://x.example.com","api_key":"k"}' $B/workspaces/acme/model-providers)" "non-admin ws create 403"
ck 403 "$(code -b "$BO" $B/instance/model-providers)" "non-admin instance list 403"

# --- patch name/base_url (admin) ---
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Renamed GW","base_url":"https://new.example.com"}' -X PATCH $B/model-providers/$PWID)
echo "$R" | grep -q '"name":"Renamed GW"' && echo "$R" | grep -q 'new.example.com' && ck y y "patch name+base_url" || ck y n "patch: $R"

# --- delete ---
ck 200 "$(code -b "$A" -X DELETE $B/model-providers/$PWID)" "delete provider"
ck 404 "$(code -b "$A" $B/model-providers/$PWID)" "get after delete 404"

# --- instance providers intact ---
R=$(curl -s -b "$A" $B/instance/model-providers)
echo "$R" | grep -q 'backup-gw' && ck y y "instance providers intact" || ck y n "instance list broken"

echo "----"
echo "PASS=$pass FAIL=$fail"

# ================================================================ S2: repos

echo "== S2: repos =="

# --- create (write-only: the response is repo metadata, never the token) ---
R=$(curl -s -b "$A" -H "$J" -d '{"provider":"gitea","base_url":"https://git.example.com","owner":"acme","name":"api","token":"tok-secret-1"}' $B/workspaces/acme/repos)
echo "$R" | grep -q '"token"' && ck n n "create repo returns a token key" || ck y y "create repo: no token key in the response"
echo "$R" | grep -q 'tok-secret-1' && ck n n "create repo echoes the submitted token" || ck y y "create repo: submitted token never echoed"
echo "$R" | grep -q '"token_set":true' && ck y y "create repo: token_set true" || ck y n "repo token_set missing"
echo "$R" | grep -q 'encrypted' && ck n n "repo blob leaked" || ck y y "no encrypted blob leaked"
RID=$(echo "$R" | grep -o '"id":"rpo_[^"]*"' | head -1 | cut -d'"' -f4)

# --- list/get never the token ---
R=$(curl -s -b "$A" $B/workspaces/acme/repos)
echo "$R" | grep -q 'tok-secret-1' && ck n n "repo list leaks token" || ck y y "repo list never contains token"
R=$(curl -s -b "$A" $B/repos/$RID)
echo "$R" | grep -q 'tok-secret-1' && ck n n "repo get leaks token" || ck y y "repo get never returns token"

# --- uniqueness per (workspace, provider, owner, name) ---
ck 409 "$(code -b "$A" -H "$J" -d '{"provider":"gitea","base_url":"https://git.example.com","owner":"acme","name":"api","token":"t2"}' $B/workspaces/acme/repos)" "duplicate repo 409"
# same repo registered in another workspace is fine (unique per workspace)
ck 201 "$(code -b "$A" -H "$J" -d '{"provider":"gitea","base_url":"https://git.example.com","owner":"acme","name":"api","token":"t3"}' $B/workspaces/other/repos)" "same repo in other ws 201"

# --- validation ---
ck 422 "$(code -b "$A" -H "$J" -d '{"provider":"svn","base_url":"https://git.example.com","owner":"o","name":"n","token":"t"}' $B/workspaces/acme/repos)" "bad provider rejected"
ck 422 "$(code -b "$A" -H "$J" -d '{"provider":"gitea","base_url":"ftp://git.example.com","owner":"o","name":"n","token":"t"}' $B/workspaces/acme/repos)" "non-http base_url rejected"
ck 422 "$(code -b "$A" -H "$J" -d '{"provider":"gitea","base_url":"https://user:pass@git.example.com","owner":"o","name":"n","token":"t"}' $B/workspaces/acme/repos)" "base_url with credentials rejected"
ck 422 "$(code -b "$A" -H "$J" -d '{"provider":"gitea","base_url":"https://git.example.com","owner":"","name":"n","token":"t"}' $B/workspaces/acme/repos)" "empty owner rejected"
ck 422 "$(code -b "$A" -H "$J" -d '{"provider":"gitea","base_url":"https://git.example.com","owner":"o","name":"n","token":""}' $B/workspaces/acme/repos)" "empty token rejected"

# --- authorization ---
ck 403 "$(code -b "$BO" $B/workspaces/acme/repos)" "non-admin repo list 403"
ck 403 "$(code -b "$BO" -H "$J" -d '{"provider":"gitea","base_url":"https://git.example.com","owner":"o","name":"n","token":"t"}' $B/workspaces/acme/repos)" "non-admin repo create 403"
ck 404 "$(code -b "$CA" $B/repos/$RID)" "cross-ws repo get 404 (other-ws member)"

# anchored-route authz: the workspace registry is admin-only, including GET
ck 403 "$(code -b "$BO" $B/repos/$RID)" "same-ws member repo get 403 (registry admin-only)"
ck 403 "$(code -b "$BO" -H "$J" -d '{"base_url":"https://evil.example.com"}' -X PATCH $B/repos/$RID)" "non-admin repo patch 403"
ck 403 "$(code -b "$BO" -X DELETE $B/repos/$RID)" "non-admin repo delete 403"

# patch validation
ck 422 "$(code -b "$A" -H "$J" -d '{"token":""}' -X PATCH $B/repos/$RID)" "empty rotation token rejected"
ck 422 "$(code -b "$A" -H "$J" -d '{"base_url":"https://user:pass@git.example.com"}' -X PATCH $B/repos/$RID)" "patch base_url with credentials rejected"

# case-insensitive uniqueness (Gitea/GitHub treat owner/repo case-insensitively)
ck 409 "$(code -b "$A" -H "$J" -d '{"provider":"gitea","base_url":"https://git.example.com","owner":"ACME","name":"API","token":"t4"}' $B/workspaces/acme/repos)" "case-insensitive duplicate repo 409"

# --- patch: base_url + token rotation ---
R=$(curl -s -b "$A" -H "$J" -d '{"base_url":"https://git2.example.com"}' -X PATCH $B/repos/$RID)
echo "$R" | grep -q 'git2.example.com' && ck y y "patch repo base_url" || ck y n "patch base_url: $R"
R=$(curl -s -b "$A" -H "$J" -d '{"token":"tok-rotated-2"}' -X PATCH $B/repos/$RID)
echo "$R" | grep -q '"token"' && ck n n "rotation returns a token key" || ck y y "rotation: no token key in the response"
echo "$R" | grep -q 'tok-rotated-2' && ck n n "rotation echoes the submitted token" || ck y y "rotation: submitted token never echoed"
echo "$R" | grep -q '"token_set":true' && ck y y "rotation: token_set true" || ck y n "rotation token_set missing: $R"

# --- project link via M1 fields ---
curl -s -b "$A" -H "$J" -d '{"slug":"acme-team","name":"Acme team"}' $B/workspaces/acme/teams >/dev/null
TEAMID=$(curl -s -b "$A" $B/workspaces/acme/teams | grep -o '"id":"team_[^"]*"' | head -1 | cut -d'"' -f4)
curl -s -b "$A" -H "$J" -d "{\"team_id\":\"$TEAMID\",\"name\":\"Api\",\"slug\":\"api\"}" $B/workspaces/acme/projects >/dev/null
PRJID=$(curl -s -b "$A" $B/workspaces/acme/projects | grep -o '"id":"prj_[^"]*"' | head -1 | cut -d'"' -f4)
R=$(curl -s -b "$A" -H "$J" -d '{"repo_url":"https://git.example.com/acme/api","repo_provider":"gitea"}' -X PATCH $B/projects/$PRJID)
echo "$R" | grep -q 'git.example.com/acme/api' && ck y y "project linked to repo" || ck y n "project link: $R"

# --- delete ---
ck 200 "$(code -b "$A" -X DELETE $B/repos/$RID)" "delete repo"
ck 404 "$(code -b "$A" $B/repos/$RID)" "get repo after delete 404"

echo "----"
echo "PASS=$pass FAIL=$fail"

# ================================================================ S1b: hierarchical providers

echo "== S1b: hierarchical providers, inheritance and overrides =="

# The public catalog is keyless and contains every planned provider family.
R=$(curl -s -b "$A" $B/model-provider-presets)
N=$(echo "$R" | grep -o '"id":"[^"]*"' | wc -l)
ck 7 "$N" "public provider preset catalog"

# Keyless definitions can be created at project, workspace and user scopes.
R=$(curl -s -b "$A" -H "$J" -d '{"preset":"openai","name":"Project keyless","slug":"project-keyless","is_default":true}' $B/projects/$PRJID/model-providers)
echo "$R" | grep -q '"api_key_set":false' && echo "$R" | grep -q '"project_id":"'$PRJID'"' && ck y y "project keyless preset create" || ck y n "project keyless create: $R"
PRJPROVID=$(echo "$R" | grep -o '"id":"mp_[^"]*"' | head -1 | cut -d'"' -f4)
R=$(curl -s -b "$A" -H "$J" -d '{"preset":"mistral","slug":"workspace-keyless"}' $B/workspaces/acme/model-providers)
echo "$R" | grep -q '"api_key_set":false' && ck y y "workspace keyless preset create" || ck y n "workspace keyless create: $R"
WSHID=$(echo "$R" | grep -o '"id":"mp_[^"]*"' | head -1 | cut -d'"' -f4)
R=$(curl -s -b "$BO" -H "$J" -d '{"preset":"groq","slug":"bob-keyless"}' $B/me/model-providers)
echo "$R" | grep -q '"api_key_set":false' && ck y y "user keyless preset create" || ck y n "user keyless create: $R"
UPID=$(echo "$R" | grep -o '"id":"mp_[^"]*"' | head -1 | cut -d'"' -f4)
R=$(curl -s -b "$BO" -H "$J" -d '{"preset":"custom","name":"Bob custom","slug":"bob-custom","base_url":"https://custom.example.com/v1"}' $B/me/model-providers)
echo "$R" | grep -q '"base_url":"https://custom.example.com/v1"' && echo "$R" | grep -q '"api_key_set":false' && ck y y "custom URL and keyless create" || ck y n "custom create: $R"
CPID=$(echo "$R" | grep -o '"id":"mp_[^"]*"' | head -1 | cut -d'"' -f4)

# Bob is a project developer: he can read the effective view and set his own
# override, but cannot administer project/workspace definitions or overrides.
curl -s -b "$A" -H "$J" -d '{"email":"bob@example.com","role":"developer"}' $B/projects/$PRJID/members >/dev/null
R=$(curl -s -b "$BO" $B/projects/$PRJID/model-providers/effective)
echo "$R" | grep -q '"origin_scope":"project"' && echo "$R" | grep -q '"origin_scope":"workspace"' && echo "$R" | grep -q '"origin_scope":"instance"' && ck y y "project effective view includes all inherited scopes" || ck y n "project effective view: $R"
echo "$R" | grep -q 'sk-' && ck n n "effective view leaks a key" || ck y y "effective view contains metadata only"
ROW=$(echo "$R" | grep -o '"id":"'$PRJPROVID'"[^}]*}')
echo "$ROW" | grep -q '"is_effective_default":true' && ck y y "nearest project default is effective" || ck y n "project default election: $ROW"
ck 404 "$(code -b "$CA" $B/projects/$PRJID/model-providers/effective)" "cross-tenant project effective view 404"
ck 404 "$(code -b "$CA" $B/workspaces/acme/model-providers/effective)" "cross-tenant workspace effective view 404"
ck 404 "$(code -b "$BO" $B/model-providers/$PID1)" "direct instance definition remains admin-only"

# A workspace override is used until a nearer project override is installed.
R=$(curl -s -b "$A" -H "$J" -d '{"api_key":"sk-workspace-override"}' -X PUT $B/workspaces/acme/model-providers/$PID1/key-override)
echo "$R" | grep -q '"api_key_set":true' && ck y y "workspace key override stored" || ck y n "workspace override: $R"
R=$(curl -s -b "$A" $B/projects/$PRJID/model-providers/effective)
ROW=$(echo "$R" | grep -o '"id":"'$PID1'"[^}]*}')
echo "$ROW" | grep -q '"key_source":"override"' && ck y y "workspace override is effective" || ck y n "workspace override resolution: $ROW"
ck 409 "$(code -b "$A" -H "$J" -d '{"base_url":"https://attacker.example.com/v1"}' -X PATCH $B/model-providers/$PID1)" "base URL change blocked while overrides exist"

# cleared stops inheritance at the project scope, even over a workspace key.
R=$(curl -s -b "$A" -H "$J" -d '{"cleared":true}' -X PUT $B/projects/$PRJID/model-providers/$PID1/key-override)
echo "$R" | grep -q '"cleared":true' && echo "$R" | grep -q '"api_key_set":false' && ck y y "project cleared override stored" || ck y n "project cleared override: $R"
R=$(curl -s -b "$A" $B/projects/$PRJID/model-providers/effective)
ROW=$(echo "$R" | grep -o '"id":"'$PID1'"[^}]*}')
echo "$ROW" | grep -q '"api_key_set":false' && echo "$ROW" | grep -q '"key_source":"none"' && ck y y "cleared stops inheritance" || ck y n "cleared resolution: $ROW"

# A personal override is nearer than the project cleared override for Bob.
R=$(curl -s -b "$BO" -H "$J" -d '{"api_key":"sk-bob-project"}' -X PUT "$B/me/model-providers/$PID1/key-override?project_id=$PRJID")
echo "$R" | grep -q '"api_key_set":true' && ! echo "$R" | grep -q 'sk-bob-project' && ck y y "personal project-context override stored without plaintext" || ck y n "personal override: $R"
R=$(curl -s -b "$BO" $B/projects/$PRJID/model-providers/effective)
ROW=$(echo "$R" | grep -o '"id":"'$PID1'"[^}]*}')
echo "$ROW" | grep -q '"api_key_set":true' && echo "$ROW" | grep -q '"key_source":"override"' && ck y y "user override wins over project cleared" || ck y n "user priority: $ROW"
ck 200 "$(code -b "$BO" -X DELETE "$B/me/model-providers/$PID1/key-override?project_id=$PRJID")" "delete personal project-context override"
R=$(curl -s -b "$BO" $B/projects/$PRJID/model-providers/effective)
ROW=$(echo "$R" | grep -o '"id":"'$PID1'"[^}]*}')
echo "$ROW" | grep -q '"api_key_set":false' && ck y y "deleting personal override resumes project cleared" || ck y n "personal delete resolution: $ROW"

# Removing the nearer overrides reveals workspace and then instance keys.
ck 200 "$(code -b "$A" -X DELETE $B/projects/$PRJID/model-providers/$PID1/key-override)" "delete project override"
R=$(curl -s -b "$A" $B/projects/$PRJID/model-providers/effective)
ROW=$(echo "$R" | grep -o '"id":"'$PID1'"[^}]*}')
echo "$ROW" | grep -q '"key_source":"override"' && ck y y "workspace override resumes after project delete" || ck y n "workspace resume: $ROW"
ck 200 "$(code -b "$A" -X DELETE $B/workspaces/acme/model-providers/$PID1/key-override)" "delete workspace override"
R=$(curl -s -b "$A" $B/projects/$PRJID/model-providers/effective)
ROW=$(echo "$R" | grep -o '"id":"'$PID1'"[^}]*}')
echo "$ROW" | grep -q '"api_key_set":true' && echo "$ROW" | grep -q '"key_source":"inherited"' && ck y y "instance definition key resumes" || ck y n "instance resume: $ROW"

# The personal workspace context is equivalent to the project context for UI
# overrides on workspace pages.
R=$(curl -s -b "$BO" -H "$J" -d '{"api_key":"sk-bob-workspace"}' -X PUT "$B/me/model-providers/$PID1/key-override?workspace=acme")
echo "$R" | grep -q '"api_key_set":true' && ! echo "$R" | grep -q 'sk-bob-workspace' && ck y y "personal workspace-context override stored without plaintext" || ck y n "personal workspace override: $R"
R=$(curl -s -b "$BO" $B/workspaces/acme/model-providers/effective)
ROW=$(echo "$R" | grep -o '"id":"'$PID1'"[^}]*}')
echo "$ROW" | grep -q '"key_source":"override"' && ck y y "workspace personal override is effective" || ck y n "workspace personal resolution: $ROW"
ck 200 "$(code -b "$BO" -X DELETE "$B/me/model-providers/$PID1/key-override?workspace=acme")" "delete personal workspace-context override"

# Override writes cannot choose an endpoint, cross a tenant, or bypass admin gates.
ck 422 "$(code -b "$A" -H "$J" -d '{"api_key":"sk-x","base_url":"https://evil.example.com"}' -X PUT $B/workspaces/acme/model-providers/$PID1/key-override)" "override rejects base_url field"
ck 404 "$(code -b "$CA" -H "$J" -d '{"api_key":"sk-carol"}' -X PUT $B/workspaces/acme/model-providers/$PID1/key-override)" "cross-workspace override 404"
ck 403 "$(code -b "$BO" -H "$J" -d '{"api_key":"sk-bob"}' -X PUT $B/workspaces/acme/model-providers/$PID1/key-override)" "workspace member cannot administer workspace override"
ck 403 "$(code -b "$BO" -H "$J" -d '{"api_key":"sk-bob"}' -X PUT $B/projects/$PRJID/model-providers/$PID1/key-override)" "project developer cannot administer project override"
ck 404 "$(code -b "$CA" -H "$J" -d '{"api_key":"sk-carol"}' -X PUT "$B/me/model-providers/$PID1/key-override?project_id=$PRJID")" "cross-tenant personal override 404"

# Clean up only the definitions created by this section; later engine smoke
# sections keep their original provider defaults.
ck 200 "$(code -b "$A" -X DELETE $B/model-providers/$PRJPROVID)" "delete project keyless provider"
ck 200 "$(code -b "$A" -X DELETE $B/model-providers/$WSHID)" "delete workspace keyless provider"
ck 200 "$(code -b "$BO" -X DELETE $B/model-providers/$UPID)" "delete user keyless provider"
ck 200 "$(code -b "$BO" -X DELETE $B/model-providers/$CPID)" "delete custom user provider"

echo "----"
echo "PASS=$pass FAIL=$fail"

# ================================================================ S3: scheduler
#
# Needs a server started with PACWAI_SCHEDULER_INTERVAL=1s (the polls wait
# up to 12s) and SQL access to force due times:
#   PACWAI_SMOKE_DB=<dbname> ./smoke/smoke_m2.sh <base-url>

echo "== S3: scheduler =="

DB="${PACWAI_SMOKE_DB:-pacwai}"
sql() { docker exec pacwai-smoke-db psql -U pacwai -d "$DB" -tA -c "$1" >/dev/null; }
sqlq() { docker exec pacwai-smoke-db psql -U pacwai -d "$DB" -tA -c "$1"; }

# --- setup: agent + policy def (seed policy resolution) + routine ---
R=$(curl -s -b "$A" -H "$J" -d '{"name":"S3 Agent","model":"claude-sonnet"}' $B/workspaces/acme/agents)
AGT3=$(echo "$R" | grep -o '"id":"agt_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$AGT3" ] && ck y y "ada creates ws agent" || ck y n "create agent: $R"
R=$(curl -s -b "$A" -H "$J" -d '{"name":"S3 Policy","slug":"s3-pol"}' $B/workspaces/acme/policy-definitions)
PDL3=$(echo "$R" | grep -o '"id":"pld_[^"]*"' | head -1 | cut -d'"' -f4)
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"is_default":true}' $B/policy-definitions/$PDL3)" "ada sets ws default policy def"
# The S4 engine drives queued seeds: gate ideate so routine-fired seeds
# park deterministically (awaiting_approval) for the S3 hook checks.
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true}' $B/policy-definitions/$PDL3/stages/ideate)" "S3 policy: ideate gate"
R=$(curl -s -b "$A" -H "$J" -d "{\"name\":\"S3 Daily\",\"slug\":\"s3-daily\",\"cron\":\"0 9 * * *\",\"prompt_md\":\"do the work\",\"agent_id\":\"$AGT3\",\"project_id\":\"$PRJID\",\"overlap_policy\":\"skip\",\"timeout_minutes\":1}" $B/workspaces/acme/routines)
RID3=$(echo "$R" | grep -o '"id":"rut_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$RID3" ] && ck y y "ada creates routine" || ck y n "create routine: $R"
R=$(curl -s -b "$A" $B/workspaces/acme/routines/$RID3)
echo "$R" | grep -q '"next_run_at"' && ck y y "cron routine has next_run_at" || ck y n "no next_run_at: $R"

# run-list helpers (newest first; run objects are flat scalars)
runsOf() { curl -s -b "$A" $B/workspaces/acme/routines/$1/runs; }
runs3() { runsOf "$RID3"; }
runN() { runs3 | grep -o '{"id":"rrun_[^}]*}' | sed -n "${1}p"; }
runChunkOf() { runsOf "$1" | grep -o '{"id":"rrun_[^}]*}' | sed -n "${2}p"; }
fld() { echo "$1" | grep -o "\"$2\":\"[^\"]*\"" | head -1 | cut -d'"' -f4; }
wait_runs() { # wait_runs <count>
  for _ in $(seq 1 12); do
    N=$(runs3 | grep -o '{"id":"rrun_[^}]*}' | wc -l)
    [ "$N" = "$1" ] && return 0
    sleep 1
  done
  return 1
}
wait_run_status() { # wait_run_status <index> <status>
  for _ in $(seq 1 12); do
    [ "$(fld "$(runN "$1")" status)" = "$2" ] && return 0
    sleep 1
  done
  return 1
}
wait_run_status_id() { # wait_run_status_id <run_id> <status> — index-free
  # (a forged started_at reorders the newest-first list, so target by id)
  for _ in $(seq 1 12); do
    CH=$(runs3 | grep -o '{"id":"rrun_[^}]*}' | grep "\"id\":\"$1\"" | head -1)
    [ "$(fld "$CH" status)" = "$2" ] && return 0
    sleep 1
  done
  return 1
}
force_due() { sql "UPDATE routine SET next_run_at = now() - interval '2 seconds' WHERE id='$RID3'"; }
wait_seed_status() { # wait_seed_status <seed_id> <status>
  for _ in $(seq 1 12); do
    [ "$(fld "$(curl -s -b "$A" $B/projects/$PRJID/seeds/$1)" status)" = "$2" ] && return 0
    sleep 1
  done
  return 1
}
wait_seed_stage() { # wait_seed_stage <seed_id> <stage> <status> — both must match
  # (a seed can pass through the same status between stages within one
  # tick, so gate parks are matched on stage AND status)
  for _ in $(seq 1 12); do
    R=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$1)
    [ "$(fld "$R" current_stage)" = "$2" ] && [ "$(fld "$R" status)" = "$3" ] && return 0
    sleep 1
  done
  return 1
}
wait_db_run_status() { # wait_db_run_status <run_id> <status> — seed runs are not in the routine list, so poll the DB
  for _ in $(seq 1 12); do
    [ "$(sqlq "SELECT status FROM run WHERE id='$1'")" = "$2" ] && return 0
    sleep 1
  done
  return 1
}

# --- fire: run created, seed queued from prompt_md ---
force_due
if wait_runs 1; then ck y y "routine fires: run created"; else ck y n "routine did not fire"; fi
R1=$(runN 1)
[ "$(fld "$R1" status)" = "running" ] && ck y y "run is running" || ck y n "run status: $(fld "$R1" status)"
SD1=$(fld "$R1" seed_id)
[ -n "$SD1" ] && ck y y "run linked to seed" || ck y n "run has no seed"
# The engine (S4) claims the seed right away: with the ideate gate on the
# ws default policy it parks at awaiting_approval within a tick.
if wait_seed_status "$SD1" awaiting_approval; then
  R=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SD1)
  echo "$R" | grep -q '"title":"S3 Daily"' && echo "$R" | grep -q 'do the work' \
    && ck y y "seed parked at ideate gate (routine name+prompt)" || ck y n "seed: $R"
else
  ck y n "seed not parked: $(fld "$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SD1)" status)"
fi
# The forced past due time was replaced by the next cron occurrence (future).
ck t "$(sqlq "SELECT (next_run_at > now()) FROM routine WHERE id='$RID3'")" "next_run_at recomputed to a future fire"

# --- overlap skip: a running run blocks the next fire ---
force_due
sleep 3
ck 1 "$(runs3 | grep -o '{"id":"rrun_[^}]*}' | wc -l)" "overlap skip: no second run"

# --- queue_one: pending run queues behind the running one ---
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"overlap_policy":"queue_one"}' $B/workspaces/acme/routines/$RID3)" "patch overlap queue_one"
force_due
if wait_runs 2; then ck y y "queue_one: second fire queued"; else ck y n "queue_one did not queue"; fi
R2=$(runN 1)
[ "$(fld "$R2" status)" = "pending" ] && ck y y "queued run is pending" || ck y n "queued status: $(fld "$R2" status)"

# --- stopping the running seed cancels its run and promotes the queued one ---
ck 200 "$(code -b "$A" -X POST $B/projects/$PRJID/seeds/$SD1/stop)" "stop gated seed (M1 API)"
if wait_run_status 2 cancelled; then ck y y "seed stop cancels its run"; else ck y n "run not cancelled: $(fld "$(runN 2)" status)"; fi
if wait_run_status 1 running; then ck y y "queue_one promotes pending run"; else ck y n "promotion: $(fld "$(runN 1)" status)"; fi
SD2=$(fld "$(runN 1)" seed_id)
[ -n "$SD2" ] && ck y y "promoted run has its seed" || ck y n "promoted run has no seed"

# --- free the slot, back to skip, fire a third run ---
ck 200 "$(code -b "$A" -X POST $B/projects/$PRJID/seeds/$SD2/stop)" "stop promoted seed"
sleep 2
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"overlap_policy":"skip"}' $B/workspaces/acme/routines/$RID3)" "patch overlap back to skip"
force_due
if wait_runs 3; then ck y y "skip fires once slot free"; else ck y n "third fire: $(runs3 | grep -o '{"id":"rrun_[^}]*}' | wc -l)"; fi
R3=$(runN 1)
RUN3ID=$(fld "$R3" id)
SD3=$(fld "$R3" seed_id)

# --- timeout sweep: started_at pushed past timeout_minutes ---
sql "UPDATE routine_run SET started_at = now() - interval '10 minutes' WHERE id='$RUN3ID'"
if wait_run_status_id "$RUN3ID" timeout; then ck y y "timeout sweep: run timed out"; else ck y n "timeout: $(fld "$(runs3 | grep -o "{\"id\":\"rrun_[^}]*}" | grep "\"id\":\"$RUN3ID\"" | head -1)" status)"; fi
if [ -n "$SD3" ]; then
  R=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SD3)
  echo "$R" | grep -q '"status":"stopped"' && ck y y "timeout sweep: seed stopped" || ck y n "seed after timeout: $R"
else
  ck y n "timeout sweep: run3 has no seed"
fi
R=$(curl -s -b "$A" $B/workspaces/acme/routines/$RID3)
echo "$R" | grep -q '"consecutive_failures":[1-9]' && ck y y "timeout bumps consecutive_failures" || ck y n "streak: $R"

# --- disable cancels the in-flight run and clears next_run_at ---
force_due
if wait_runs 4; then ck y y "fourth fire created"; else ck y n "fourth fire: $(runs3 | grep -o '{"id":"rrun_[^}]*}' | wc -l)"; fi
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"enabled":false}' $B/workspaces/acme/routines/$RID3)" "disable routine"
if wait_run_status 1 cancelled; then ck y y "disable cancels in-flight run"; else ck y n "after disable: $(fld "$(runN 1)" status)"; fi
R=$(curl -s -b "$A" $B/workspaces/acme/routines/$RID3)
echo "$R" | grep -q '"next_run_at"' && ck n n "disabled routine keeps next_run_at" || ck y y "disabled routine has no next_run_at"

# --- cancel_previous: the new fire cancels the in-flight run + its seed ---
R=$(curl -s -b "$A" -H "$J" -d "{\"name\":\"S3 Cancel\",\"slug\":\"s3-cancel\",\"cron\":\"0 9 * * *\",\"prompt_md\":\"cp\",\"agent_id\":\"$AGT3\",\"project_id\":\"$PRJID\",\"overlap_policy\":\"cancel_previous\",\"timeout_minutes\":5}" $B/workspaces/acme/routines)
RID7=$(echo "$R" | grep -o '"id":"rut_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$RID7" ] && ck y y "create cancel_previous routine" || ck y n "create: $R"
sql "UPDATE routine SET next_run_at = now() - interval '2 seconds' WHERE id='$RID7'"
for _ in $(seq 1 12); do
  N7=$(runsOf "$RID7" | grep -o '{"id":"rrun_[^}]*}' | wc -l)
  [ "$N7" -ge 1 ] && break
  sleep 1
done
SDA=$(fld "$(runChunkOf "$RID7" 1)" seed_id)
sql "UPDATE routine SET next_run_at = now() - interval '2 seconds' WHERE id='$RID7'"
for _ in $(seq 1 12); do
  N7=$(runsOf "$RID7" | grep -o '{"id":"rrun_[^}]*}' | wc -l)
  [ "$N7" -ge 2 ] && break
  sleep 1
done
RB=$(runChunkOf "$RID7" 1)
RA2=$(runChunkOf "$RID7" 2)
[ "$(fld "$RA2" status)" = "cancelled" ] && ck y y "cancel_previous: old run cancelled" || ck y n "old run: $(fld "$RA2" status)"
echo "$RA2" | grep -q 'overlap_policy=cancel_previous' && ck y y "cancel_previous: reason recorded" || ck y n "reason: $RA2"
[ "$(fld "$RB" status)" = "running" ] && ck y y "cancel_previous: new run running" || ck y n "new run: $(fld "$RB" status)"
R=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDA)
echo "$R" | grep -q '"status":"stopped"' && ck y y "cancel_previous: old seed stopped" || ck y n "old seed: $R"

# --- on-demand routine (no cron) never schedules ---
R=$(curl -s -b "$A" -H "$J" -d "{\"name\":\"S3 OnDemand\",\"slug\":\"s3-ondemand\",\"prompt_md\":\"x\",\"agent_id\":\"$AGT3\"}" $B/workspaces/acme/routines)
RID5=$(echo "$R" | grep -o '"id":"rut_[^"]*"' | head -1 | cut -d'"' -f4)
R=$(curl -s -b "$A" $B/workspaces/acme/routines/$RID5)
echo "$R" | grep -q '"next_run_at"' && ck n n "on-demand routine has next_run_at" || ck y y "on-demand routine: no next_run_at"

# --- routine without project: run fails with a clear error ---
R=$(curl -s -b "$A" -H "$J" -d "{\"name\":\"S3 NoProj\",\"slug\":\"s3-noproj\",\"cron\":\"0 9 * * *\",\"prompt_md\":\"x\",\"agent_id\":\"$AGT3\"}" $B/workspaces/acme/routines)
RID6=$(echo "$R" | grep -o '"id":"rut_[^"]*"' | head -1 | cut -d'"' -f4)
sql "UPDATE routine SET next_run_at = now() - interval '2 seconds' WHERE id='$RID6'"
for _ in $(seq 1 12); do
  RS=$(curl -s -b "$A" $B/workspaces/acme/routines/$RID6/runs | grep -o '{"id":"rrun_[^}]*}' | head -1)
  [ "$(fld "$RS" status)" = "failed" ] && break
  sleep 1
done
[ "$(fld "$RS" status)" = "failed" ] && ck y y "no-project routine: run failed" || ck y n "no-project run: $(fld "$RS" status)"
echo "$RS" | grep -q 'routine has no project' && ck y y "no-project run carries the error" || ck y n "error: $RS"
R=$(curl -s -b "$A" $B/workspaces/acme/routines/$RID6)
echo "$R" | grep -q '"consecutive_failures":[1-9]' && ck y y "failed fire bumps consecutive_failures" || ck y n "streak: $R"

echo "== S4: engine + approvals =="

# --- setup: two developer users + policy defs ---
U2=/tmp/smoke_m2_u2; U3=/tmp/smoke_m2_u3
rm -f "$U2" "$U3"
ck 201 "$(code -c "$U2" -H "$J" -d '{"email":"dev2@example.com","password":"password123","display_name":"Dee Two"}' $B/auth/register)" "dev2 registered"
ck 201 "$(code -c "$U3" -H "$J" -d '{"email":"dev3@example.com","password":"password123","display_name":"Dee Three"}' $B/auth/register)" "dev3 registered"
ck 201 "$(code -b "$A" -H "$J" -d '{"email":"dev2@example.com","role":"member"}' $B/workspaces/acme/members)" "dev2 in ws"
ck 201 "$(code -b "$A" -H "$J" -d '{"email":"dev3@example.com","role":"member"}' $B/workspaces/acme/members)" "dev3 in ws"
ck 201 "$(code -b "$A" -H "$J" -d '{"email":"dev2@example.com","role":"developer"}' $B/projects/$PRJID/members)" "dev2 project developer"
ck 201 "$(code -b "$A" -H "$J" -d '{"email":"dev3@example.com","role":"developer"}' $B/projects/$PRJID/members)" "dev3 project developer"
mkdef() { # mkdef <name> <slug> -> policy def id
  R=$(curl -s -b "$A" -H "$J" -d "{\"name\":\"$1\",\"slug\":\"$2\"}" $B/workspaces/acme/policy-definitions)
  echo "$R" | grep -o '"id":"pld_[^"]*"' | head -1 | cut -d'"' -f4
}
PDL4=$(mkdef "S4 Plain" s4-plain)
PDL5=$(mkdef "S4 IdeateReview" s4-ir)
PDL6=$(mkdef "S4 Review" s4-rev)
PDL7=$(mkdef "S4 Tight" s4-tight)
PDL8=$(mkdef "S4 TwoApprovers" s4-two)
[ -n "$PDL4$PDL5$PDL6$PDL7$PDL8" ] && [ ${#PDL4} -gt 4 ] && [ ${#PDL8} -gt 4 ] \
  && ck y y "ada creates 5 S4 policy defs" || ck y n "mkdef: $PDL4 $PDL5 $PDL6 $PDL7 $PDL8"
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true}' $B/policy-definitions/$PDL5/stages/ideate)" "S4 def: ideate gate"
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true}' $B/policy-definitions/$PDL5/stages/review)" "S4 def: review gate"
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true}' $B/policy-definitions/$PDL6/stages/review)" "S4 def: review gate (rev)"
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true,"timeout_minutes":1}' $B/policy-definitions/$PDL7/stages/review)" "S4 def: 1min approval timeout"
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true,"min_approvers":2}' $B/policy-definitions/$PDL8/stages/review)" "S4 def: min_approvers=2"
# mkseed <title> <body> <pld> [specification] — create + stage, echo the seed id
mkseed() {
  local extra=""
  [ -n "${4:-}" ] && extra=",\"specification\":\"$4\""
  R=$(curl -s -b "$A" -H "$J" -d "{\"title\":\"$1\",\"body_md\":\"$2\",\"policy_definition_id\":\"$3\"$extra}" $B/projects/$PRJID/seeds)
  SD=$(echo "$R" | grep -o '"id":"sd_[^"]*"' | head -1 | cut -d'"' -f4)
  [ -n "$SD" ] && curl -s -b "$A" -X POST $B/projects/$PRJID/seeds/$SD/stage >/dev/null
  echo "$SD"
}
approvalOf() { # approvalOf <seed_id> — newest approval of any status
  sqlq "SELECT a.id FROM approval a JOIN run r ON r.id=a.run_id WHERE r.seed_id='$1' ORDER BY a.id DESC LIMIT 1"
}
pendingOf() { # pendingOf <seed_id> — newest PENDING approval
  sqlq "SELECT a.id FROM approval a JOIN run r ON r.id=a.run_id WHERE r.seed_id='$1' AND a.status='pending' ORDER BY a.id DESC LIMIT 1"
}
seedStatus() { fld "$(curl -s -b "$A" $B/projects/$PRJID/seeds/$1)" status; }
runErr() { # runErr <seed_id> <stage> <asc|desc> — error event of that stage's run (run_event is the error channel; the run table has no error column)
  sqlq "SELECT COALESCE((SELECT e.payload->>'error' FROM run_event e WHERE e.run_id=r.id AND e.kind='error' ORDER BY e.id DESC LIMIT 1),'') FROM run r WHERE r.seed_id='$1' AND r.stage='$2' ORDER BY r.attempt $3 LIMIT 1"
}

# --- A. happy path: no gate, five stages, seed merged ---
SDA1=$(mkseed "S4 Happy" "happy body" "$PDL4")
[ -n "$SDA1" ] && ck y y "S4 creates+stages seed" || ck y n "mkseed: $R"
if wait_seed_status "$SDA1" merged; then ck y y "happy seed merged"; else ck y n "happy: $(seedStatus "$SDA1")"; fi
R=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDA1)
echo "$R" | grep -q '"current_stage":"merge"' && ck y y "merged at the merge stage" || ck y n "stage: $R"
ck 5 "$(sqlq "SELECT count(*) FROM run WHERE seed_id='$SDA1' AND status='succeeded'")" "five succeeded runs"
ck 5 "$(sqlq "SELECT count(*) FROM run_event e JOIN run r ON r.id=e.run_id WHERE r.seed_id='$SDA1' AND e.kind='artifact'")" "five artifact events"
echo "$R" | grep -q '"specification":"## Specification' && ck y y "ideate wrote the specification" || ck y n "spec: $R"

# --- A2. S8 timeline reads: seed runs, run events, run approvals ---
RL=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDA1/runs)
ck 5 "$(echo "$RL" | grep -o '"id":"run_[^"]*"' | wc -l)" "timeline: five runs listed"
ck ideate "$(echo "$RL" | grep -o '"stage":"[a-z]*"' | head -1 | cut -d'"' -f4)" "timeline: oldest first (ideate)"
ck merge "$(echo "$RL" | grep -o '"stage":"[a-z]*"' | tail -1 | cut -d'"' -f4)" "timeline: newest last (merge)"
ck 5 "$(echo "$RL" | grep -o '"status":"succeeded"' | wc -l)" "timeline: all succeeded"
RUN1=$(echo "$RL" | grep -o '"id":"run_[^"]*"' | head -1 | cut -d'"' -f4)
echo "$RL" | grep -q '"specification_md"' && ck y y "timeline: succeeded run carries output" || ck y n "list: $RL"
EV=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDA1/runs/$RUN1/events)
ck 1 "$(echo "$EV" | grep -o '"kind":"artifact"' | wc -l)" "events: one artifact event (mock mode)"
echo "$EV" | grep -q '"payload":{"specification_md"' && ck y y "events: artifact payload parsed" || ck y n "payload: $EV"
# Keyset pagination (S8 review M-2): limit caps the page, after=<id>
# pages past it, garbage is a 422.
EV1=$(curl -s -b "$A" "$B/projects/$PRJID/seeds/$SDA1/runs/$RUN1/events?limit=1")
ck 1 "$(echo "$EV1" | grep -o '"kind":"artifact"' | wc -l)" "events: limit=1 caps the page"
LASTID=$(echo "$EV1" | grep -o '"id":[0-9]*' | head -1 | cut -d: -f2)
EVA=$(curl -s -b "$A" "$B/projects/$PRJID/seeds/$SDA1/runs/$RUN1/events?after=$LASTID")
ck '{"events":[]}' "$(echo "$EVA" | tr -d ' \n')" "events: after=<last id> pages past"
ck 422 "$(code -b "$A" "$B/projects/$PRJID/seeds/$SDA1/runs/$RUN1/events?limit=abc")" "events: invalid limit -> 422"
FOREIGN=$(sqlq "SELECT r.id FROM run r JOIN seed s ON s.id=r.seed_id WHERE s.id<>'$SDA1' ORDER BY r.created_at LIMIT 1")
ck 404 "$(code -b "$A" $B/projects/$PRJID/seeds/$SDA1/runs/$FOREIGN/events)" "events: foreign-seed run 404s"
ck 404 "$(code -b "$A" $B/projects/$PRJID/seeds/$SDA1/runs/run_nope/events)" "events: unknown run 404s"
ck 200 "$(code -b "$U2" $B/projects/$PRJID/seeds/$SDA1/runs)" "timeline: project member reads"
AP=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDA1/runs/$RUN1/approvals)
ck '{"approvals":[]}' "$(echo "$AP" | tr -d ' \n')" "approvals: ungated run has none"

# --- B. ideate gate: spec editable until approved, then locked; no self-approval ---
SDB=$(mkseed "S4 Gate" "gate body" "$PDL5" "draft spec")
[ -n "$SDB" ] && ck y y "gate seed created" || ck y n "mkseed: $R"
if wait_seed_status "$SDB" awaiting_approval; then ck y y "seed parked at ideate gate"; else ck y n "park: $(seedStatus "$SDB")"; fi
R=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDB)
echo "$R" | grep -q '"current_stage":"ideate"' && ck y y "parked at ideate" || ck y n "stage: $R"
AID=$(approvalOf "$SDB")
[ -n "$AID" ] && ck y y "ideate approval pending" || ck y n "no approval"
L=$(curl -s -b "$A" "$B/workspaces/acme/approvals?status=pending")
echo "$L" | grep -q "\"id\":\"$AID\"" && ck y y "ws approvals list shows it" || ck y n "list: $L"
ck 403 "$(code -b "$A" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "requester cannot self-approve"
# While the ideate gate is PENDING the spec is frozen (the gate approves
# the run's artifact — editing past it would diverge reviewed vs proceeding
# content); only cosmetic fields stay editable.
ck 422 "$(code -b "$A" -X PATCH -H "$J" -d '{"specification":"refined spec"}' $B/projects/$PRJID/seeds/$SDB)" "spec edit while gate pending -> 422"
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"title":"S4 Gate v2"}' $B/projects/$PRJID/seeds/$SDB)" "title editable while gate pending"
ck 200 "$(code -b "$U2" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "dev2 approves ideate"
# plan+execute run ungated; the seed parks at the review gate (PDL5 gates both)
if wait_seed_stage "$SDB" review awaiting_approval; then ck y y "ideate approved, parked at review"; else ck y n "review park: $(seedStatus "$SDB")/$(fld "$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDB)" current_stage)"; fi
ck 422 "$(code -b "$A" -X PATCH -H "$J" -d '{"specification":"too late"}' $B/projects/$PRJID/seeds/$SDB)" "specification locked after ideate"
AID2=$(pendingOf "$SDB")
[ -n "$AID2" ] && [ "$AID2" != "$AID" ] && ck y y "review gate opened" || ck y n "review approval: $AID2"
ck 200 "$(code -b "$U2" -X POST -H "$J" -d '{}' $B/approvals/$AID2/approve)" "dev2 approves review"
if wait_seed_status "$SDB" merged; then ck y y "gate seed merged"; else ck y n "merge: $(seedStatus "$SDB")"; fi

# --- C. review gate happy path (min_approvers defaults to 1) ---
SDC=$(mkseed "S4 Rev" "rev body" "$PDL6")
[ -n "$SDC" ] && ck y y "rev seed created" || ck y n "mkseed: $R"
if wait_seed_stage "$SDC" review awaiting_approval; then ck y y "parked at review gate"; else ck y n "rev park: $(seedStatus "$SDC")"; fi
ck 1 "$(sqlq "SELECT count(*) FROM run WHERE seed_id='$SDC' AND status='awaiting_approval'")" "review run awaits approval"
AID=$(pendingOf "$SDC")
ck 200 "$(code -b "$U2" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "dev2 approves review"
if wait_seed_status "$SDC" merged; then ck y y "review-approved seed merged"; else ck y n "merge: $(seedStatus "$SDC")"; fi
ck approved "$(sqlq "SELECT status FROM approval WHERE id='$AID'")" "approval resolved: approved"
ck 1 "$(sqlq "SELECT count(*) FROM approval_decision WHERE approval_id='$AID'")" "one decision recorded"
RVID=$(sqlq "SELECT run_id FROM approval WHERE id='$AID'")
APC=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDC/runs/$RVID/approvals)
echo "$APC" | grep -q "\"id\":\"$AID\"" && ck y y "run approvals: gate history lists it" || ck y n "approvals: $APC"
echo "$APC" | grep -q '"status":"approved"' && ck y y "run approvals: resolved status" || ck y n "status: $APC"

# --- D. min_approvers=2 quorum ---
SDD=$(mkseed "S4 Two" "two body" "$PDL8")
[ -n "$SDD" ] && ck y y "two-approver seed created" || ck y n "mkseed: $R"
if wait_seed_stage "$SDD" review awaiting_approval; then ck y y "quorum seed parked"; else ck y n "quorum park: $(seedStatus "$SDD")"; fi
AID=$(pendingOf "$SDD")
ck 200 "$(code -b "$U2" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "dev2 first approval"
ck pending "$(sqlq "SELECT status FROM approval WHERE id='$AID'")" "quorum not met: still pending"
ck 1 "$(sqlq "SELECT count(DISTINCT user_id) FROM approval_decision WHERE approval_id='$AID' AND decision='approved'")" "one approval counted"
ck 403 "$(code -b "$A" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "requester stays blocked"
ck 200 "$(code -b "$U3" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "dev3 second approval"
ck approved "$(sqlq "SELECT status FROM approval WHERE id='$AID'")" "quorum met: approved"
if wait_seed_status "$SDD" merged; then ck y y "quorum seed merged"; else ck y n "merge: $(seedStatus "$SDD")"; fi

# --- E. changes_requested re-runs the stage with the note ---
SDE=$(mkseed "S4 Changes" "changes body" "$PDL6")
[ -n "$SDE" ] && ck y y "changes seed created" || ck y n "mkseed: $R"
if wait_seed_stage "$SDE" review awaiting_approval; then ck y y "changes seed parked"; else ck y n "changes park: $(seedStatus "$SDE")"; fi
AID=$(pendingOf "$SDE")
ck 200 "$(code -b "$U2" -X POST -H "$J" -d '{"decision_note":"add tests"}' $B/approvals/$AID/changes_requested)" "dev2 requests changes"
ck changes_requested "$(sqlq "SELECT status FROM approval WHERE id='$AID'")" "approval resolved: changes_requested"
NR=0
for _ in $(seq 1 12); do
  NR=$(sqlq "SELECT count(*) FROM run WHERE seed_id='$SDE' AND stage='review'")
  [ "$NR" = "2" ] && break
  sleep 1
done
ck 2 "$NR" "review re-run (attempt 2)"
CH1="$(sqlq "SELECT status FROM run WHERE seed_id='$SDE' AND stage='review' ORDER BY attempt LIMIT 1")|$(runErr "$SDE" review asc)"
echo "$CH1" | grep -q '^failed|changes requested: add tests' && ck y y "attempt 1 failed carrying the note" || ck y n "attempt1: $CH1"
AID2=$(pendingOf "$SDE")
[ -n "$AID2" ] && [ "$AID2" != "$AID" ] && ck y y "new gate for attempt 2" || ck y n "aid2: $AID2"
ck 200 "$(code -b "$U2" -X POST -H "$J" -d '{}' $B/approvals/$AID2/approve)" "dev2 approves attempt 2"
if wait_seed_status "$SDE" merged; then ck y y "changes seed merged"; else ck y n "merge: $(seedStatus "$SDE")"; fi

# --- F. declined fails the seed ---
SDF=$(mkseed "S4 Decline" "decline body" "$PDL6")
[ -n "$SDF" ] && ck y y "decline seed created" || ck y n "mkseed: $R"
if wait_seed_stage "$SDF" review awaiting_approval; then ck y y "decline seed parked"; else ck y n "decline park: $(seedStatus "$SDF")"; fi
AID=$(pendingOf "$SDF")
ck 200 "$(code -b "$U2" -X POST -H "$J" -d '{"decision_note":"not safe"}' $B/approvals/$AID/decline)" "dev2 declines"
if wait_seed_status "$SDF" failed; then ck y y "declined seed failed"; else ck y n "failed: $(seedStatus "$SDF")"; fi
ck declined "$(sqlq "SELECT status FROM approval WHERE id='$AID'")" "approval resolved: declined"
ERR=$(runErr "$SDF" review desc)
[ "$ERR" = "approval declined" ] && ck y y "run carries the decline" || ck y n "run error: $ERR"
# A failed seed is not a dead end: the maintainer can close it (retry is
# for blocked seeds only).
ck 200 "$(code -b "$A" -X POST $B/projects/$PRJID/seeds/$SDF/close)" "maintainer closes a failed seed"

# --- G. approval timeout (sweep declines, per the plan) ---
SDG=$(mkseed "S4 Timeout" "timeout body" "$PDL7")
[ -n "$SDG" ] && ck y y "timeout seed created" || ck y n "mkseed: $R"
if wait_seed_stage "$SDG" review awaiting_approval; then ck y y "timeout seed parked"; else ck y n "timeout park: $(seedStatus "$SDG")"; fi
AID=$(pendingOf "$SDG")
ck 1 "$(sqlq "SELECT count(*) FROM approval WHERE id='$AID' AND timeout_at > now()")" "approval deadline in the future"
sql "UPDATE approval SET timeout_at = now() - interval '1 minute' WHERE id='$AID'"
if wait_seed_status "$SDG" failed; then ck y y "expired approval fails the seed"; else ck y n "failed: $(seedStatus "$SDG")"; fi
ck timeout "$(sqlq "SELECT status FROM approval WHERE id='$AID'")" "approval swept: timeout"
ERR=$(runErr "$SDG" review desc)
[ "$ERR" = "approval timed out" ] && ck y y "run carries the timeout" || ck y n "run error: $ERR"

# --- H. attempt budget exhausted -> blocked; maintainer retry resumes ---
SDH=$(mkseed "S4 Blocked" "prefix [mock-fail:execute:3] suffix" "$PDL4")
[ -n "$SDH" ] && ck y y "blocked seed created" || ck y n "mkseed: $R"
if wait_seed_status "$SDH" blocked; then ck y y "execute failures block the seed"; else ck y n "blocked: $(seedStatus "$SDH")"; fi
R=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDH)
echo "$R" | grep -q '"blocked_reason":"stage execute failed after 3 attempt' && ck y y "blocked_reason records stage+attempts" || ck y n "reason: $R"
ck 3 "$(sqlq "SELECT count(*) FROM run WHERE seed_id='$SDH' AND stage='execute' AND status='failed'")" "three failed execute attempts"
# S8 timeline on a blocked seed: failed runs carry the error event and NO
# output (the run.output invariant — failed output is un-scanned content).
RLH=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDH/runs)
echo "$RLH" | grep -q '"output":null' && ck y y "timeline: failed runs carry no output" || ck y n "list: $RLH"
FAILRUN=$(sqlq "SELECT id FROM run WHERE seed_id='$SDH' AND status='failed' ORDER BY attempt LIMIT 1")
EVH=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SDH/runs/$FAILRUN/events)
echo "$EVH" | grep -q '"kind":"error"' && ck y y "timeline: failed run carries error event" || ck y n "events: $EVH"
echo "$EVH" | grep -q 'forced failure of stage execute' && ck y y "timeline: error payload visible" || ck y n "payload: $EVH"
ck 0 "$(echo "$EVH" | grep -o '"kind":"artifact"' | wc -l)" "timeline: failed run has no artifact event"
ck 200 "$(code -b "$A" -X POST $B/projects/$PRJID/seeds/$SDH/retry)" "maintainer retries"
if wait_seed_status "$SDH" merged; then ck y y "retried seed merged"; else ck y n "merge: $(seedStatus "$SDH")"; fi
ck 1 "$(sqlq "SELECT count(*) FROM run WHERE seed_id='$SDH' AND stage='execute' AND status='succeeded'")" "attempt 4 succeeded"
ck 3 "$(sqlq "SELECT count(*) FROM run WHERE seed_id='$SDH' AND stage='execute' AND status='stopped'")" "failed attempts superseded by retry"
ck 409 "$(code -b "$A" -X POST $B/projects/$PRJID/seeds/$SDA1/retry)" "retry on a merged seed -> 409"

# --- I. routine integration: a fired seed is driven to merged, run succeeds ---
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"is_default":true}' $B/policy-definitions/$PDL4)" "S4 plain def becomes ws default"
R=$(curl -s -b "$A" -H "$J" -d "{\"name\":\"S4 Routine\",\"slug\":\"s4-routine\",\"cron\":\"0 9 * * *\",\"prompt_md\":\"routine body\",\"agent_id\":\"$AGT3\",\"project_id\":\"$PRJID\"}" $B/workspaces/acme/routines)
RID8=$(echo "$R" | grep -o '"id":"rut_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$RID8" ] && ck y y "S4 creates routine" || ck y n "create: $R"
sql "UPDATE routine SET next_run_at = now() - interval '2 seconds' WHERE id='$RID8'"
RR8=""
for _ in $(seq 1 12); do
  RR8=$(runsOf "$RID8" | grep -o '{"id":"rrun_[^}]*}' | head -1)
  [ "$(fld "$RR8" status)" = "running" ] && break
  sleep 1
done
SDR=$(fld "$RR8" seed_id)
[ -n "$SDR" ] && ck y y "routine seed created" || ck y n "no seed: $RR8"
if wait_seed_status "$SDR" merged; then ck y y "routine seed driven to merged"; else ck y n "routine seed: $(seedStatus "$SDR")"; fi
for _ in $(seq 1 12); do
  RR8=$(runsOf "$RID8" | grep -o '{"id":"rrun_[^}]*}' | head -1)
  [ "$(fld "$RR8" status)" = "succeeded" ] && break
  sleep 1
done
[ "$(fld "$RR8" status)" = "succeeded" ] && ck y y "routine run succeeded (S3 hook)" || ck y n "routine run: $(fld "$RR8" status)"

# --- J. auto-approve: the gate decides itself (audit row, no human) ---
PDL9=$(mkdef "S4 Auto" s4-auto)
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true,"allow_auto_approve":true}' $B/policy-definitions/$PDL9/stages/review)" "S4 def: auto-approve"
SDJ=$(mkseed "S4 Auto" "auto body" "$PDL9")
[ -n "$SDJ" ] && ck y y "auto seed created" || ck y n "mkseed: $R"
if wait_seed_status "$SDJ" merged; then ck y y "auto-approved seed merged"; else ck y n "auto: $(seedStatus "$SDJ")"; fi
AID=$(approvalOf "$SDJ")
ck approved "$(sqlq "SELECT status FROM approval WHERE id='$AID'")" "audit approval row: approved"
ck 1 "$(sqlq "SELECT count(*) FROM approval WHERE id='$AID' AND decided_by IS NULL")" "auto row: no human decider"
ck 1 "$(sqlq "SELECT count(*) FROM approval WHERE id='$AID' AND decision_note='auto-approved by policy'")" "auto row carries the policy note"
ck 0 "$(sqlq "SELECT count(*) FROM approval_decision WHERE approval_id='$AID'")" "no decision rows for auto"

# --- K. min_approver_role floor: developer 403, maintainer 200 ---
U4=/tmp/smoke_m2_u4; rm -f "$U4"
ck 201 "$(code -c "$U4" -H "$J" -d '{"email":"dev4@example.com","password":"password123","display_name":"Dee Four"}' $B/auth/register)" "dev4 registered"
ck 201 "$(code -b "$A" -H "$J" -d '{"email":"dev4@example.com","role":"member"}' $B/workspaces/acme/members)" "dev4 in ws"
ck 201 "$(code -b "$A" -H "$J" -d '{"email":"dev4@example.com","role":"maintainer"}' $B/projects/$PRJID/members)" "dev4 project maintainer"
PDLA=$(mkdef "S4 Floor" s4-floor)
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true,"min_approver_role":"maintainer"}' $B/policy-definitions/$PDLA/stages/review)" "S4 def: maintainer floor"
R=$(curl -s -b "$U4" -H "$J" -d "{\"title\":\"S4 Floor\",\"body_md\":\"floor body\",\"policy_definition_id\":\"$PDLA\"}" $B/projects/$PRJID/seeds)
SDK=$(echo "$R" | grep -o '"id":"sd_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$SDK" ] && curl -s -b "$U4" -X POST $B/projects/$PRJID/seeds/$SDK/stage >/dev/null
[ -n "$SDK" ] && ck y y "floor seed created by dev4" || ck y n "mkseed: $R"
if wait_seed_stage "$SDK" review awaiting_approval; then ck y y "floor seed parked"; else ck y n "floor park: $(seedStatus "$SDK")"; fi
AID=$(pendingOf "$SDK")
ck 403 "$(code -b "$U3" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "developer under maintainer floor -> 403"
ck 200 "$(code -b "$A" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "maintainer (elevated) approves"
if wait_seed_status "$SDK" merged; then ck y y "floor seed merged"; else ck y n "merge: $(seedStatus "$SDK")"; fi

# --- L. cross-workspace + private-project visibility on the list ---
EXT=/tmp/smoke_m2_ext; rm -f "$EXT"
ck 201 "$(code -c "$EXT" -H "$J" -d '{"email":"ext@example.com","password":"password123","display_name":"Ex Ternal"}' $B/auth/register)" "ext registered"
ck 404 "$(code -b "$EXT" "$B/workspaces/acme/approvals")" "non-member lists ws approvals -> 404"
AID=$(sqlq "SELECT id FROM approval ORDER BY id LIMIT 1")
ck 404 "$(code -b "$EXT" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "non-member decides -> 404"
# S8 timeline routes: the same opaque 404 for a non-workspace-member on
# all three reads (projectScope runs before anything else).
RUNX=$(sqlq "SELECT id FROM run WHERE seed_id='$SDA1' LIMIT 1")
ck 404 "$(code -b "$EXT" $B/projects/$PRJID/seeds/$SDA1/runs)" "timeline: non-member runs -> 404"
ck 404 "$(code -b "$EXT" $B/projects/$PRJID/seeds/$SDA1/runs/$RUNX/events)" "timeline: non-member events -> 404"
ck 404 "$(code -b "$EXT" $B/projects/$PRJID/seeds/$SDA1/runs/$RUNX/approvals)" "timeline: non-member approvals -> 404"
# dev5: workspace member, NOT a member of the private project -> the list
# stays 200 but hides the private project's approvals (ada, admin, sees them).
U5=/tmp/smoke_m2_u5; rm -f "$U5"
ck 201 "$(code -c "$U5" -H "$J" -d '{"email":"dev5@example.com","password":"password123","display_name":"Dee Five"}' $B/auth/register)" "dev5 registered"
ck 201 "$(code -b "$A" -H "$J" -d '{"email":"dev5@example.com","role":"member"}' $B/workspaces/acme/members)" "dev5 in ws"
L5=$(curl -s -b "$U5" "$B/workspaces/acme/approvals")
echo "$L5" | grep -q '"approvals"' && [ -z "$(echo "$L5" | grep -o 'appr_')" ] \
  && ck y y "private-project approvals hidden from non-member" || ck y n "dev5 list: $L5"
LA=$(curl -s -b "$A" "$B/workspaces/acme/approvals")
echo "$LA" | grep -q 'appr_' && ck y y "admin sees the same approvals" || ck y n "ada list: $LA"

# --- M. decided gate applies even when the policy becomes unresolvable ---
PDLB=$(mkdef "S4 NoPolicy" s4-nopol)
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true}' $B/policy-definitions/$PDLB/stages/ideate)" "S4 def: ideate gate (nopolicy)"
SDM=$(mkseed "S4 Nopol" "nopolicy body" "$PDLB")
[ -n "$SDM" ] && ck y y "nopolicy seed created" || ck y n "mkseed: $R"
if wait_seed_status "$SDM" awaiting_approval; then ck y y "nopolicy seed parked"; else ck y n "park: $(seedStatus "$SDM")"; fi
AID=$(pendingOf "$SDM")
# The policy becomes unresolvable MID-gate: no ws default + def deleted.
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"is_default":false}' $B/policy-definitions/$PDL4)" "clear ws default"
ck 200 "$(code -b "$A" -X DELETE $B/policy-definitions/$PDLB)" "delete the gated policy def"
# The decision was recorded before the loss (the decision API itself needs
# the rule — a defensible refusal — so force the resolved row the API
# would have written). The engine must still apply it: the outcome needs
# no stage rule.
sql "UPDATE approval SET status='approved', decided_at=now() WHERE id='$AID'"
if wait_seed_status "$SDM" blocked; then ck y y "gate applied, blocked at next stage (no policy)"; else ck y n "nopolicy: $(seedStatus "$SDM")"; fi
ck approved "$(sqlq "SELECT status FROM approval WHERE id='$AID'")" "approval applied despite policy loss"
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"is_default":true}' $B/policy-definitions/$PDL4)" "restore ws default"

# --- N. one live run per (seed, stage): schema guard (migration 0008) ---
sqlq "INSERT INTO run (id, seed_id, stage, attempt, status) VALUES ('run_dup_a', '$SDA1', 'merge', 98, 'running')" >/dev/null 2>&1
DUP=$(sqlq "INSERT INTO run (id, seed_id, stage, attempt, status) VALUES ('run_dup_b', '$SDA1', 'merge', 99, 'running')" 2>&1)
echo "$DUP" | grep -q 'ux_run_live' && ck y y "duplicate live run rejected (ux_run_live)" || ck y n "dup: $DUP"
sql "DELETE FROM run WHERE id IN ('run_dup_a','run_dup_b')"

# --- O. run deadline sweep (S5-a): an orphaned live run times out, the
# gated seed resumes past it. The deadline is stamped at insert by the
# engine; the sweep is the safety net for a stalled/dead runner.
PDLO=$(mkdef "S4 Sweep" s4-sweep)
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true}' $B/policy-definitions/$PDLO/stages/ideate)" "S4 def: ideate gate (sweep)"
SDO=$(mkseed "S4 Sweep" "sweep body" "$PDLO")
[ -n "$SDO" ] && ck y y "sweep seed created" || ck y n "mkseed: $R"
if wait_seed_status "$SDO" awaiting_approval; then ck y y "sweep seed parked"; else ck y n "sweep park: $(seedStatus "$SDO")"; fi
# An orphaned live run for the NEXT stage: invisible to driveStage while
# the seed is gated (deterministic), deadline already past.
RUNO="run_sweep_o1"
sql "INSERT INTO run (id, seed_id, stage, attempt, status, deadline) VALUES ('$RUNO', '$SDO', 'plan', 1, 'running', now() - interval '1 hour')"
if wait_db_run_status "$RUNO" timeout; then ck y y "orphaned live run swept to timeout"; else ck y n "sweep: $(sqlq "SELECT status FROM run WHERE id='$RUNO'")"; fi
E=$(sqlq "SELECT payload->>'error' FROM run_event WHERE run_id='$RUNO' AND kind='error'")
echo "$E" | grep -qi 'deadline' && ck y y "timeout carries the deadline reason" || ck y n "event: $E"
[ "$(seedStatus "$SDO")" = "awaiting_approval" ] && ck y y "sweep leaves the gated seed alone" || ck y n "seed: $(seedStatus "$SDO")"
# Approve the gate: the seed advances to plan, sees the timed-out attempt
# (it counts against the budget), retries and merges.
AID=$(pendingOf "$SDO")
ck 200 "$(code -b "$U2" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "dev2 approves (sweep seed)"
if wait_seed_status "$SDO" merged; then ck y y "sweep seed merged after timeout retry"; else ck y n "merge: $(seedStatus "$SDO")"; fi
ck 2 "$(sqlq "SELECT count(*) FROM run WHERE seed_id='$SDO' AND stage='plan'")" "plan stage: 2 attempts"
ck timeout "$(sqlq "SELECT status FROM run WHERE id='$RUNO'")" "timed-out attempt stays timeout"
S2=$(sqlq "SELECT status FROM run WHERE seed_id='$SDO' AND stage='plan' AND id!='$RUNO'")
[ "$S2" = "succeeded" ] && ck y y "retry attempt succeeded" || ck y n "retry: $S2"
ck 1 "$(sqlq "SELECT count(*) FROM run WHERE seed_id='$SDO' AND stage='merge' AND deadline > now()")" "engine stamps future deadlines at insert"

# --- P. maintainer retry rescues a seed blocked by run TIMEOUTS (S5-a
# review fix: the supersede covers 'timeout' runs, not just 'failed' —
# otherwise the retry re-blocks instantly and the seed flaps).
PDLQ=$(mkdef "S4 Retry" s4-retry)
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true}' $B/policy-definitions/$PDLQ/stages/ideate)" "S4 def: ideate gate (retry)"
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"max_attempts":1}' $B/policy-definitions/$PDLQ/stages/plan)" "S4 def: plan max_attempts=1"
SDP=$(mkseed "S4 Retry" "retry body" "$PDLQ")
[ -n "$SDP" ] && ck y y "retry seed created" || ck y n "mkseed: $R"
if wait_seed_status "$SDP" awaiting_approval; then ck y y "retry seed parked"; else ck y n "retry park: $(seedStatus "$SDP")"; fi
# An orphaned live run on the plan stage, deadline past: swept to timeout.
RUNP="run_retry_p1"
sql "INSERT INTO run (id, seed_id, stage, attempt, status, deadline) VALUES ('$RUNP', '$SDP', 'plan', 1, 'running', now() - interval '1 hour')"
if wait_db_run_status "$RUNP" timeout; then ck y y "retry orphan swept to timeout"; else ck y n "sweep: $(sqlq "SELECT status FROM run WHERE id='$RUNP'")"; fi
# Approve: the seed advances to plan, the timed-out attempt exhausts the
# budget (1) -> blocked.
AID=$(pendingOf "$SDP")
ck 200 "$(code -b "$U2" -X POST -H "$J" -d '{}' $B/approvals/$AID/approve)" "dev2 approves (retry seed)"
if wait_seed_status "$SDP" blocked; then ck y y "seed blocked at plan (budget exhausted)"; else ck y n "block: $(seedStatus "$SDP")"; fi
# The maintainer retry supersedes the TIMED-OUT run: the budget restarts
# and the seed merges instead of re-blocking.
ck 200 "$(code -b "$A" -X POST $B/projects/$PRJID/seeds/$SDP/retry)" "maintainer retries blocked seed"
if wait_seed_status "$SDP" merged; then ck y y "retry rescues the seed (budget restarted)"; else ck y n "post-retry: $(seedStatus "$SDP")"; fi
ck stopped "$(sqlq "SELECT status FROM run WHERE id='$RUNP'")" "timed-out run superseded (stopped)"
ck 1 "$(sqlq "SELECT count(*) FROM run_event WHERE run_id='$RUNP' AND payload->>'error'='superseded by maintainer retry'")" "supersede recorded in the timeline"

# --- Q. internal report endpoints (S5-b'): the sandbox reports through a
# run-scoped GSA token and nothing else. Tokens are hand-forged here
# (HS256 over the SAME secret the server runs with) — start the server
# with a known PACWAI_SECRET_KEY for this section to run.
b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
gsa_jwt() { # gsa_jwt <run_id> <seed_id> <project_id> <stage> <exp_epoch> [typ]
  local typ="${6:-gsa}" h p s
  h=$(printf '%s' '{"alg":"HS256","typ":"JWT"}' | b64url)
  p=$(printf '%s' "{\"typ\":\"$typ\",\"run_id\":\"$1\",\"seed_id\":\"$2\",\"project_id\":\"$3\",\"stage\":\"$4\",\"exp\":$5,\"iss\":\"pacwai\"}" | b64url)
  s=$(printf '%s' "$h.$p" | openssl dgst -sha256 -hmac "$PACWAI_SECRET_KEY" -binary | b64url)
  echo "gsa_$h.$p.$s"
}
if [ -z "${PACWAI_SECRET_KEY:-}" ]; then
  ck y n "Q needs PACWAI_SECRET_KEY set at server start (JWT forging)"
else
  SDQ=$(mkseed "S5 Report" "report body" "$PDL4")
  if wait_seed_status "$SDQ" merged; then ck y y "report seed merged"; else ck y n "report seed: $(seedStatus "$SDQ")"; fi
  # A ghost live run on the merged seed: the artifact endpoint only writes
  # running runs; cleanup at the end of the section.
  GHOST="run_ghost_q1"
  sql "INSERT INTO run (id, seed_id, stage, attempt, status) VALUES ('$GHOST', '$SDQ', 'merge', 97, 'running')"
  NOW=$(date +%s); PAST=$((NOW - 3600)); FUT=$((NOW + 3600))
  TOK=$(gsa_jwt "$GHOST" "$SDQ" "$PRJID" merge "$FUT")
  ck 401 "$(code -X POST -H "$J" -d '{}' $B/internal/runs/$GHOST/events)" "no token -> 401"
  ck 401 "$(code -b "$A" -X POST -H "$J" -d '{}' $B/internal/runs/$GHOST/events)" "session cookie -> 401 (not an auth group)"
  # The "PAT bearer -> 401" case moved to the dedicated write-only PAT
  # section below: the API can no longer mint a PAT, so that check needs the
  # SQL fixture there rather than an API-minted token.
  ck 401 "$(code -X POST -H "Authorization: Bearer gsa_garbage" -H "$J" -d '{}' $B/internal/runs/$GHOST/events)" "garbage gsa_ -> 401"
  ck 401 "$(code -X POST -H "Authorization: Bearer $(gsa_jwt "$GHOST" "$SDQ" "$PRJID" merge "$PAST")" -H "$J" -d '{}' $B/internal/runs/$GHOST/events)" "expired -> 401"
  ck 401 "$(code -X POST -H "Authorization: Bearer $(gsa_jwt "$GHOST" "$SDQ" "$PRJID" merge "$FUT" session)" -H "$J" -d '{}' $B/internal/runs/$GHOST/events)" "wrong typ -> 401"
  ck 403 "$(code -X POST -H "Authorization: Bearer $(gsa_jwt run_other "$SDQ" "$PRJID" merge "$FUT")" -H "$J" -d '{"kind":"log","payload":{}}' $B/internal/runs/$GHOST/events)" "token scoped to another run -> 403"
  # A valid token for a run that does not exist: the scope check passes,
  # then the existence check (events) / status lookup (artifact) 404s.
  GHOST404="run_ghost_404"
  TOK404=$(gsa_jwt "$GHOST404" "$SDQ" "$PRJID" merge "$FUT")
  ck 404 "$(code -X POST -H "Authorization: Bearer $TOK404" -H "$J" -d '{"kind":"log","payload":{"msg":"x"}}' $B/internal/runs/$GHOST404/events)" "nonexistent run: event -> 404"
  ck 404 "$(code -X POST -H "Authorization: Bearer $TOK404" -H "$J" -d '{"output":{"summary":"x"}}' $B/internal/runs/$GHOST404/artifact)" "nonexistent run: artifact -> 404"
  ck 200 "$(code -X POST -H "Authorization: Bearer $TOK" -H "$J" -d '{"kind":"log","payload":{"msg":"pod log line"}}' $B/internal/runs/$GHOST/events)" "valid token: event"
  ck 1 "$(sqlq "SELECT count(*) FROM run_event WHERE run_id='$GHOST' AND kind='log' AND payload->>'msg'='pod log line'")" "event landed in the timeline"
  # S8 review M-1: the timeline read surface made pod-reported payloads
  # API-readable, so the write path secret-scans them — a secret-carrying
  # log line is rejected (422, redacted message) and NOT stored; the run
  # keeps going (fail-closed on the line, not the run).
  ck 422 "$(code -X POST -H "Authorization: Bearer $TOK" -H "$J" -d '{"kind":"log","payload":{"message":"aws_key = AKIAIOSFODNN7EXAMPLE"}}' $B/internal/runs/$GHOST/events)" "secret log payload -> 422"
  ck 0 "$(sqlq "SELECT count(*) FROM run_event WHERE run_id='$GHOST' AND payload::text LIKE '%AKIA%'")" "secret payload not stored"
  ck 200 "$(code -X POST -H "Authorization: Bearer $TOK" -H "$J" -d '{"kind":"log","payload":{"message":"still logging after a rejection"}}' $B/internal/runs/$GHOST/events)" "clean log after rejection -> 200"
  ck 422 "$(code -X POST -H "Authorization: Bearer $TOK" -H "$J" -d '{"kind":"bogus","payload":{}}' $B/internal/runs/$GHOST/events)" "invalid kind -> 422"
  ck 422 "$(code -X POST -H "Authorization: Bearer $TOK" -H "$J" -d '{"kind":"log","payload":null}' $B/internal/runs/$GHOST/events)" "null payload -> 422"
  ck 200 "$(code -X POST -H "Authorization: Bearer $TOK" -H "$J" -d '{"output":{"summary":"pod finished"}}' $B/internal/runs/$GHOST/artifact)" "valid token: artifact"
  ck "pod finished" "$(sqlq "SELECT output->>'summary' FROM run WHERE id='$GHOST'")" "artifact stored on the run"
  ck 422 "$(code -X POST -H "Authorization: Bearer $TOK" -H "$J" -d '{}' $B/internal/runs/$GHOST/artifact)" "empty artifact -> 422"
  sql "UPDATE run SET status='succeeded' WHERE id='$GHOST'"
  ck 409 "$(code -X POST -H "Authorization: Bearer $TOK" -H "$J" -d '{"output":{"summary":"late"}}' $B/internal/runs/$GHOST/artifact)" "artifact on a resolved run -> 409"
  sql "DELETE FROM run_event WHERE run_id='$GHOST'; DELETE FROM run WHERE id='$GHOST'"
fi

# ================================================================ S5c: PATs (write-only)
#
# New API PAT creation is disabled: POST /pats is a 409-only stub (stable
# code + message, no token material, no row inserted) — the same contract for
# a valid, empty, malformed or unknown-field body. Existing tokens stay
# valid, listable as metadata and revocable; provisioning a NEW token is an
# out-of-band operation, so the fixture below stages the row directly in the
# DB (sha256 of a known plaintext) instead of minting it through the API.
#
# Needs the same SQL access as S3/S4 (PACWAI_SMOKE_DB + docker exec
# pacwai-smoke-db). Deliberately OUTSIDE the PACWAI_SECRET_KEY conditional
# above: this section forges no JWT and must not be skipped with S5.

echo "== S5c: PATs (write-only) =="

PATFX_ID="pat_smoke_$(date +%s)"
PATFX_NAME="smoke write-only fixture"
PATFX_PLAIN="pac_smoke_$(date +%s)_fixture"
PATFX_HASH=$(printf '%s' "$PATFX_PLAIN" | openssl dgst -sha256 | awk '{print $NF}')
# The fixture belongs to a real user: resolve ada from the DB (the API cannot
# create PATs, so the row has to be staged against an existing account).
if [ -z "$PATFX_HASH" ]; then
  ck y n "S5c prerequisites: cannot sha256 the fixture plaintext (openssl unavailable)"
elif ! PATFX_UID=$(sqlq "SELECT id FROM users WHERE email='ada@example.com'"); then
  ck y n "S5c prerequisites: SQL fixture access failed (docker exec pacwai-smoke-db psql -U pacwai -d '$DB')"
elif [ -z "$PATFX_UID" ]; then
  ck y n "S5c prerequisites: ada@example.com not found in PACWAI_SMOKE_DB='$DB' (the smoke user must exist)"
else
  # --- stage the existing PAT (the out-of-band provisioning shape) ---
  sql "INSERT INTO pat (id, user_id, name, token_hash) VALUES ('$PATFX_ID', '$PATFX_UID', '$PATFX_NAME', '$PATFX_HASH')"
  PATFX_BEFORE=$(sqlq "SELECT count(*) FROM pat WHERE user_id='$PATFX_UID'")
  ck 1 "$(sqlq "SELECT count(*) FROM pat WHERE id='$PATFX_ID'")" "S5c: existing PAT fixture staged"

  # --- creation is disabled: authenticated 409, stable message, no token ---
  R=$(curl -s -b "$A" -H "$J" -d '{"name":"runner","expires_in_days":1}' $B/pats)
  ck 409 "$(code -b "$A" -H "$J" -d '{"name":"runner","expires_in_days":1}' $B/pats)" "S5c: PAT create disabled -> 409"
  echo "$R" | grep -q '"code":"conflict"' && ck y y "S5c: PAT 409 code conflict" || ck y n "S5c PAT code: $R"
  echo "$R" | grep -q 'PAT creation is disabled; existing tokens remain valid and provisioning is handled out of band' \
    && ck y y "S5c: PAT 409 stable message" || ck y n "S5c PAT message: $R"
  echo "$R" | grep -q '"token"' && ck n n "S5c: PAT 409 returns a token key" || ck y y "S5c: PAT 409 returns no token key"
  echo "$R" | grep -q 'pac_' && ck n n "S5c: PAT 409 returns token material" || ck y y "S5c: PAT 409 returns no token material"
  ck "$PATFX_BEFORE" "$(sqlq "SELECT count(*) FROM pat WHERE user_id='$PATFX_UID'")" "S5c: the 409 inserts no pat row"
  ck 401 "$(code -H "$J" -d '{"name":"runner"}' $B/pats)" "S5c: unauthenticated PAT create -> 401 (not 409)"

  # --- the existing PAT is listable as metadata, never as a token ---
  R=$(curl -s -b "$A" $B/pats)
  echo "$R" | grep -q "\"id\":\"$PATFX_ID\"" && echo "$R" | grep -q "\"name\":\"$PATFX_NAME\"" \
    && ck y y "S5c: existing PAT listed with metadata" || ck y n "S5c PAT list: $R"
  echo "$R" | grep -q '"token"' && ck n n "S5c: PAT list returns a token key" || ck y y "S5c: PAT list returns no token key"
  echo "$R" | grep -q "$PATFX_PLAIN" && ck n n "S5c: PAT list leaks the plaintext" || ck y y "S5c: PAT list never contains the plaintext"
  echo "$R" | grep -q "$PATFX_HASH" && ck n n "S5c: PAT list leaks the hash" || ck y y "S5c: PAT list never contains the hash"

  # --- the existing PAT still authenticates, then can be revoked ---
  ck 200 "$(code -H "Authorization: Bearer $PATFX_PLAIN" $B/me)" "S5c: existing PAT bearer /me -> 200"
  ck 401 "$(code -X POST -H "Authorization: Bearer $PATFX_PLAIN" -H "$J" -d '{}' $B/internal/runs/run_no_such_run/events)" "S5c: PAT bearer -> 401 on internal endpoints (GSA-only)"
  ck 200 "$(code -b "$A" -X DELETE $B/pats/$PATFX_ID)" "S5c: revoke existing PAT -> 200"
  ck 0 "$(sqlq "SELECT count(*) FROM pat WHERE id='$PATFX_ID'")" "S5c: revoked PAT row is gone"
  ck 401 "$(code -H "Authorization: Bearer $PATFX_PLAIN" $B/me)" "S5c: revoked PAT bearer -> 401"

  # --- cleanup: the fixture row is never left behind ---
  sql "DELETE FROM pat WHERE id='$PATFX_ID'"
fi

echo "----"
echo "PASS=$pass FAIL=$fail"

# ================================================================ S11: agent sessions
#
# Interactive agent sessions (owner-only), the user's own credentials
# (user_secret, encrypted at rest) and the VS Code profile. Pure API for
# the core matrix; one SQL check pins the at-rest encryption.

echo "== S11: agent sessions =="

# --- setup: bob joins the project (sees the project, never ada's sessions) ---
C=$(code -b "$A" -H "$J" -d '{"email":"bob@example.com","role":"developer"}' $B/projects/$PRJID/members)
{ [ "$C" = 201 ] || [ "$C" = 409 ]; } && ck y y "bob in project (201/409)" || ck y n "bob project member: $C"

# --- user secrets: write-only — metadata only, never the submitted token ---
R=$(curl -s -b "$A" -H "$J" -d '{"kind":"git","token":"ghp_aduTOKEN"}' $B/me/secrets)
echo "$R" | grep -q '"token"' && ck n n "secret create returns a token key" || ck y y "secret create: no token key in the response"
echo "$R" | grep -q 'ghp_aduTOKEN' && ck n n "secret create echoes the submitted token" || ck y y "secret create: submitted token never echoed"
echo "$R" | grep -q '"kind":"git"' && ck y y "secret create: kind git" || ck y n "secret kind git"
R=$(curl -s -b "$A" $B/me/secrets)
echo "$R" | grep -q 'ghp_aduTOKEN' && ck n n "secret list leaks token" || ck y y "secret list never contains token"
echo "$R" | grep -qi 'encrypt' && ck n n "secret list leaks blob field" || ck y y "secret list no blob field"
ck 1 "$(echo "$R" | grep -o '"kind":"git"' | wc -l)" "secret list: exactly one git secret"
ck 0 "$(curl -s -b "$BO" $B/me/secrets | grep -o '"kind"' | wc -l)" "bob sees no secrets (isolation)"
ck 409 "$(code -b "$A" -H "$J" -d '{"kind":"git","token":"other"}' $B/me/secrets)" "duplicate secret kind 409"
ck 422 "$(code -b "$A" -H "$J" -d '{"kind":"svn","token":"x"}' $B/me/secrets)" "invalid secret kind 422"
ck 422 "$(code -b "$A" -H "$J" -d '{"kind":"git","token":""}' $B/me/secrets)" "empty secret token 422"
ck 422 "$(code -b "$A" -H "$J" -d '{"kind":"provider","token":"prov-tok"}' $B/me/secrets)" "legacy provider secret create rejected 422"
ck 404 "$(code -b "$A" -X DELETE $B/me/secrets/provider)" "legacy provider secret delete 404 after migration"
# at-rest encryption: the stored blob is not the plaintext token
ck 1 "$(sqlq "SELECT count(*) FROM user_secret us JOIN users u ON u.id=us.user_id WHERE u.email='ada@example.com' AND us.kind='git' AND encode(us.token_encrypted,'escape') NOT LIKE '%ghp_aduTOKEN%'")" "git token stored encrypted (not plaintext)"

# --- VS Code profile: lazy default + upsert + per-user isolation ---
R=$(curl -s -b "$A" $B/me/vscode-profile)
echo "$R" | grep -q '"extensions":\[\]' && ck y y "profile lazy default: empty extensions" || ck y n "profile default: $R"
echo "$R" | grep -q '"settings":{}' && ck y y "profile lazy default: empty settings" || ck y n "profile default settings"
R=$(curl -s -b "$A" -H "$J" -d '{"extensions":["ms-python.python","eamodio.gitlens"],"settings":{"editor.fontSize":14}}' -X PUT $B/me/vscode-profile)
echo "$R" | grep -q 'ms-python.python' && ck y y "profile put: extensions persisted" || ck y n "profile put: $R"
R=$(curl -s -b "$A" $B/me/vscode-profile)
echo "$R" | grep -q 'eamodio.gitlens' && ck y y "profile get reflects update" || ck y n "profile get"
curl -s -b "$BO" -H "$J" -d '{"extensions":["bob-ext"],"settings":{}}' -X PUT $B/me/vscode-profile >/dev/null
R=$(curl -s -b "$BO" $B/me/vscode-profile)
echo "$R" | grep -q 'bob-ext' && ck y y "bob profile stored" || ck y n "bob profile"
echo "$R" | grep -q 'ms-python' && ck n n "bob profile leaks ada extensions" || ck y y "bob profile isolated"

# --- agent sessions: CRUD + owner-only isolation ---
R=$(curl -s -b "$A" -H "$J" -d '{"title":"Ada session"}' $B/projects/$PRJID/agent-sessions)
SES_A=$(echo "$R" | grep -o '"id":"ses_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$SES_A" ] && ck y y "ada creates session" || ck y n "create session: $R"
echo "$R" | grep -q '"status":"created"' && ck y y "session starts created" || ck y n "session status: $R"
R=$(curl -s -b "$BO" -H "$J" -d '{"title":"Bob session"}' $B/projects/$PRJID/agent-sessions)
SES_B=$(echo "$R" | grep -o '"id":"ses_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$SES_B" ] && ck y y "bob creates session" || ck y n "bob create: $R"
# owner isolation: a project member cannot touch another user's session
ck 404 "$(code -b "$BO" $B/projects/$PRJID/agent-sessions/$SES_A)" "bob gets ada session -> 404"
ck 404 "$(code -b "$BO" -X PATCH -H "$J" -d '{"title":"x"}' $B/projects/$PRJID/agent-sessions/$SES_A)" "bob patches ada session -> 404"
ck 404 "$(code -b "$BO" -X POST $B/projects/$PRJID/agent-sessions/$SES_A/stop)" "bob stops ada session -> 404"
ck 404 "$(code -b "$BO" -X DELETE $B/projects/$PRJID/agent-sessions/$SES_A)" "bob deletes ada session -> 404"
# ...and the maintainer is not exempt either
ck 404 "$(code -b "$A" $B/projects/$PRJID/agent-sessions/$SES_B)" "ada (maintainer) gets bob session -> 404"
# lists are per-owner
R=$(curl -s -b "$A" $B/projects/$PRJID/agent-sessions)
echo "$R" | grep -q "$SES_A" && ck y y "ada list includes her session" || ck y n "ada list"
echo "$R" | grep -q "$SES_B" && ck n n "ada list leaks bob session" || ck y y "ada list excludes bob session"
R=$(curl -s -b "$BO" $B/projects/$PRJID/agent-sessions)
echo "$R" | grep -q "$SES_B" && ck y y "bob list includes his session" || ck y n "bob list"
echo "$R" | grep -q "$SES_A" && ck n n "bob list leaks ada session" || ck y y "bob list excludes ada session"
ck 200 "$(code -b "$A" $B/projects/$PRJID/agent-sessions/$SES_A)" "ada gets her session"
# patch title + saved, then the saved_only filter
R=$(curl -s -b "$A" -H "$J" -d '{"title":"Ada session v2","saved":true}' -X PATCH $B/projects/$PRJID/agent-sessions/$SES_A)
echo "$R" | grep -q '"title":"Ada session v2"' && ck y y "patch title" || ck y n "patch title: $R"
echo "$R" | grep -q '"saved":true' && ck y y "patch saved" || ck y n "patch saved: $R"
ck 1 "$(curl -s -b "$A" "$B/projects/$PRJID/agent-sessions?saved_only=true" | grep -o "$SES_A" | wc -l)" "saved_only includes ada saved session"
ck 0 "$(curl -s -b "$A" "$B/projects/$PRJID/agent-sessions?saved_only=true" | grep -o "$SES_B" | wc -l)" "saved_only excludes (ada never sees bob)"
# limit bounds the page
ck 1 "$(curl -s -b "$A" "$B/projects/$PRJID/agent-sessions?limit=1" | grep -o '"id":"ses_[^"]*"' | wc -l)" "limit=1 returns one session"
ck 422 "$(code -b "$A" "$B/projects/$PRJID/agent-sessions?limit=0")" "limit=0 -> 422 (no silent default)"
ck 422 "$(code -b "$A" "$B/projects/$PRJID/agent-sessions?limit=101")" "limit=101 -> 422"
# stop -> stopped, idempotent
R=$(curl -s -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_A/stop)
echo "$R" | grep -q '"status":"stopped"' && ck y y "stop -> status stopped" || ck y n "stop: $R"
ck 200 "$(code -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_A/stop)" "stop is idempotent"
# delete: cross-user 404, own 204, then 404
ck 404 "$(code -b "$A" -X DELETE $B/projects/$PRJID/agent-sessions/$SES_B)" "ada deletes bob session -> 404"
ck 204 "$(code -b "$A" -X DELETE $B/projects/$PRJID/agent-sessions/$SES_A)" "ada deletes her session"
ck 404 "$(code -b "$A" $B/projects/$PRJID/agent-sessions/$SES_A)" "get deleted session -> 404"
ck 204 "$(code -b "$BO" -X DELETE $B/projects/$PRJID/agent-sessions/$SES_B)" "bob deletes his session"
# foreign project: a session id from another project 404s
R=$(curl -s -b "$A" -H "$J" -d '{"slug":"other-prj","name":"Other","team_id":"'"$TEAMID"'"}' $B/workspaces/acme/projects)
PRJ2=$(echo "$R" | grep -o '"id":"prj_[^"]*"' | head -1 | cut -d'"' -f4)
if [ -n "$PRJ2" ]; then
  ck 404 "$(code -b "$A" $B/projects/$PRJ2/agent-sessions/$SES_B)" "session from another project -> 404"
fi

# --- agent reference validation ---
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Ada personal S11","model":"claude-sonnet"}' $B/me/agents)
PAGT=$(echo "$R" | grep -o '"id":"agt_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$PAGT" ] && ck y y "ada personal agent created" || ck y n "personal agent: $R"
R=$(curl -s -b "$A" -H "$J" -d '{"name":"WS Agent S11","model":"claude-sonnet"}' $B/workspaces/acme/agents)
WSAGT=$(echo "$R" | grep -o '"id":"agt_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$WSAGT" ] && ck y y "ws agent created" || ck y n "ws agent: $R"
R=$(curl -s -b "$A" -H "$J" -d "{\"agent_id\":\"$PAGT\",\"title\":\"with personal\"}" $B/projects/$PRJID/agent-sessions)
echo "$R" | grep -q "\"agent_id\":\"$PAGT\"" && ck y y "session references own personal agent" || ck y n "personal agent ref: $R"
SES_C=$(echo "$R" | grep -o '"id":"ses_[^"]*"' | head -1 | cut -d'"' -f4)
R=$(curl -s -b "$A" -H "$J" -d "{\"agent_id\":\"$WSAGT\",\"title\":\"with ws\"}" $B/projects/$PRJID/agent-sessions)
echo "$R" | grep -q "\"agent_id\":\"$WSAGT\"" && ck y y "session references ws agent" || ck y n "ws agent ref: $R"
SES_D=$(echo "$R" | grep -o '"id":"ses_[^"]*"' | head -1 | cut -d'"' -f4)
ck 404 "$(code -b "$BO" -H "$J" -d "{\"agent_id\":\"$PAGT\"}" $B/projects/$PRJID/agent-sessions)" "bob references ada personal agent -> 404 (generic, no existence oracle)"
ck 404 "$(code -b "$A" -H "$J" -d '{"agent_id":"agt_does_not_exist"}' $B/projects/$PRJID/agent-sessions)" "missing agent -> 404"
# clear the agent reference via PATCH (empty string -> null)
R=$(curl -s -b "$A" -H "$J" -d '{"agent_id":""}' -X PATCH $B/projects/$PRJID/agent-sessions/$SES_C)
echo "$R" | grep -q '"agent_id":null' && ck y y "patch clears agent reference" || ck y n "clear agent: $R"
for s in "$SES_C" "$SES_D"; do [ -n "$s" ] && curl -s -b "$A" -X DELETE $B/projects/$PRJID/agent-sessions/$s >/dev/null; done
[ -n "$PRJ2" ] && curl -s -b "$A" -X DELETE $B/projects/$PRJ2 >/dev/null

# --- S11a-ii: session pod lifecycle (start / stop / quota / ref / owner) ---
# start launches the workspace pod (status running + pod coordinates); the
# per-user running-session quota caps concurrent pods; the git ref is
# validated at create (it is about to reach clone/checkout).
R=$(curl -s -b "$A" -H "$J" -d '{"title":"Lifecycle","ref":"main"}' $B/projects/$PRJID/agent-sessions)
SES_L=$(echo "$R" | grep -o '"id":"ses_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$SES_L" ] && ck y y "lifecycle: session created" || ck y n "lifecycle create: $R"
# owner-only: bob cannot start ada's session
ck 404 "$(code -b "$BO" -X POST $B/projects/$PRJID/agent-sessions/$SES_L/start)" "bob starts ada session -> 404"
# the git ref is a security boundary: shell-ish / path traversal refs 422
ck 422 "$(code -b "$A" -H "$J" -d '{"title":"bad ref","ref":"foo;rm -rf /"}' $B/projects/$PRJID/agent-sessions)" "shell ref -> 422 at create"
ck 422 "$(code -b "$A" -H "$J" -d '{"title":"bad ref","ref":"../evil"}' $B/projects/$PRJID/agent-sessions)" "traversal ref -> 422 at create"
ck 422 "$(code -b "$A" -H "$J" -d '{"title":"bad ref","ref":"feature..x"}' $B/projects/$PRJID/agent-sessions)" "'..' ref -> 422 at create"
# start -> running + pod coordinates recorded
R=$(curl -s -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_L/start)
echo "$R" | grep -q '"status":"running"' && ck y y "start -> running" || ck y n "start: $R"
echo "$R" | grep -q '"k8s_pod":"ses-' && ck y y "start records pod coordinates" || ck y n "coords: $R"
# re-start while running -> 409
ck 409 "$(code -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_L/start)" "re-start running -> 409"
# stop -> stopped, coordinates cleared (the pod is gone)
R=$(curl -s -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_L/stop)
echo "$R" | grep -q '"status":"stopped"' && ck y y "stop -> stopped" || ck y n "stop: $R"
echo "$R" | grep -q 'k8s_pod' && ck n n "stop leaks stale pod coordinate" || ck y y "stop clears pod coordinates"
# restart from stopped is allowed
ck 200 "$(code -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_L/start)" "restart from stopped -> 200"
# quota: fill the running slots to the cap, the next start 409s.
# maxActiveSessionsPerUser = 3; SES_L is already running (1).
R=$(curl -s -b "$A" -H "$J" -d '{"title":"Q2"}' $B/projects/$PRJID/agent-sessions)
SES_Q2=$(echo "$R" | grep -o '"id":"ses_[^"]*"' | head -1 | cut -d'"' -f4)
R=$(curl -s -b "$A" -H "$J" -d '{"title":"Q3"}' $B/projects/$PRJID/agent-sessions)
SES_Q3=$(echo "$R" | grep -o '"id":"ses_[^"]*"' | head -1 | cut -d'"' -f4)
curl -s -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_Q2/start >/dev/null
curl -s -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_Q3/start >/dev/null
R=$(curl -s -b "$A" -H "$J" -d '{"title":"Q4"}' $B/projects/$PRJID/agent-sessions)
SES_Q4=$(echo "$R" | grep -o '"id":"ses_[^"]*"' | head -1 | cut -d'"' -f4)
ck 409 "$(code -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_Q4/start)" "quota: 4th running session -> 409"
# delete tears the session down (and its pod); the row is then gone
ck 204 "$(code -b "$A" -X DELETE $B/projects/$PRJID/agent-sessions/$SES_L)" "delete running session -> 204"
for s in "$SES_Q2" "$SES_Q3" "$SES_Q4"; do [ -n "$s" ] && curl -s -b "$A" -X DELETE $B/projects/$PRJID/agent-sessions/$s >/dev/null; done

# --- S11b: owner-scoped workspace files and draft -> seed ---
# The mock runner has a real in-memory local baseline, so this exercises the
# same API contract without pretending to provide an IDE or remote Git push.
R=$(curl -s -b "$A" -H "$J" -d '{"title":"Workspace S11b"}' $B/projects/$PRJID/agent-sessions)
SES_W=$(echo "$R" | grep -o '"id":"ses_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$SES_W" ] && ck y y "S11b workspace session created" || ck y n "S11b session create: $R"
curl -s -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_W/start >/dev/null
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"content":"hello from session\n"}' "$B/projects/$PRJID/agent-sessions/$SES_W/files?path=notes%2Fhello.txt")" "S11b write file"
R=$(curl -s -b "$A" "$B/projects/$PRJID/agent-sessions/$SES_W/files/content?path=notes%2Fhello.txt")
echo "$R" | grep -q 'hello from session' && ck y y "S11b read file" || ck y n "S11b read: $R"
R=$(curl -s -b "$A" "$B/projects/$PRJID/agent-sessions/$SES_W/files")
echo "$R" | grep -q 'notes' && ck y y "S11b list files" || ck y n "S11b list: $R"
ck 404 "$(code -b "$BO" "$B/projects/$PRJID/agent-sessions/$SES_W/files/content?path=notes%2Fhello.txt")" "S11b foreign owner file read -> 404"
ck 422 "$(code -b "$A" -X PUT -H "$J" -d '{"content":"bad"}' "$B/projects/$PRJID/agent-sessions/$SES_W/files?path=..%2Fescape.txt")" "S11b traversal -> 422"
R=$(curl -s -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_W/push/draft)
echo "$R" | grep -q 'notes/hello.txt' && ck y y "S11b draft contains file diff" || ck y n "S11b draft: $R"
R=$(curl -s -b "$A" -H "$J" -d '{"title":"Seed from session","summary":"Interactive work","acceptance_criteria":"File is visible"}' $B/projects/$PRJID/agent-sessions/$SES_W/push)
SEED_W=$(echo "$R" | grep -o '"id":"sd_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$SEED_W" ] && ck y y "S11b push creates seed" || ck y n "S11b push: $R"
echo "$R" | grep -q '## Session changes' && ck y y "S11b seed contains reviewed diff" || ck y n "S11b seed body: $R"
R2=$(curl -s -b "$A" -H "$J" -d '{"title":"Seed from session","summary":"Interactive work","acceptance_criteria":"File is visible"}' $B/projects/$PRJID/agent-sessions/$SES_W/push)
SEED_W2=$(echo "$R2" | grep -o '"id":"sd_[^"]*"' | head -1 | cut -d'"' -f4)
[ "$SEED_W2" = "$SEED_W" ] && ck y y "S11b re-push reuses seed" || ck y n "S11b re-push: $R2"
[ "$(echo "$R2" | grep -o '## Session changes' | wc -l)" -eq 1 ] && ck y y "S11b re-push replaces diff block" || ck y n "S11b duplicate diff block"
curl -s -b "$A" -X PUT -H "$J" -d '{"content":"new work\n"}' "$B/projects/$PRJID/agent-sessions/$SES_W/files?path=new.txt" >/dev/null
ck 409 "$(code -b "$A" -H "$J" -d '{"title":"Stale"}' $B/projects/$PRJID/agent-sessions/$SES_W/push)" "S11b mutation invalidates draft"
curl -s -b "$A" -X PUT -H "$J" -d '{"content":"token = abcdefghijklmnop"}' "$B/projects/$PRJID/agent-sessions/$SES_W/files?path=secret.txt" >/dev/null
R=$(curl -s -b "$A" -X POST $B/projects/$PRJID/agent-sessions/$SES_W/push/draft)
echo "$R" | grep -q '"code":"invalid"' && ck y y "S11b secret draft rejected" || ck y n "S11b secret scan: $R"
echo "$R" | grep -q 'abcdefghijklmnop' && ck n n "S11b secret error leaks matched text" || ck y y "S11b secret error redacted"
ck 204 "$(code -b "$A" -X POST -H "$J" -d '{}' $B/projects/$PRJID/agent-sessions/$SES_W/files/discard)" "S11b discard workspace"
ck 404 "$(code -b "$A" "$B/projects/$PRJID/agent-sessions/$SES_W/files/content?path=notes%2Fhello.txt")" "S11b discard removes uncommitted file"
curl -s -b "$A" -X DELETE $B/projects/$PRJID/agent-sessions/$SES_W >/dev/null
[ -n "$SEED_W" ] && curl -s -b "$A" -X DELETE $B/projects/$PRJID/seeds/$SEED_W >/dev/null

echo "----"
echo "PASS=$pass FAIL=$fail"
[ "$fail" -eq 0 ]