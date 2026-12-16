 ARG BUILD_FROM=alpine:3.21

# Optional model-free CPU helper bundle. Its private glibc loader runs on Alpine
# without replacing or mixing Alpine's system libraries.
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS voiceprint-runtime
FROM --platform=$BUILDPLATFORM golang:1.26-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS voiceprint-builder
ARG BUILDARCH
ARG TARGETARCH
WORKDIR /src
COPY --from=voiceprint-runtime /usr/lib/ /runtime/lib/
COPY --from=voiceprint-runtime /usr/share/doc/ /runtime/licenses/
COPY --from=voiceprint-runtime /usr/share/common-licenses/ /runtime/common-licenses/
COPY speaker_helper/ .
RUN sh build-bundle.sh "$BUILDARCH" "$TARGETARCH"

FROM scratch AS voiceprint-bundle
COPY --from=voiceprint-builder /bundle/ /

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/family-agent ./cmd/family-agent

FROM ${BUILD_FROM}
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /out/family-agent /usr/local/bin/family-agent
EXPOSE 8099
ENTRYPOINT ["/usr/local/bin/family-agent"]
