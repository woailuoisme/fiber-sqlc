FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine3.24 AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
  go mod download

COPY . .

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown

RUN --mount=type=cache,target=/go/pkg/mod \
  --mount=type=cache,target=/root/.cache/go-build \
  CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
  -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE} -X main.builtBy=docker" \
  -o /out/cfiber ./cmd/api

FROM alpine:3.24

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /app

COPY --from=builder /out/cfiber /app/cfiber

RUN addgroup -g 10001 -S app \
  && adduser -u 10001 -S -G app -H -s /sbin/nologin app \
  && mkdir -p /app/storage/logs \
  /app/storage/app/uploads \
  /app/storage/cache \
  && chown -R 10001:10001 /app

ENV APP_ENV=production \
  APP_PORT=3300 \
  APP_HOST=0.0.0.0 \
  TZ=Asia/Shanghai

EXPOSE 3300

USER 10001:10001

ENTRYPOINT ["/app/cfiber"]
CMD ["serve"]
