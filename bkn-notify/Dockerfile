# Copyright (c) 2026 OpenBKN
# SPDX-License-Identifier: LicenseRef-OpenBKN
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.
#
# Production image for bkn-notify. Built from the repository root:
#   docker build -f bkn-notify/Dockerfile bkn-notify

########################### Stage 0 — build ########################
ARG BUILD_IMAGE=golang:1.27.4
ARG BASE_IMAGE=alpine:3.20

FROM ${BUILD_IMAGE} AS builder

COPY ./server /go/src

ARG GOPROXY_URL="https://proxy.golang.org,direct"
ENV GOPROXY=${GOPROXY_URL}
RUN set -ex; \
    cd /go/src; \
    go version; \
    go mod download; \
    CGO_ENABLED=0 go build -ldflags "-s -w" -o ./bin/bkn-notify .

########################### Stage 1 — runtime ######################
FROM ${BASE_IMAGE} AS prod

ARG UID=1001
ARG GID=1001

RUN apk add --no-cache ca-certificates \
    && addgroup -g $GID -S bkn && adduser -u $UID -S bkn -G bkn

COPY --from=builder --chown=$UID:$GID /go/src/bin/bkn-notify /opt/bkn-notify/bkn-notify

WORKDIR /opt/bkn-notify
USER $UID

EXPOSE 8080

ENTRYPOINT ["./bkn-notify"]
