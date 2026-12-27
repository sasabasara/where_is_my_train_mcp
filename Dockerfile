FROM golang:1.27-alpine AS build

WORKDIR /src

# Download modules first, so this layer is cached until go.mod changes
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/server .

FROM alpine:3

# TLS roots for the MTA and data.ny.gov requests
RUN apk add --no-cache ca-certificates \
    && adduser -D -H app \
    && mkdir -p /app/cache \
    && chown -R app:app /app

# The server keeps its disk cache in ./cache
WORKDIR /app
COPY --from=build /out/server /usr/local/bin/server

USER app

CMD ["server"]
