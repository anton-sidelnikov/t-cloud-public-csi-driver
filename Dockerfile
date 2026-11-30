FROM golang:1.25 AS builder

WORKDIR /src

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

ARG TARGETARCH=amd64
ARG GEESEFS_VERSION=v0.43.9
ARG GEESEFS_SHA256_AMD64=8253f0bad8070f504b3ca94a76919d9617252e7ffae04efca9ca54d5cfbaaca8
ARG GEESEFS_SHA256_ARM64=d2a47ea0833c2369e1f7ba92cada1c8caadd0e91144f4219fd0ce6a483e52461

RUN set -eu; \
	case "${TARGETARCH}" in \
		amd64) sum="${GEESEFS_SHA256_AMD64}" ;; \
		arm64) sum="${GEESEFS_SHA256_ARM64}" ;; \
		*) echo "unsupported architecture ${TARGETARCH}" >&2; exit 1 ;; \
	esac; \
	curl -fsSL -o /out-geesefs "https://github.com/yandex-cloud/geesefs/releases/download/${GEESEFS_VERSION}/geesefs-linux-${TARGETARCH}"; \
	echo "${sum}  /out-geesefs" | sha256sum -c -; \
	chmod 0755 /out-geesefs

RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build \
	-ldflags "-X t-cloud-public-csi-driver/internal/version.Version=${VERSION} -X t-cloud-public-csi-driver/internal/version.Commit=${COMMIT} -X t-cloud-public-csi-driver/internal/version.Date=${BUILD_DATE}" \
	-o /out/tcloud-public-csi-driver ./cmd/tcloud-public-csi-driver

FROM debian:bookworm-slim

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown

LABEL org.opencontainers.image.title="T Cloud Public CSI Driver" \
	org.opencontainers.image.description="CSI driver for T Cloud Public storage backends" \
	org.opencontainers.image.version="${VERSION}" \
	org.opencontainers.image.revision="${COMMIT}" \
	org.opencontainers.image.created="${BUILD_DATE}"

RUN apt-get update \
	&& apt-get install -y --no-install-recommends \
		ca-certificates \
		e2fsprogs \
		fuse3 \
		mount \
		netbase \
		nfs-common \
		util-linux \
		xfsprogs \
	&& rm -rf /var/lib/apt/lists/*

COPY --from=builder /out-geesefs /usr/local/bin/geesefs
COPY --from=builder /out/tcloud-public-csi-driver /usr/local/bin/tcloud-public-csi-driver

ENTRYPOINT ["/usr/local/bin/tcloud-public-csi-driver"]
