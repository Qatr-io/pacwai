# pacwai-prepare — S5-c3 STUB initContainer image.
#
# buildPod pins its command (`sh -c "exit 0"`), so this image only needs
# the shell: it proves the init-container lifecycle and the shared
# /context emptyDir wiring end-to-end on a real cluster. The REAL context
# staging (seed body/spec/stage prompt → /context) lands with the git
# clone in S7 — this stub dies with it.
FROM alpine:3.20
# No CMD/ENTRYPOINT: the pod spec owns the command.