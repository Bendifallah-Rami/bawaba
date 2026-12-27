# Build with the Go tools, then copy only the programs into a small image.
FROM golang:1.27.5-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOBIN=/out

# goose runs the migrations. The tags leave out databases we do not use.
RUN go install -tags "no_clickhouse no_libsql no_mssql no_mysql no_sqlite3 no_vertica no_ydb" \
    github.com/pressly/goose/v3/cmd/goose@v3.30.2

# Dependencies first: Docker downloads them again only if go.mod changes.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go install ./cmd/...

FROM alpine:3.23
RUN apk add --no-cache ca-certificates && adduser -D bawaba
COPY --from=build /out/ /usr/local/bin/
COPY migrations /migrations
USER bawaba
CMD ["gateway"]
