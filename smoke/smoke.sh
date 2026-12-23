#!/bin/bash
# pacwai M0 E2E smoke test.
#
# Usage: ./smoke/smoke.sh [base-url]   (default: http://127.0.0.1:8080)
#
# The target instance must run with PACWAI_OPEN_REGISTER=true for the
# self-registration steps (the compose dev stack does). Against a fresh
# database the first registered user becomes the instance admin.
#
# PATs are write-only: POST /pats is a disabled-creation 409 stub here. The
# Bearer/revocation lifecycle is skipped in this script (no DB fixture to
# stage an existing PAT) — see the note at step 15.
set -u
B="${1:-http://127.0.0.1:8080}/api/v1"
J='Content-Type: application/json'
pass=0; fail=0
ck() { # ck <expected> <actual> <label>
  if [ "$1" = "$2" ]; then pass=$((pass+1)); echo "ok  - $3"
  else fail=$((fail+1)); echo "FAIL - $3 (want $1, got $2)"; fi
}
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

# 1. console embedded
ck 200 "$(code ${B%/api/v1}/)" "GET / serves console"

# 2. register first user -> instance admin
R=$(curl -s -c /tmp/jar1 -H "$J" -d '{"email":"ada@example.com","password":"password123","display_name":"Ada"}' $B/auth/register)
echo "$R" | grep -q '"org_role":"admin"' && ck y y "first user is instance admin" || ck y n "first user is instance admin: $R"

# 3. login with wrong password -> 401
ck 401 "$(code -H "$J" -d '{"email":"ada@example.com","password":"WRONG"}' $B/auth/login)" "bad password rejected"

# 4. login ok (cookie)
ck 200 "$(code -c /tmp/jar1 -H "$J" -d '{"email":"ada@example.com","password":"password123"}' $B/auth/login)" "login ok"

# 5. /me
ck 200 "$(code -b /tmp/jar1 $B/me)" "GET /me"

# 6. create workspace (instance admin)
R=$(curl -s -b /tmp/jar1 -H "$J" -d '{"slug":"acme","name":"Acme"}' $B/instance/workspaces)
echo "$R" | grep -q '"slug":"acme"' && ck y y "create workspace" || ck y n "create workspace: $R"

# 7. duplicate slug -> 409
ck 409 "$(code -b /tmp/jar1 -H "$J" -d '{"slug":"acme","name":"Acme2"}' $B/instance/workspaces)" "duplicate ws slug 409"

# 8. add member bob (self-register: needs PACWAI_OPEN_REGISTER=true)
ck 201 "$(code -c /tmp/jar2 -H "$J" -d '{"email":"bob@example.com","password":"password123","display_name":"Bob"}' $B/auth/register)" "register bob"
ck 201 "$(code -b /tmp/jar1 -H "$J" -d '{"email":"bob@example.com","role":"member"}' $B/workspaces/acme/members)" "add bob to ws"

# 9. bob cannot manage members -> 403
BOB=$(curl -s -b /tmp/jar2 $B/workspaces/acme/members)
BOBID=$(echo "$BOB" | grep -o '"user_id":"[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$BOBID" ] && ck y y "bob listed as member" || ck y n "bob listed: $BOB"
ck 403 "$(code -b /tmp/jar2 -X PATCH -H "$J" -d '{"role":"admin"}' $B/workspaces/acme/members/$BOBID)" "bob member cannot patch members (403)"

# 10. cross-workspace isolation: bob sees acme, not a ws he is not in
ck 201 "$(code -b /tmp/jar1 -H "$J" -d '{"slug":"in-house","name":"In House"}' $B/instance/workspaces)" "create 2nd workspace"
ck 404 "$(code -b /tmp/jar2 $B/workspaces/in-house)" "bob cross-workspace -> 404 (no existence leak)"

# 11. team: create in acme, add bob
R=$(curl -s -b /tmp/jar1 -H "$J" -d '{"slug":"backend","name":"Backend"}' $B/workspaces/acme/teams)
TEAMID=$(echo "$R" | grep -o '"id":"team_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$TEAMID" ] && ck y y "create team" || ck y n "create team: $R"
ck 201 "$(code -b /tmp/jar1 -H "$J" -d '{"email":"bob@example.com","role":"member"}' $B/teams/$TEAMID/members)" "add bob to team"

# 12. bob's /me includes the team
echo "$(curl -s -b /tmp/jar2 $B/me)" | grep -q "backend" && ck y y "bob /me includes team" || ck y n "bob /me team"

# 13. last workspace-admin demotion -> 422
ck 422 "$(code -b /tmp/jar1 -X PATCH -H "$J" -d '{"role":"member"}' $B/workspaces/acme/members/$(curl -s -b /tmp/jar1 $B/workspaces/acme/members | grep -o '"user_id":"usr_[^"]*"' | head -1 | cut -d'"' -f4))" "last ws admin demotion -> 422"

# 14. PAT creation is DISABLED (write-only slice): the authenticated POST
# /pats is a 409-only stub — stable code + message, no token material, and
# no pat row inserted. An unauthenticated call is 401, never the 409 stub.
ck 409 "$(code -b /tmp/jar1 -H "$J" -d '{"name":"ci","expires_in_days":30}' $B/pats)" "PAT create disabled -> 409"
R=$(curl -s -b /tmp/jar1 -H "$J" -d '{"name":"ci","expires_in_days":30}' $B/pats)
echo "$R" | grep -q '"code":"conflict"' \
  && ck y y "PAT 409 carries code conflict" || ck y n "PAT 409 code: $R"
echo "$R" | grep -q 'PAT creation is disabled; existing tokens remain valid and provisioning is handled out of band' \
  && ck y y "PAT 409 carries the stable message" || ck y n "PAT 409 message: $R"
echo "$R" | grep -q '"token"' && ck n n "PAT 409 returns a token key" || ck y y "PAT 409 returns no token key"
echo "$R" | grep -q 'pac_' && ck n n "PAT 409 returns token material" || ck y y "PAT 409 returns no token material"
ck 401 "$(code -H "$J" -d '{"name":"ci"}' $B/pats)" "unauthenticated PAT create -> 401 (not 409)"

# 15. Bearer PAT + revocation lifecycle: SKIP — this script has no database
# fixture, so it cannot stage an existing PAT (the API no longer mints one).
# Coverage lives in the Go tests (LookupPAT / DeletePAT against a SQL
# fixture) and in smoke/smoke_m2.sh, which inserts the sha256 hash of a
# known plaintext directly via PACWAI_SMOKE_DB and then walks the
# Bearer /me 200 -> revoke 200 -> Bearer 401 cycle. An empty or invalid
# Bearer is deliberately NOT used as a substitute: it would prove nothing
# about an existing token.
echo "SKIP - Bearer PAT auth + revocation lifecycle (no DB fixture in this script; see smoke/smoke_m2.sh and the Go API tests)"

# 16. unauthenticated
ck 401 "$(code $B/me)" "no creds -> 401"

# 17. SSO bindings (managed M0, active M3)
ck 201 "$(code -b /tmp/jar1 -H "$J" -d '{"group_claim":"eng-ops","role":"member"}' $B/workspaces/acme/sso-bindings)" "add sso binding"
ck 200 "$(code -b /tmp/jar1 $B/workspaces/acme/sso-bindings)" "list sso bindings"

# 18. console SPA fallback
ck 200 "$(code ${B%/api/v1}/w/acme)" "SPA fallback /w/acme serves index"

echo "----"
echo "PASS=$pass FAIL=$fail"
[ $fail -eq 0 ]
