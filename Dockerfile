FROM golang:1.27-bookworm AS builder

WORKDIR /app

RUN apt-get update && apt-get install -y --no-install-recommends build-essential git && rm -rf /var/lib/apt/lists/*

COPY go.mod go.sum ./

RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown

RUN CGO_ENABLED=1 GOOS=linux go build -buildvcs=false -ldflags="-s -w -X 'main.Version=${VERSION}' -X 'main.Commit=${COMMIT}' -X 'main.BuildDate=${BUILD_DATE}'" -o ./CLIProxyAPI ./cmd/server/

FROM debian:bookworm AS server

RUN apt-get update && apt-get install -y --no-install-recommends tzdata ca-certificates && rm -rf /var/lib/apt/lists/*

RUN mkdir /CLIProxyAPI

COPY --from=builder ./app/CLIProxyAPI /CLIProxyAPI/CLIProxyAPI

COPY config.example.yaml /CLIProxyAPI/config.example.yaml

WORKDIR /CLIProxyAPI

EXPOSE 8317

ENV TZ=Asia/Shanghai

RUN cp /usr/share/zoneinfo/${TZ} /etc/localtime && echo "${TZ}" > /etc/timezone

CMD ["./CLIProxyAPI"]

# Local assembly only: BuildKit skips these stages for the default target.
# The release kit uses these same stages on top of the published server digest.
FROM server AS magpie-runtime
WORKDIR /runtime
RUN apt-get update && apt-get install -y --no-install-recommends python3
COPY packaging/magpie/install-bun.py packaging/magpie/bun-lock.json ./
RUN python3 -I install-bun.py

FROM server AS magpie
COPY --from=magpie-runtime /runtime/bun /usr/local/bin/bun
COPY --from=magpie-runtime /runtime/BUN-LICENSE.txt /usr/local/share/doc/bun/BUN-LICENSE.txt
ENV CLIPROXY_MAGPIE_BUN=/usr/local/bin/bun \
    CLIPROXY_MAGPIE_ROOT=/var/lib/cliproxy/magpie
RUN install -d -m 0700 "$CLIPROXY_MAGPIE_ROOT"
VOLUME ["/var/lib/cliproxy/magpie"]

FROM server AS standard
