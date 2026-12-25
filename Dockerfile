# ---- build ----
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/onvif-proxy ./cmd/onvif-proxy

# ---- runtime ----
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
ARG UID=10001
ARG GID=10001
RUN apk add --no-cache ffmpeg tzdata ca-certificates \
    && addgroup -S -g "${GID}" onvif-proxy \
    && adduser -S -D -H -u "${UID}" -G onvif-proxy onvif-proxy \
    && mkdir -p /config \
    && chown onvif-proxy:onvif-proxy /config
COPY --from=build /out/onvif-proxy /usr/local/bin/onvif-proxy
VOLUME /config
EXPOSE 8080
USER onvif-proxy:onvif-proxy
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD ["sh", "-ec", "kill -0 1"]
ENTRYPOINT ["onvif-proxy", "-config", "/config/config.yaml"]
