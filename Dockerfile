# The binary is cross-compiled on the build platform, only the packages below
# are installed under emulation for a foreign target platform.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.25-bookworm AS builder

ARG TARGETOS
ARG TARGETARCH
# The version the driver reports, the one in the sources by default
ARG VERSION=

WORKDIR /src/ovirt-csi-driver
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH make build VERSION=$VERSION

FROM ghcr.io/oracle/oraclelinux:9-slim

# The node service calls mkfs, resize2fs, xfs_growfs, mount, findmnt, lsblk, blkid,
# blockdev and udevadm.
RUN microdnf install -y e2fsprogs xfsprogs util-linux systemd-udev && \
    microdnf clean all
COPY --from=builder /src/ovirt-csi-driver/bin/ovirt-csi-driver .

ENTRYPOINT ["./ovirt-csi-driver"]
