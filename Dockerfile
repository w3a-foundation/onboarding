# syntax=docker/dockerfile:1.6
#
# Multi-stage build for the W3A onboarding service. Produces a
# distroless image that runs only the onboardingd binary — no shell,
# no package manager, no editor. Build on the platform that will run
# in production (set --platform linux/amd64 / linux/arm64); never QEMU.
#
# Image: ghcr.io/w3a/onboarding:<tag>

FROM golang:1.26.3-alpine AS builder
WORKDIR /src

# Cache module downloads.
COPY go.mod go.sum* ./
RUN go mod download

# Build the binary statically (CGO_ENABLED=0; modernc.org/sqlite is
# pure Go so no libc dependency).
COPY . .
RUN CGO_ENABLED=0 go build \
    -ldflags="-w -s" \
    -trimpath \
    -o /out/onboardingd ./cmd/onboardingd

# Distroless static is the smallest practical runtime — no shell, no
# libc, ~2 MB base. The static variant runs CGO-free binaries.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/onboardingd /onboardingd

# Default data dir; mount a volume here for SQLite + WAL durability.
VOLUME ["/data"]
ENV ONBOARDING_DB_PATH=/data/onboarding.db
ENV ONBOARDING_LISTEN=:8080

EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/onboardingd"]
