# Carries the binary to the appliances; no container runs from it.
# scripts/host/install-appliancectl.sh copies the binary out. The build context
# is dist/, which scripts/ci/build-appliancectl.sh fills.
FROM scratch
ARG TARGETARCH
COPY linux_${TARGETARCH}/appliancectl /appliancectl
