# Image de l'agent Monitaroo pour Kubernetes : le binaire et les autorités de certification, rien d'autre.
FROM --platform=$BUILDPLATFORM golang:1.27.3-bookworm AS build
ARG VERSION=dev TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -buildvcs=false \
    -ldflags "-s -w -X main.version=$VERSION" -o /monitaroo-kubernetes-agent ./cmd/monitaroo-kubernetes-agent

FROM scratch
# GitHub rattache l'image au dépôt grâce à cette adresse.
LABEL org.opencontainers.image.source="https://github.com/monitaroo/monitaroo-kubernetes-agent" \
      org.opencontainers.image.licenses="Apache-2.0"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /monitaroo-kubernetes-agent /monitaroo-kubernetes-agent
USER 65532:65532
ENTRYPOINT ["/monitaroo-kubernetes-agent"]
