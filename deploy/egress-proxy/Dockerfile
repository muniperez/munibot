## MuniBot sandbox egress proxy: a static, allowlisting HTTP(S) forward proxy.
## Build from the repository root:
##   docker build -f deploy/egress-proxy/Dockerfile -t munibot-egress-proxy:local .
## MuniBot starts and configures the container itself; see docs/operations.md.
ARG GO_VERSION=1.27.4

# golang:1.27.4-bookworm
FROM golang:${GO_VERSION}-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /egress-proxy ./deploy/egress-proxy

FROM scratch
COPY --from=build /egress-proxy /egress-proxy
USER 65534:65534
EXPOSE 3128
ENTRYPOINT ["/egress-proxy"]

LABEL org.opencontainers.image.source="https://github.com/muniperez/munibot" \
      org.opencontainers.image.title="munibot-egress-proxy"
