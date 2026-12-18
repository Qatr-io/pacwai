# pacwai-agent — S5-c3 STUB agent image.
#
# NOT an AI agent: a deterministic script that exercises the full report
# path a real agent will use (design §6) — GSA-authenticated event logs +
# one stage-appropriate artifact (validateArtifact: ideate →
# specification_md, plan → plan_md, execute/review/merge → summary).
#
# PACWAI_K8S_STUB_EMIT_SECRET=true (pod env, config knob) makes execute/
# merge report a diff carrying the AWS documentation example key — the
# end-to-end verification of the server-side secret-scan (S5-c2): the run
# must fail with a redacted "secret scan failed" event and run.output must
# be NULL. STUB-ONLY: this image dies with the real agent in S7.
#
# Build: docker build -t pacwai-agent:s5c3 deploy/images/pacwai-agent
FROM alpine:3.20
COPY agent.sh /agent.sh
RUN chmod +x /agent.sh
# No USER directive: buildPod's pod securityContext pins the uid
# (65534 nobody, runAsNonRoot) — the image must not fight it.
ENTRYPOINT ["/agent.sh"]