FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /qbit-courier ./cmd/qbit-courier

FROM ghcr.io/linuxserver/baseimage-alpine:3.24
COPY --from=build /qbit-courier /app/qbit-courier/qbit-courier
COPY config.example.toml /defaults/config.toml
COPY root/ /
# 经 SMB 等方式拷贝源码可能丢失可执行权限
RUN chmod +x /etc/s6-overlay/s6-rc.d/*qbit-courier*/run
VOLUME /config
