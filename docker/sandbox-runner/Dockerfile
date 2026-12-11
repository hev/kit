# syntax=docker/dockerfile:1
FROM golang:1.26.0-bookworm AS build
ARG TARGETARCH
ARG TARGETOS
RUN test "$TARGETARCH" = amd64 && test "$TARGETOS" = linux
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o /out/hev ./cmd/hev

FROM debian:bookworm-slim AS firecracker
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*
# Pin the archive itself, rather than trusting a checksum fetched alongside it.
RUN curl --fail --location --connect-timeout 10 --max-time 120 \
      https://github.com/firecracker-microvm/firecracker/releases/download/v1.11.0/firecracker-v1.11.0-x86_64.tgz -o /tmp/firecracker.tgz \
    && echo '38ad6fb34273b2fa616956237b15ea6e064cf21336b0d990d5de347b35b9328b  /tmp/firecracker.tgz' | sha256sum -c - \
    && tar --no-same-owner -xzf /tmp/firecracker.tgz -C /tmp \
    && install -m 0755 /tmp/release-v1.11.0-x86_64/firecracker-v1.11.0-x86_64 /usr/local/bin/firecracker

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates iproute2 iptables util-linux git tmux python3 openssh-client \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /scratch /etc/kit && chmod 700 /scratch
COPY --from=build /out/hev /usr/local/bin/hev
COPY --from=firecracker /usr/local/bin/firecracker /usr/local/bin/firecracker
COPY docker/sandbox-runner/config.toml /etc/kit/config.toml
ENV TMPDIR=/scratch
EXPOSE 8080
STOPSIGNAL SIGTERM
# Exec form: hev is PID 1, including when runner.yaml overrides command/args.
ENTRYPOINT ["hev"]
CMD ["daemon", "--config", "/etc/kit/config.toml"]
