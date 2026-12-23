# Offline, zero-external-dependency reproducibility container for go-invariant-bench.
# Build & verify with zero outbound network access once base image is cached:
#   docker build -t go-invariant-bench .
#   docker run --rm --network=none go-invariant-bench
FROM golang:1.25.5-alpine

RUN apk add --no-cache python3 git make gcc musl-dev

WORKDIR /bench
COPY go.mod Makefile ./
COPY pkg ./pkg
COPY cmd ./cmd
COPY holdout ./holdout
COPY tasks ./tasks

ENV CGO_ENABLED=1
ENV GOPROXY=off

CMD ["make", "verify-all"]
