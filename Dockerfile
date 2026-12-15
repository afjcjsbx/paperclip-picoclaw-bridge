# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/paperclip-picoclaw-bridge ./cmd/paperclip-picoclaw-bridge \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" \
      -o /out/mock-llm ./e2e/mockllm

FROM alpine:3.20 AS mockllm
RUN apk add --no-cache ca-certificates
COPY --from=build /out/mock-llm /usr/local/bin/mock-llm
EXPOSE 8081
ENTRYPOINT ["/usr/local/bin/mock-llm"]

FROM alpine:3.20 AS bridge
RUN apk add --no-cache ca-certificates tzdata wget
COPY --from=build /out/paperclip-picoclaw-bridge /usr/local/bin/paperclip-picoclaw-bridge
EXPOSE 8080
HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -q -O /dev/null http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/paperclip-picoclaw-bridge"]
