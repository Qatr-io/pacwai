#!/bin/bash
# pacwai M1 E2E smoke test (projects, agents, skills, policies, seeds,
# routines, workspace settings).
#
# Usage: ./smoke/smoke_m1.sh [base-url]   (default: http://127.0.0.1:8080)
#
# The target instance must run with PACWAI_OPEN_REGISTER=true for the
# self-registration steps (the compose dev stack does). Against a fresh
# database the first registered user becomes the instance admin.
set -u
B="${1:-http://127.0.0.1:8080}/api/v1"
J='Content-Type: application/json'
A=/tmp/smoke_m1_a; BO=/tmp/smoke_m1_b; C=/tmp/smoke_m1_c; D=/tmp/smoke_m1_d
rm -f "$A" "$BO" "$C" "$D"
pass=0; fail=0
ck() { # ck <expected> <actual> <label>
  if [ "$1" = "$2" ]; then pass=$((pass+1)); echo "ok  - $3"
  else fail=$((fail+1)); echo "FAIL - $3 (want $1, got $2)"; fi
}
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

# ---------------------------------------------------------------- bootstrap
R=$(curl -s -c "$A" -H "$J" -d '{"email":"ada@example.com","password":"password123","display_name":"Ada"}' $B/auth/register)
echo "$R" | grep -q '"org_role":"admin"' && ck y y "ada = instance admin (first registered)" || ck y n "ada register: $R"
ck 201 "$(code -c "$BO" -H "$J" -d '{"email":"bob@example.com","password":"password123","display_name":"Bob"}' $B/auth/register)" "bob registered"
ck 201 "$(code -c "$C" -H "$J" -d '{"email":"carol@example.com","password":"password123","display_name":"Carol"}' $B/auth/register)" "carol registered"
ck 201 "$(code -b "$A" -H "$J" -d '{"slug":"acme","name":"Acme"}' $B/instance/workspaces)" "workspace acme"
ck 201 "$(code -b "$A" -H "$J" -d '{"email":"bob@example.com","role":"member"}' $B/workspaces/acme/members)" "bob in ws"
ck 201 "$(code -b "$A" -H "$J" -d '{"email":"carol@example.com","role":"member"}' $B/workspaces/acme/members)" "carol in ws"
R=$(curl -s -b "$A" -H "$J" -d '{"slug":"core","name":"Core"}' $B/workspaces/acme/teams)
TEAMID=$(echo "$R" | grep -o '"id":"team_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$TEAMID" ] && ck y y "create team core" || ck y n "create team: $R"
ck 201 "$(code -b "$A" -H "$J" -d "{\"email\":\"bob@example.com\",\"role\":\"admin\"}" $B/teams/$TEAMID/members)" "bob = team admin"
R=$(curl -s -b "$BO" -H "$J" -d "{\"team_id\":\"$TEAMID\",\"name\":\"Core API\",\"slug\":\"core-api\"}" $B/workspaces/acme/projects)
PRJID=$(echo "$R" | grep -o '"id":"prj_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$PRJID" ] && ck y y "bob creates project (team admin, auto maintainer)" || ck y n "create project: $R"

# ------------------------------------------------------------- S1: projects
ck 200 "$(code -b "$BO" $B/projects/$PRJID)" "bob sees project"
ck 404 "$(code -b "$C" $B/projects/$PRJID)" "carol private project -> 404 (no leak)"
ck 404 "$(code -b "$C" -X PATCH -H "$J" -d '{"name":"Hacked"}' $B/projects/$PRJID)" "carol patch private -> 404"
ck 200 "$(code -b "$BO" -X PATCH -H "$J" -d '{"visibility":"workspace"}' $B/projects/$PRJID)" "bob sets visibility=workspace"
ck 200 "$(code -b "$C" $B/projects/$PRJID)" "carol sees ws-visible project"
ck 403 "$(code -b "$C" -X PATCH -H "$J" -d '{"name":"Hacked"}' $B/projects/$PRJID)" "carol patch (no role) -> 403"
ck 201 "$(code -b "$BO" -H "$J" -d '{"email":"carol@example.com","role":"developer"}' $B/projects/$PRJID/members)" "add carol developer"
ck 200 "$(code -b "$C" $B/projects/$PRJID/members)" "carol lists members"
ck 422 "$(code -b "$BO" -H "$J" -d '{"email":"carol@example.com","role":"boss"}' $B/projects/$PRJID/members)" "invalid role 422"
ck 201 "$(code -c "$D" -H "$J" -d '{"email":"dave@example.com","password":"password123","display_name":"Dave"}' $B/auth/register)" "dave registered (no ws)"
ck 422 "$(code -b "$BO" -H "$J" -d '{"email":"dave@example.com","role":"viewer"}' $B/projects/$PRJID/members)" "non-ws-member add 422"
CAROL_ID=$(curl -s -b "$BO" $B/projects/$PRJID/members | grep -o '{"user_id":"usr_[^"]*","email":"carol@example.com"' | grep -o 'usr_[^"]*')
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"role":"viewer"}' $B/projects/$PRJID/members/$CAROL_ID)" "ws admin demotes carol to viewer"
ck 403 "$(code -b "$C" -X DELETE $B/projects/$PRJID/members/$CAROL_ID)" "viewer remove member -> 403"
ck 403 "$(code -b "$BO" -X DELETE $B/projects/$PRJID)" "team admin delete project -> 403"
R=$(curl -s -b "$A" -H "$J" -d "{\"team_id\":\"$TEAMID\",\"name\":\"Scratch\",\"slug\":\"scratch\"}" $B/workspaces/acme/projects)
SCRATCH=$(echo "$R" | grep -o '"id":"prj_[^"]*"' | head -1 | cut -d'"' -f4)
ck 200 "$(code -b "$A" -X DELETE $B/projects/$SCRATCH)" "ws admin delete project"
R=$(curl -s -b "$A" -H "$J" -d "{\"team_id\":\"$TEAMID\",\"name\":\"Pub\",\"slug\":\"pub\",\"visibility\":\"workspace\"}" $B/workspaces/acme/projects)
echo "$R" | grep -q '"visibility":"workspace"' && ck y y "create project: visibility in response" || ck y n "create vis: $R"
PUB=$(echo "$R" | grep -o '"id":"prj_[^"]*"' | head -1 | cut -d'"' -f4)
ck 422 "$(code -b "$A" -H "$J" -d "{\"team_id\":\"$TEAMID\",\"name\":\"Bad\",\"slug\":\"badvis\",\"visibility\":\"public\"}" $B/workspaces/acme/projects)" "invalid visibility -> 422 (no project created)"
ck 200 "$(code -b "$A" -X DELETE $B/projects/$PUB)" "cleanup pub project"
R=$(curl -s -b "$A" -H "$J" -d "{\"team_id\":\"$TEAMID\",\"name\":\"Sec\",\"slug\":\"sec\"}" $B/workspaces/acme/projects)
SEC=$(echo "$R" | grep -o '"id":"prj_[^"]*"' | head -1 | cut -d'"' -f4)
curl -s -b "$A" -H "$J" -d '{"email":"carol@example.com","role":"viewer"}' $B/projects/$SEC/members > /dev/null
L=$(curl -s -b "$C" $B/workspaces/acme/projects)
echo "$L" | grep -q '"slug":"sec"' && ck y y "carol lists her private project" || ck y n "carol list: $L"
L=$(curl -s -b "$BO" $B/workspaces/acme/projects)
echo "$L" | grep -q '"slug":"sec"' && ck y n "bob must NOT see sec (private, not member)" || ck y y "bob list hides sec"
echo "$L" | grep -q '"slug":"core-api"' && ck y y "bob sees core-api in list" || ck y n "bob list core-api: $L"

# repo reference (M1: url+provider only; tokens land in M2)
R=$(curl -s -b "$BO" -X PATCH -H "$J" -d '{"repo_url":"https://git.example.com/acme/core-api","repo_provider":"gitea"}' $B/projects/$PRJID)
echo "$R" | grep -q '"repo_provider":"gitea"' && ck y y "bob links repo (gitea)" || ck y n "link repo: $R"
L=$(curl -s -b "$BO" $B/projects/$PRJID)
echo "$L" | grep -q '"repo_url":"https://git.example.com/acme/core-api"' && ck y y "repo persisted on project" || ck y n "repo persisted: $L"
ck 403 "$(code -b "$C" -X PATCH -H "$J" -d '{"repo_url":"https://evil.example.com/x"}' $B/projects/$PRJID)" "carol (viewer) patch repo -> 403"
ck 422 "$(code -b "$BO" -X PATCH -H "$J" -d '{"repo_url":"ftp://files.example.com/x"}' $B/projects/$PRJID)" "non-http repo_url -> 422"
R=$(curl -s -b "$BO" -X PATCH -H "$J" -d '{"repo_url":"  https://git.example.com/acme/core-api  "}' $B/projects/$PRJID)
echo "$R" | grep -q '"repo_url":"https://git.example.com/acme/core-api"' && ck y y "repo_url stored trimmed" || ck y n "trim: $R"
R=$(curl -s -b "$BO" -X PATCH -H "$J" -d '{"repo_url":""}' $B/projects/$PRJID)
echo "$R" | grep -q 'git.example.com' && ck y n "repo not cleared" || ck y y "repo unlinked (empty url clears)"

# ------------------------------------------------------- S2: agents + skills
ck 403 "$(code -b "$BO" -H "$J" -d '{"name":"BobAgent","model":"gpt-x"}' $B/workspaces/acme/agents)" "bob (member) create ws agent -> 403"
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Reviewer","model":"claude-sonnet","description":"reviews code"}' $B/workspaces/acme/agents)
AGTID=$(echo "$R" | grep -o '"id":"agt_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$AGTID" ] && ck y y "ada creates ws agent" || ck y n "create ws agent: $R"
ck 200 "$(code -b "$BO" $B/agents/$AGTID)" "bob sees ws agent (member)"
ck 403 "$(code -b "$BO" -X PATCH -H "$J" -d '{"name":"Hacked"}' $B/agents/$AGTID)" "bob patch ws agent -> 403"
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"model":"claude-opus"}' $B/agents/$AGTID)" "ada patch ws agent"
ck 422 "$(code -b "$A" -X PATCH -H "$J" -d '{"model":""}' $B/agents/$AGTID)" "empty model 422"
R=$(curl -s -b "$BO" -H "$J" -d '{"name":"BobBot","model":"gpt-x"}' $B/me/agents)
PAGT=$(echo "$R" | grep -o '"id":"agt_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$PAGT" ] && ck y y "bob creates personal agent" || ck y n "create personal: $R"
ck 200 "$(code -b "$BO" $B/agents/$PAGT)" "bob sees own personal agent"
ck 404 "$(code -b "$C" $B/agents/$PAGT)" "carol sees bob's personal agent -> 404 (no leak)"
ck 404 "$(code -b "$A" $B/agents/$PAGT)" "instance admin still 404 on personal (owner-only)"
ck 200 "$(code -b "$BO" $B/me/agents)" "bob lists personal agents"
ck 403 "$(code -b "$BO" -H "$J" -d '{"slug":"linting","name":"Linting","body_md":"body"}' $B/workspaces/acme/skills)" "bob create ws skill -> 403"
R=$(curl -s -b "$A" -H "$J" -d '{"slug":"linting","name":"Linting","body_md":"Run linter and fix."}' $B/workspaces/acme/skills)
SKID=$(echo "$R" | grep -o '"id":"skl_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$SKID" ] && ck y y "ada creates ws skill" || ck y n "create ws skill: $R"
ck 409 "$(code -b "$A" -H "$J" -d '{"slug":"linting","name":"Dup","body_md":"x"}' $B/workspaces/acme/skills)" "duplicate slug 409"
R=$(curl -s -b "$BO" -H "$J" -d '{"slug":"bob-skill","name":"Bob Skill","body_md":"mine"}' $B/me/skills)
PSKID=$(echo "$R" | grep -o '"id":"skl_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$PSKID" ] && ck y y "bob creates personal skill" || ck y n "create personal skill: $R"
ck 200 "$(code -b "$A" -H "$J" -d "{\"skill_id\":\"$SKID\"}" $B/agents/$AGTID/skills)" "attach ws skill to ws agent"
ck 200 "$(code -b "$A" $B/agents/$AGTID/skills)" "list agent skills"
ck 422 "$(code -b "$A" -H "$J" -d "{\"skill_id\":\"$PSKID\"}" $B/agents/$AGTID/skills)" "attach personal skill to ws agent 422 (scope mismatch)"
ck 200 "$(code -b "$BO" -H "$J" -d "{\"skill_id\":\"$PSKID\"}" $B/agents/$PAGT/skills)" "attach personal skill to own personal agent"
ck 403 "$(code -b "$C" -H "$J" -d "{\"skill_id\":\"$SKID\"}" $B/agents/$AGTID/skills)" "carol attach -> 403"
ck 200 "$(code -b "$BO" -X DELETE $B/agents/$PAGT/skills/$PSKID)" "detach"
ck 404 "$(code -b "$BO" -X DELETE $B/agents/$PAGT/skills/$PSKID)" "detach again -> 404"
ck 200 "$(code -b "$A" -X POST $B/skills/$SKID/archive)" "archive ws skill"
L=$(curl -s -b "$BO" $B/workspaces/acme/skills)
echo "$L" | grep -q '"slug":"linting"' && ck y n "archived skill still listed" || ck y y "archived skill hidden from list"
ck 200 "$(code -b "$A" -X DELETE $B/skills/$SKID)" "delete skill"
ck 404 "$(code -b "$BO" $B/skills/$SKID)" "deleted skill 404"

# ------------------------------------------------------------- S3: policies
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Standard","slug":"standard","is_default":true}' $B/workspaces/acme/policy-definitions)
PDL=$(echo "$R" | grep -o '"id":"pld_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$PDL" ] && ck y y "ada creates ws def (default)" || ck y n "create ws def: $R"
ck 403 "$(code -b "$BO" -H "$J" -d '{"name":"X","slug":"xdef"}' $B/workspaces/acme/policy-definitions)" "bob (member) create ws def -> 403"
ck 409 "$(code -b "$A" -H "$J" -d '{"name":"Dup","slug":"standard"}' $B/workspaces/acme/policy-definitions)" "dup slug -> 409"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"Bad","slug":"Nope!"}' $B/workspaces/acme/policy-definitions)" "invalid slug -> 422"
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Strict","slug":"strict"}' $B/workspaces/acme/policy-definitions)
PDL2=$(echo "$R" | grep -o '"id":"pld_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$PDL2" ] && ck y y "ada creates ws def strict" || ck y n "create strict: $R"
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"is_default":true}' $B/policy-definitions/$PDL2)" "ada sets strict default"
R=$(curl -s -b "$A" $B/policy-definitions/$PDL)
echo "$R" | grep -q '"is_default":false' && ck y y "standard demoted (only one default per scope)" || ck y n "demote: $R"
ck 200 "$(code -b "$BO" $B/policy-definitions/$PDL)" "bob (member) GET ws def"
ck 403 "$(code -b "$BO" -X PATCH -H "$J" -d '{"name":"Hacked"}' $B/policy-definitions/$PDL)" "bob patch ws def -> 403"
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Inst","slug":"inst-wide"}' $B/instance/policy-definitions)
INST=$(echo "$R" | grep -o '"id":"pld_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$INST" ] && ck y y "ada creates instance def" || ck y n "create instance def: $R"
echo "$R" | grep -q '"workspace_id":null' && ck y y "instance def has null workspace" || ck y n "null ws: $R"
ck 404 "$(code -b "$BO" $B/policy-definitions/$INST)" "bob GET instance def -> 404 (no leak)"
ck 404 "$(code -b "$BO" -X PATCH -H "$J" -d '{"name":"H"}' $B/policy-definitions/$INST)" "bob PATCH instance def -> 404"
ck 404 "$(code -b "$BO" -X DELETE $B/policy-definitions/$INST)" "bob DELETE instance def -> 404"
ck 403 "$(code -b "$BO" -X PUT -H "$J" -d '{"requires_approval":true}' $B/policy-definitions/$PDL/stages/review)" "bob PUT bundle rule -> 403"
ck 200 "$(code -b "$A" -X PUT -H "$J" -d '{"requires_approval":true,"min_approvers":2,"min_approver_role":"maintainer"}' $B/policy-definitions/$PDL/stages/review)" "ada sets bundle review rule"
ck 422 "$(code -b "$A" -X PUT -H "$J" -d '{"min_approver_role":"boss"}' $B/policy-definitions/$PDL/stages/review)" "bad min_approver_role -> 422"
ck 422 "$(code -b "$A" -X PUT -H "$J" -d '{"enabled":false}' $B/policy-definitions/$PDL/stages/execute)" "disable execute (bundle) -> 422"
ck 422 "$(code -b "$A" -X PUT -H "$J" -d '{"enabled":true}' $B/policy-definitions/$PDL/stages/shipped)" "unknown stage -> 422"
R=$(curl -s -b "$A" -H "$J" -d '{"name":"PolicyBot","model":"gpt-4o"}' $B/workspaces/acme/agents)
AGT=$(echo "$R" | grep -o '"id":"agt_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$AGT" ] && ck y y "ada creates PolicyBot agent" || ck y n "create PolicyBot: $R"
ck 404 "$(code -b "$A" -X PUT -H "$J" -d '{"agent_id":"agt_bogus"}' $B/policy-definitions/$PDL/stages/plan)" "unknown agent_id -> 404 (no leak)"
ck 200 "$(code -b "$A" -X PUT -H "$J" -d "{\"agent_id\":\"$AGT\"}" $B/policy-definitions/$PDL/stages/plan)" "ada sets bundle plan agent"
ck 404 "$(code -b "$A" -X DELETE $B/policy-definitions/$PDL/stages/execute)" "delete non-existent bundle rule -> 404"
ck 200 "$(code -b "$A" -X DELETE $B/policy-definitions/$PDL/stages/plan)" "ada deletes bundle plan rule"
ck 403 "$(code -b "$C" -X PUT -H "$J" -d '{"max_attempts":3}' $B/projects/$PRJID/policy-definitions/$PDL/stages/review)" "carol (viewer) override -> 403"
ck 200 "$(code -b "$BO" -X PUT -H "$J" -d '{"max_attempts":3}' $B/projects/$PRJID/policy-definitions/$PDL/stages/review)" "bob (maintainer) override review"
L=$(curl -s -b "$BO" $B/projects/$PRJID/policy-definitions/$PDL/stages)
echo "$L" | grep -q '"max_attempts":3' && ck y y "resolved review has override max_attempts=3" || ck y n "resolved: $L"
echo "$L" | grep -q '"stage":"review","rule":{[^}]*},"inherited":false' && ck y y "resolved review not inherited" || ck y n "review inherited: $L"
N=$(echo "$L" | grep -o '"inherited":true' | wc -l)
ck 4 "$N" "other 4 stages inherited"
echo "$L" | grep -q '"min_approvers":2' && ck y y "inherited bundle fields still present" || ck y n "bundle overlay: $L"
ck 422 "$(code -b "$BO" -X PUT -H "$J" -d '{"enabled":false}' $B/projects/$PRJID/policy-definitions/$PDL/stages/execute)" "disable execute (override) -> 422"
ck 200 "$(code -b "$BO" -X DELETE $B/projects/$PRJID/policy-definitions/$PDL/stages/review)" "bob deletes override"
L=$(curl -s -b "$BO" $B/projects/$PRJID/policy-definitions/$PDL/stages)
echo "$L" | grep -q '"stage":"review","rule":{[^}]*},"inherited":true' && ck y y "review inherited again after delete" || ck y n "after delete: $L"
ck 404 "$(code -b "$BO" -X DELETE $B/projects/$PRJID/policy-definitions/$PDL/stages/plan)" "delete non-existent override -> 404"
SUF=$(date +%s | tail -c 4)
curl -s -b "$A" -H "$J" -d "{\"slug\":\"oth$SUF\",\"name\":\"Other\"}" $B/instance/workspaces > /dev/null
R=$(curl -s -b "$A" -H "$J" -d "{\"slug\":\"otht$SUF\",\"name\":\"OthTeam\"}" $B/workspaces/oth$SUF/teams)
OT=$(echo "$R" | grep -o '"id":"team_[^"]*"' | head -1 | cut -d'"' -f4)
R=$(curl -s -b "$A" -H "$J" -d "{\"team_id\":\"$OT\",\"name\":\"OtherProj\",\"slug\":\"otherp$SUF\"}" $B/workspaces/oth$SUF/projects)
PRJ2=$(echo "$R" | grep -o '"id":"prj_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$PRJ2" ] && ck y y "2nd ws + project (no policy defs)" || ck y n "create oth project: $R"
ck 404 "$(code -b "$BO" $B/projects/$PRJ2/policy-definitions/$PDL/stages)" "bob not in other-proj -> 404"
ck 404 "$(code -b "$A" $B/projects/$PRJ2/policy-definitions/$PDL/stages)" "acme def on other-ws project -> 404"
ck 200 "$(code -b "$BO" -X PUT -H "$J" -d '{"max_attempts":5}' $B/projects/$PRJID/policy-definitions/$INST/stages/review)" "instance def override on project"
L=$(curl -s -b "$BO" $B/projects/$PRJID/policy-definitions/$INST/stages)
echo "$L" | grep -q '"max_attempts":5' && ck y y "instance def resolves with override" || ck y n "inst resolved: $L"
ck 200 "$(code -b "$BO" -X DELETE $B/projects/$PRJID/policy-definitions/$INST/stages/review)" "delete instance def override"
ck 403 "$(code -b "$BO" -X DELETE $B/policy-definitions/$PDL)" "bob DELETE ws def -> 403"
ck 200 "$(code -b "$A" -X DELETE $B/policy-definitions/$PDL)" "ada DELETE ws def"
ck 404 "$(code -b "$A" $B/policy-definitions/$PDL)" "deleted def -> 404"
ck 404 "$(code -b "$A" $B/projects/$PRJID/policy-definitions/$PDL/stages)" "resolved on deleted def -> 404"
ck 200 "$(code -b "$A" -X DELETE $B/policy-definitions/$INST)" "ada DELETE instance def"
ck 200 "$(code -b "$A" -X DELETE $B/policy-definitions/$PDL2)" "ada DELETE strict def"

# ----------------------------------------------------------------- S5: seeds
# seeds need a resolvable default: recreate the ws default def, and promote
# carol back to developer on core-api (she was demoted to viewer above).
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Standard","slug":"standard","is_default":true}' $B/workspaces/acme/policy-definitions)
PDL=$(echo "$R" | grep -o '"id":"pld_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$PDL" ] && ck y y "recreate ws default def (seeds)" || ck y n "recreate def: $R"
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"role":"developer"}' $B/projects/$PRJID/members/$CAROL_ID)" "carol back to developer"
R=$(curl -s -b "$C" -H "$J" -d '{"title":"Add caching","body_md":"cache layer"}' $B/projects/$PRJID/seeds)
SD=$(echo "$R" | grep -o '"id":"sd_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$SD" ] && ck y y "carol (developer) creates seed" || ck y n "create seed: $R"
echo "$R" | grep -q '"status":"staged"' && ck y y "seed starts staged" || ck y n "status: $R"
echo "$R" | grep -q "\"policy_definition_id\":\"$PDL\"" && ck y y "seed resolved ws is_default def" || ck y n "policy def: $R"
R=$(curl -s -b "$C" -H "$J" -d "{\"title\":\"Explicit\",\"policy_definition_id\":\"$PDL\"}" $B/projects/$PRJID/seeds)
SD2=$(echo "$R" | grep -o '"id":"sd_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$SD2" ] && ck y y "explicit policy def accepted" || ck y n "explicit: $R"
ck 404 "$(code -b "$C" -H "$J" -d '{"title":"Bad","policy_definition_id":"pld_bogus"}' $B/projects/$PRJID/seeds)" "unknown def -> 404"
ck 422 "$(code -b "$C" -H "$J" -d '{"title":"  "}' $B/projects/$PRJID/seeds)" "empty title -> 422"
R=$(curl -s -b "$A" -H "$J" -d '{"title":"Bare","body_md":"x"}' $B/projects/$PRJ2/seeds)
echo "$R" | grep -q 'no resolvable policy definition' && ck y y "no-def ws seed -> 409 no_policy" || ck y n "no_policy: $R"
ck 409 "$(code -b "$A" -H "$J" -d '{"title":"Bare2"}' $B/projects/$PRJ2/seeds)" "no-def ws seed code 409"
ck 200 "$(code -b "$BO" $B/projects/$PRJID/seeds/$SD)" "bob GET seed"
ck 200 "$(code -b "$C" -X PATCH -H "$J" -d '{"title":"Add caching v2","specification":"## spec"}' $B/projects/$PRJID/seeds/$SD)" "carol PATCH staged seed"
ck 422 "$(code -b "$C" -X PATCH -H "$J" -d '{"title":"  "}' $B/projects/$PRJID/seeds/$SD)" "PATCH empty title -> 422"
ck 403 "$(code -b "$C" -X POST $B/projects/$PRJID/seeds/$SD/stage)" "developer stage -> 403"
ck 200 "$(code -b "$BO" -X POST $B/projects/$PRJID/seeds/$SD/stage)" "maintainer stages seed"
L=$(curl -s -b "$BO" $B/projects/$PRJID/seeds/$SD)
echo "$L" | grep -q '"status":"queued"' && ck y y "seed queued" || ck y n "queued: $L"
echo "$L" | grep -q '"current_stage":"ideate"' && ck y y "current_stage=ideate" || ck y n "stage: $L"
echo "$L" | grep -q '"started_by":"usr_' && ck y y "started_by set" || ck y n "started_by: $L"
# S4: the editable window extends to queued seeds (the spec locks once the
# ideate gate is approved — covered by smoke_m2's "specification locked").
ck 200 "$(code -b "$C" -X PATCH -H "$J" -d '{"title":"Refined while queued"}' $B/projects/$PRJID/seeds/$SD)" "PATCH queued seed -> 200 (S4 editable window)"
ck 200 "$(code -b "$BO" -X POST $B/projects/$PRJID/seeds/$SD/stop)" "maintainer stops queued seed"
ck 200 "$(code -b "$BO" -X POST $B/projects/$PRJID/seeds/$SD/close)" "maintainer closes stopped seed"
ck 409 "$(code -b "$BO" -X POST $B/projects/$PRJID/seeds/$SD/stage)" "stage closed seed -> 409"
ck 403 "$(code -b "$C" -X POST $B/projects/$PRJID/seeds/$SD/stop)" "developer stop -> 403"
R=$(curl -s -b "$BO" -H "$J" -d '{"title":"ToQueue"}' $B/projects/$PRJID/seeds)
SD3=$(echo "$R" | grep -o '"id":"sd_[^"]*"' | head -1 | cut -d'"' -f4)
curl -s -b "$BO" -X POST $B/projects/$PRJID/seeds/$SD3/stage >/dev/null
ck 409 "$(code -b "$BO" -X POST $B/projects/$PRJID/seeds/$SD3/close)" "close queued seed -> 409"
ck 403 "$(code -b "$C" -X DELETE $B/projects/$PRJID/seeds/$SD3)" "developer delete seed -> 403"
ck 200 "$(code -b "$BO" -X DELETE $B/projects/$PRJID/seeds/$SD3)" "maintainer delete seed"
ck 404 "$(code -b "$BO" -X DELETE $B/projects/$PRJID/seeds/$SD3)" "delete again -> 404"
# seed tasks
R=$(curl -s -b "$C" -H "$J" -d '{"title":"Task A"}' $B/projects/$PRJID/seeds/$SD/tasks)
T1=$(echo "$R" | grep -o '"id":"st_[^"]*"' | head -1 | cut -d'"' -f4)
echo "$R" | grep -q '"position":1' && ck y y "first task position 1" || ck y n "task pos: $R"
R=$(curl -s -b "$C" -H "$J" -d "{\"title\":\"Task B\",\"status\":\"doing\",\"agent_id\":\"$AGT\"}" $B/projects/$PRJID/seeds/$SD/tasks)
T2=$(echo "$R" | grep -o '"id":"st_[^"]*"' | head -1 | cut -d'"' -f4)
echo "$R" | grep -q '"position":2' && ck y y "second task position 2" || ck y n "task pos2: $R"
ck 404 "$(code -b "$C" -H "$J" -d "{\"title\":\"X\",\"agent_id\":\"$PAGT\"}" $B/projects/$PRJID/seeds/$SD/tasks)" "bob's personal agent on carol's task -> 404 (no leak)"
ck 404 "$(code -b "$C" -H "$J" -d '{"title":"X","agent_id":"agt_bogus"}' $B/projects/$PRJID/seeds/$SD/tasks)" "unknown agent -> 404 (no leak)"
ck 422 "$(code -b "$C" -H "$J" -d '{"title":"X","status":"wontfix"}' $B/projects/$PRJID/seeds/$SD/tasks)" "invalid task status -> 422"
ck 404 "$(code -b "$C" -X PATCH -H "$J" -d "{\"agent_id\":\"$PAGT\"}" $B/projects/$PRJID/seeds/$SD/tasks/$T2)" "PATCH task: bob's personal agent -> 404 (no leak)"
ck 422 "$(code -b "$C" -X PATCH $B/projects/$PRJID/seeds/$SD/tasks/$T2)" "PATCH task empty body -> 422"
L=$(curl -s -b "$C" $B/projects/$PRJID/seeds/$SD/tasks)
echo "$L" | grep -q '"id":"st_' && ck y y "list tasks" || ck y n "list tasks: $L"
ck 200 "$(code -b "$BO" -X PATCH -H "$J" -d '{"status":"done","position":0}' $B/projects/$PRJID/seeds/$SD/tasks/$T1)" "PATCH task"
ck 422 "$(code -b "$BO" -X PATCH -H "$J" -d '{"status":"done","position":-1}' $B/projects/$PRJID/seeds/$SD/tasks/$T1)" "negative position -> 422"
ck 422 "$(code -b "$BO" -X PATCH -H "$J" -d '{"status":"nope"}' $B/projects/$PRJID/seeds/$SD/tasks/$T1)" "PATCH bad status -> 422"
ck 200 "$(code -b "$C" -X DELETE $B/projects/$PRJID/seeds/$SD/tasks/$T1)" "delete task"
ck 404 "$(code -b "$C" -X DELETE $B/projects/$PRJID/seeds/$SD/tasks/$T1)" "delete task again -> 404"

# -------------------------------------------------------------- S6: routines
ck 403 "$(code -b "$BO" -H "$J" -d '{"name":"Daily","slug":"daily","prompt_md":"check","agent_id":"'$AGT'"}' $B/workspaces/acme/routines)" "bob (member) create routine -> 403"
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Daily","slug":"daily","cron":"0 9 * * 1-5","prompt_md":"check ci","agent_id":"'$AGT'"}' $B/workspaces/acme/routines)
RT=$(echo "$R" | grep -o '"id":"rut_[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$RT" ] && ck y y "ada creates cron routine" || ck y n "create routine: $R"
echo "$R" | grep -q '"next_run_at":"20' && ck y y "next_run_at computed" || ck y n "next_run: $R"
echo "$R" | grep -q '"overlap_policy":"skip"' && ck y y "overlap default skip" || ck y n "overlap: $R"
echo "$R" | grep -q '"max_attempts":3' && ck y y "max_attempts default 3" || ck y n "attempts: $R"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"Bad","slug":"bad1","cron":"every day","prompt_md":"x","agent_id":"'$AGT'"}' $B/workspaces/acme/routines)" "invalid cron -> 422"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"Bad","slug":"bad2","prompt_md":"x","agent_id":"'$AGT'","overlap_policy":"both"}' $B/workspaces/acme/routines)" "invalid overlap -> 422"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"Bad","slug":"bad3","prompt_md":"x","agent_id":"'$AGT'","max_attempts":11}' $B/workspaces/acme/routines)" "max_attempts 11 -> 422"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"Bad","slug":"bad4","prompt_md":"x","agent_id":"'$AGT'","timeout_minutes":2000}' $B/workspaces/acme/routines)" "timeout 2000 -> 422"
ck 422 "$(code -b "$A" -H "$J" -d '{"name":"Bad","slug":"bad5","prompt_md":"x"}' $B/workspaces/acme/routines)" "missing agent -> 422"
ck 404 "$(code -b "$A" -H "$J" -d '{"name":"Bad","slug":"bad6","prompt_md":"x","agent_id":"'$PAGT'"}' $B/workspaces/acme/routines)" "someone else's personal agent -> 404 (no leak)"
ck 409 "$(code -b "$A" -H "$J" -d '{"name":"Daily2","slug":"daily","prompt_md":"x","agent_id":"'$AGT'"}' $B/workspaces/acme/routines)" "dup slug -> 409"
R=$(curl -s -b "$A" -H "$J" -d '{"name":"OnDemand","slug":"ondemand","prompt_md":"x","agent_id":"'$AGT'","enabled":false}' $B/workspaces/acme/routines)
RT2=$(echo "$R" | grep -o '"id":"rut_[^"]*"' | head -1 | cut -d'"' -f4)
! echo "$R" | grep -q '"next_run_at":"20' && ck y y "on-demand + disabled: no next_run_at" || ck y n "on-demand next: $R"
ck 404 "$(code -b "$A" -H "$J" -d "{\"name\":\"Xproj\",\"slug\":\"xproj\",\"prompt_md\":\"x\",\"agent_id\":\"$AGT\",\"project_id\":\"$PRJ2\"}" $B/workspaces/acme/routines)" "project from other ws -> 404 (no leak)"
ck 200 "$(code -b "$BO" $B/workspaces/acme/routines/$RT)" "bob sees routine (member)"
ck 403 "$(code -b "$BO" -X PATCH -H "$J" -d '{"name":"Hacked"}' $B/workspaces/acme/routines/$RT)" "bob patch routine -> 403"
L=$(curl -s -b "$A" -X PATCH -H "$J" -d '{"cron":"0 18 * * *"}' $B/workspaces/acme/routines/$RT)
echo "$L" | grep -q '"cron":"0 18 \* \* \*"' && ck y y "patch cron" || ck y n "patch cron: $L"
echo "$L" | grep -q '"next_run_at":"20' && ck y y "next_run_at recomputed" || ck y n "next recompute: $L"
L=$(curl -s -b "$A" -X PATCH -H "$J" -d '{"enabled":false}' $B/workspaces/acme/routines/$RT)
! echo "$L" | grep -q '"next_run_at":"20' && ck y y "disabled clears next_run_at" || ck y n "disabled: $L"
ck 422 "$(code -b "$A" -X PATCH -H "$J" -d '{"agent_id":""}' $B/workspaces/acme/routines/$RT)" "clear agent -> 422"
L=$(curl -s -b "$A" $B/workspaces/acme/routines/$RT/runs)
echo "$L" | grep -q '"runs":\[\]' && ck y y "runs empty array (scheduler M2)" || ck y n "runs: $L"
ck 404 "$(code -b "$A" -H "$J" -d "{\"name\":\"Bad\",\"slug\":\"bad7\",\"prompt_md\":\"x\",\"agent_id\":\"$AGT\"}" $B/workspaces/oth$SUF/routines)" "acme agent in other ws -> 404 (no leak)"
ck 404 "$(code -b "$BO" $B/workspaces/oth$SUF/routines)" "bob not in oth ws -> 404"
ck 200 "$(code -b "$A" -X DELETE $B/workspaces/acme/routines/$RT)" "delete routine"
ck 404 "$(code -b "$A" $B/workspaces/acme/routines/$RT)" "routine gone -> 404"
# agent deletion: in-use -> 409, free -> 200 (disposable agent — the
# console suite expects the S2 "Reviewer" agent to still exist)
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Doomed","model":"gpt-x"}' $B/workspaces/acme/agents)
DAGT=$(echo "$R" | grep -o '"id":"agt_[^"]*"' | head -1 | cut -d'"' -f4)
R=$(curl -s -b "$A" -H "$J" -d '{"name":"Tmp","slug":"tmpdel","prompt_md":"x","agent_id":"'$DAGT'"}' $B/workspaces/acme/routines)
RTMP=$(echo "$R" | grep -o '"id":"rut_[^"]*"' | head -1 | cut -d'"' -f4)
ck 409 "$(code -b "$A" -X DELETE $B/agents/$DAGT)" "delete agent in use by routine -> 409"
ck 200 "$(code -b "$A" -X DELETE $B/workspaces/acme/routines/$RTMP)" "delete temp routine"
ck 200 "$(code -b "$A" -X DELETE $B/agents/$DAGT)" "delete agent once free"
ck 404 "$(code -b "$BO" $B/agents/$DAGT)" "deleted agent -> 404"

# ----------------------------------------------- S7: workspace settings (last)
L=$(curl -s -b "$BO" $B/workspaces/acme)
echo "$L" | grep -q '"default_policy_definition_id":null' && ck y y "settings default null initially" || ck y n "initial settings: $L"
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d "{\"settings\":{\"default_policy_definition_id\":\"$PDL\"}}" $B/workspaces/acme)" "ada sets settings default"
L=$(curl -s -b "$BO" $B/workspaces/acme)
echo "$L" | grep -q "\"default_policy_definition_id\":\"$PDL\"" && ck y y "settings default visible to members" || ck y n "settings after: $L"
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"settings":{"default_policy_definition_id":""}}' $B/workspaces/acme)" "ada clears settings default"
L=$(curl -s -b "$A" $B/workspaces/acme)
echo "$L" | grep -q '"default_policy_definition_id":null' && ck y y "settings default cleared" || ck y n "cleared: $L"
ck 403 "$(code -b "$BO" -X PATCH -H "$J" -d '{"settings":{"default_policy_definition_id":null}}' $B/workspaces/acme)" "bob patch settings -> 403"
ck 404 "$(code -b "$A" -X PATCH -H "$J" -d '{"settings":{"default_policy_definition_id":"pld_bogus"}}' $B/workspaces/acme)" "settings bogus def -> 404"
ck 422 "$(code -b "$A" -X PATCH -H "$J" -d '{"settings":{"unknown_field":1}}' $B/workspaces/acme)" "settings unknown field -> 422"

# ---------------------------------------- S8: instance user guards
ADAID=$(curl -s -b "$A" $B/instance/users | grep -o '{"id":"usr_[^"]*","email":"ada@example.com"' | grep -o 'usr_[^"]*' | head -1)
ck 422 "$(code -b "$A" -X PATCH -H "$J" -d '{"status":"suspended"}' $B/instance/users/$ADAID)" "self-suspend -> 422"
ck 422 "$(code -b "$A" -H "$J" -d '{"email":"guard@example.com","password":"password123","org_role":"boss"}' $B/instance/users)" "invalid org_role -> 422"

# ------------------------------------- S9: workspace suspend cycle (last)
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"status":"suspended"}' $B/workspaces/acme)" "ada suspends acme"
ck 404 "$(code -b "$BO" $B/workspaces/acme)" "member on suspended ws -> 404 (no leak)"
ck 200 "$(code -b "$A" $B/workspaces/acme)" "instance admin still sees suspended ws"
ck 200 "$(code -b "$A" -X PATCH -H "$J" -d '{"status":"active"}' $B/workspaces/acme)" "ada reactivates acme"
ck 200 "$(code -b "$BO" $B/workspaces/acme)" "member sees reactivated ws"

echo "----"
echo "PASS=$pass FAIL=$fail"
[ $fail -eq 0 ]
