# The fake Cloudflare API for e2e-cloudflare.sh. Build with the repository
# root as context: docker build -f test/fakecloudflare/Dockerfile .
FROM golang:1.26-alpine AS builder

WORKDIR /build
COPY go.mod go.sum ./
COPY cloudflare/cftest ./cloudflare/cftest
COPY test/fakecloudflare ./test/fakecloudflare
RUN CGO_ENABLED=0 go build -o /fakecloudflare ./test/fakecloudflare

FROM alpine:3.24.3@sha256:be2656061b536c1883c4034790e21d0a09c5aaaf51968b89368a3c0371ea2c9a
COPY --from=builder /fakecloudflare /usr/local/bin/fakecloudflare
USER 65532:65532
EXPOSE 8080
HEALTHCHECK --interval=2s --timeout=2s --retries=15 \
  CMD ["wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/_fake/state"]
ENTRYPOINT ["/usr/local/bin/fakecloudflare"]
