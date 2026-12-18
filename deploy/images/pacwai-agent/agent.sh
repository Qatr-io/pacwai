#!/bin/sh
# pacwai-agent stub (S5-c3) — see the Dockerfile for the contract.
#
# Report failures are swallowed (|| true): a pod must not fail because the
# control plane briefly rejected a report — the ENGINE is the verifier
# (no artifact / bad artifact → the run fails through validateArtifact).
# The real agent (S7) will check its reports and exit non-zero on
# rejection; the stub exists to prove the wiring, not to be robust.
set -eu
STAGE="${PACWAI_STAGE:-execute}"
RUN="${PACWAI_RUN_ID:?}"
API="${PACWAI_API_URL:?}"
TOK="${PACWAI_GSA_TOKEN:?}"

post() {
	wget -q -O- \
		--header "Authorization: Bearer $TOK" \
		--header 'Content-Type: application/json' \
		--post-data "$1" "$2" >/dev/null || true
}

post "{\"kind\":\"log\",\"payload\":{\"message\":\"stub agent started stage $STAGE\"}}" \
	"$API/api/v1/internal/runs/$RUN/events"

# One artifact per stage contract (validateArtifact in internal/domain).
case "$STAGE" in
ideate) ART='{"specification_md":"## Spec (stub)\nStage staged for ideate."}' ;;
plan) ART='{"plan_md":"## Plan (stub)\nStage staged for plan."}' ;;
*) ART="{\"summary\":\"Stage $STAGE done (stub).\"}" ;;
esac

# Secret-scan E2E knob (S5-c2 verification): execute/merge additionally
# report a diff whose added line carries the AWS documentation example
# key — the server-side scan must reject the artifact (redacted event,
# run.output NULL). The literal \n below are JSON escapes: the decoded
# diff is a 5-line unified diff with the key on line 5.
if [ "${PACWAI_STUB_EMIT_SECRET:-}" = "true" ] &&
	{ [ "$STAGE" = execute ] || [ "$STAGE" = merge ]; }; then
	ART='{"summary":"Stage done (stub), with a diff.","diff":"--- a/deploy/config.yaml\n+++ b/deploy/config.yaml\n@@ -1 +1 @@\n replica: 1\n+aws_key = AKIAIOSFODNN7EXAMPLE\n"}'
fi

post "{\"output\":$ART}" "$API/api/v1/internal/runs/$RUN/artifact"

post "{\"kind\":\"log\",\"payload\":{\"message\":\"stub agent finished stage $STAGE\"}}" \
	"$API/api/v1/internal/runs/$RUN/events"