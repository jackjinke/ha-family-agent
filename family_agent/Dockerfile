ARG BUILD_FROM=alpine:3.21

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
