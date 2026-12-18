#!/bin/bash
# pacwai M2 slice smoke tests — one section per delivered slice, run against
# a running instance. Started at S1 (model providers); S2+ append sections.
#
# Usage: ./smoke/smoke_m2.sh [base-url]   (default: http://127.0.0.1:8080)
#
# The target instance must run with PACWAI_OPEN_REGISTER=true and a FRESH
# database (the first registered user becomes the instance admin).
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

# --- instance provider create (key shown once) ---
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Main Gateway","slug":"main-gw","base_url":"https://gw.example.com/v1","api_key":"sk-instance-1","is_default":true}' $B/instance/model-providers)
echo "$R" | grep -q '"api_key":"sk-instance-1"' && ck y y "create instance provider: key returned once" || ck y n "create: $R"
echo "$R" | grep -q '"api_key_set":true' && ck y y "create: api_key_set true" || ck y n "api_key_set missing"
echo "$R" | grep -q 'encrypted' && ck n n "encrypted blob leaked" || ck y y "no encrypted blob leaked"
PID1=$(echo "$R" | grep -o '"id":"mp_[^"]*"' | head -1 | cut -d'"' -f4)

# --- list: never the key ---
R=$(curl -s -b "$A" $B/instance/model-providers)
echo "$R" | grep -q 'sk-instance-1' && ck n n "list leaks key" || ck y y "list never contains key"

# --- second default demotes first (same scope) ---
curl -s -b "$A" -H "$J" -d '{"name":"Backup","slug":"backup-gw","base_url":"https://gw2.example.com","api_key":"sk-2","is_default":true}' $B/instance/model-providers >/dev/null
R=$(curl -s -b "$A" $B/instance/model-providers)
N=$(echo "$R" | grep -o '"is_default":true' | wc -l)
ck 1 "$N" "one default per scope after promoting second"
echo "$R" | grep -q '"slug":"backup-gw","is_default":true' && ck y y "second provider is default" || ck y n "second not default"
echo "$R" | grep -q '"slug":"main-gw","is_default":false' && ck y y "first provider demoted" || ck y n "first not demoted"

# --- get: api_key_set only ---
R=$(curl -s -b "$A" $B/model-providers/$PID1)
echo "$R" | grep -q '"api_key_set":true' && ck y y "get: api_key_set" || ck y n "get missing api_key_set"
echo "$R" | grep -q 'sk-instance-1' && ck n n "get leaks key" || ck y y "get never returns key"

# --- validation ---
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"X","slug":"bad-url","base_url":"ftp://x","api_key":"k"}' $B/instance/model-providers)" "non-http base_url rejected"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"X","slug":"BAD SLUG","base_url":"https://x.example.com","api_key":"k"}' $B/instance/model-providers)" "invalid slug rejected"
ck 409 "$(code -b "$A" -H "$J" -d '{"name":"X","slug":"main-gw","base_url":"https://x.example.com","api_key":"k"}' $B/instance/model-providers)" "duplicate slug 409"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"X","slug":"no-key","base_url":"https://x.example.com","api_key":""}' $B/instance/model-providers)" "empty api_key rejected"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"X","slug":"cred-url","base_url":"https://user:pass@gw.example.com","api_key":"k"}' $B/instance/model-providers)" "base_url with credentials rejected"

# --- rotation returns new key once ---
R=$(curl -s -b "$A" -H "$J" -d '{"api_key":"sk-rotated-9"}' -X PATCH $B/model-providers/$PID1)
echo "$R" | grep -q '"api_key":"sk-rotated-9"' && ck y y "rotation returns new key once" || ck y n "rotation: $R"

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
[ "$fail" -eq 0 ]