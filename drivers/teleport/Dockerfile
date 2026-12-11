FROM gsoci.azurecr.io/giantswarm/tbot-distroless:18.11.15
ARG TARGETOS
ARG TARGETARCH
COPY driver-teleport-${TARGETOS}-${TARGETARCH} /usr/local/bin/driver-teleport
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/driver-teleport"]
CMD []
