# pacwai-session — S11a-ii STUB session workspace image.
#
# NOT the real IDE: a placeholder that just stays Running so the S11a-ii pod
# lifecycle (start → hardened pod with the user's credentials injected → stop)
# can be verified end-to-end on a real cluster. The REAL image —
# openvscode-server + the OpenCode CLI, with the writable data/config volumes
# it needs — lands in S10a and replaces this stub (same PACWAI_K8S_SESSION_IMAGE
# knob, so nothing else changes).
#
# Build: docker build -t pacwai-session:s5c3 deploy/images/pacwai-session
FROM alpine:3.20
# No USER directive: buildSessionPod's pod securityContext pins the uid
# (65534 nobody, runAsNonRoot) — the image must not fight it. `tail -f
# /dev/null` keeps the container Running without writing anywhere, so the
# read-only root filesystem is safe (busybox `sleep infinity` is NOT an
# option — busybox sleep has no infinity).
ENTRYPOINT ["tail", "-f", "/dev/null"]