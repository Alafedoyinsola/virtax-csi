FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/Alafedoyinsola/virtax-csi/internal/driver.Version=$VERSION" -o /virtax-csi ./cmd/virtax-csi

FROM alpine:3.22
# blkid from util-linux, not busybox: mount-utils tells an empty disk from a used one by its exit code.
# drbd-utils are for mirrored volumes, and have the tools for DRBD 8.4, which is Linux's own.
RUN apk add --no-cache blkid drbd-utils e2fsprogs e2fsprogs-extra mount umount && mkdir -p /run/lock /run/drbd /var/lib/drbd
COPY --from=build /virtax-csi /virtax-csi
COPY LICENSE /LICENSE
ENTRYPOINT ["/virtax-csi"]
