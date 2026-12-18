#!/bin/bash
# pacwai M2 slice smoke tests — one section per delivered slice, run against
# a running instance. Started at S1 (model providers); S2+ append sections.
#
# Usage: ./smoke/smoke_m2.sh [base-url]   (default: http://127.0.0.1:8080)
#
# The target instance must run with PACWAI_OPEN_REGISTER=true and a FRESH
# database (the first registered user becomes the instance admin).
# The S3 section (scheduler) additionally needs:
#   - PACWAI_SCHEDULER_INTERVAL=1s on the server (polls wait up to 12s),
#   - PACWAI_SMOKE_DB=<dbname> for the SQL that forces due times
#     (defaults to "pacwai"; SQL runs via docker exec pacwai-smoke-db).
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

# ================================================================ S2: repos

echo "== S2: repos =="

# --- create (token shown once) ---
R=$(curl -s -b "$A" -H "$J" -d '{"provider":"gitea","base_url":"https://git.example.com","owner":"acme","name":"api","token":"tok-secret-1"}' $B/workspaces/acme/repos)
echo "$R" | grep -q '"token":"tok-secret-1"' && ck y y "create repo: token returned once" || ck y n "create repo: $R"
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

# anchored-route authz: members read, only ws admins mutate
ck 200 "$(code -b "$BO" $B/repos/$RID)" "same-ws member repo get 200 (read)"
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
echo "$R" | grep -q '"token":"tok-rotated-2"' && ck y y "repo token rotation returned once" || ck y n "rotation: $R"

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

# --- fire: run created, seed queued from prompt_md ---
force_due
if wait_runs 1; then ck y y "routine fires: run created"; else ck y n "routine did not fire"; fi
R1=$(runN 1)
[ "$(fld "$R1" status)" = "running" ] && ck y y "run is running" || ck y n "run status: $(fld "$R1" status)"
SD1=$(fld "$R1" seed_id)
[ -n "$SD1" ] && ck y y "run linked to seed" || ck y n "run has no seed"
R=$(curl -s -b "$A" $B/projects/$PRJID/seeds/$SD1)
echo "$R" | grep -q '"status":"queued"' && echo "$R" | grep -q '"title":"S3 Daily"' && echo "$R" | grep -q 'do the work' \
  && ck y y "seed queued with routine name+prompt" || ck y n "seed: $R"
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
ck 200 "$(code -b "$A" -X POST $B/projects/$PRJID/seeds/$SD1/stop)" "stop queued seed (M1 API)"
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

echo "----"
echo "PASS=$pass FAIL=$fail"
[ "$fail" -eq 0 ]