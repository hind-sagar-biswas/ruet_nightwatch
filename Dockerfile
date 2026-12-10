FROM golang:1.26-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/nightwatch ./cmd/server

FROM alpine:3.21

RUN apk add --no-cache ca-certificates \
    && adduser -D -H -u 10001 appuser

COPY --from=builder /out/nightwatch /usr/local/bin/nightwatch

USER appuser
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/nightwatch"]
