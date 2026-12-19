# gnothective — runtime image (deliverable 1, T-902 issue #60)
#
# WHY this shape (binary-first, no build-time commands):
# (a) Binary-first: the binary is built by the CI `build` stage (docs/05-ci-cd-navrh.md
#     §8.3), not by this image. Kaniko only applies COPY/USER/ENTRYPOINT over the
#     already built Go binary (CGO_ENABLED=0, static) — no build-time commands, no
#     shell in runtime = minimal attack surface.
# (b) Digest pin, not tag: `@sha256:...` is an immutable reference (docs/05 §8.4 D4).
#     A tag would be mutable and would break AK-2 (no mutable tags).
# (c) distroless/static already contains tzdata/zoneinfo (live-verified, FCT-2026-0919-002):
#     any IANA zone named by GNOT_TIMEZONE resolves in the runtime image. The
#     calendar zone is configuration, not a build assumption (code default UTC;
#     the internal staging overlay pins Europe/Bratislava). The INSTALL STEP
#     (COPY tzdata / build-time
#     addition) is NOT NEEDED — the base already ships it.
# (d) tzdata verification does not belong here: it runs in the `docker-build` CI job
#     (package stage) via a tar-layer check over Kaniko `--tar-path` output (fail-loud, AK-3).
#
# OCI index (multi-arch) digest of this tag: sha256:e2e927ec666bae08560abb3c55d0659eceabb657f56b6782ab500a9fc7f555e3
# (verified 2026-09-19, FCT-2026-0919-002). The pin below is the amd64 manifest digest —
# Kaniko-safe exact pin for single-arch (amd64 only, docs/05).
FROM gcr.io/distroless/static-debian13:nonroot@sha256:2293b36c7c9082bf4115aab724b4d2cddec82c8eba39bf27ac0517e159acf150

COPY dist/gnothective /gnothective
USER nonroot:nonroot
ENTRYPOINT ["/gnothective"]
# base config: user=65532 (nonroot), WorkingDir=/home/nonroot — explicit USER (admin-útočisko).
# Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
