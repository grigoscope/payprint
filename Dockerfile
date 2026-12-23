# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/payprint ./cmd/payprint \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/demo ./cmd/demo \
 && mkdir -p /out/data

# distroless: CA certificates for HTTPS to testnet RPC/friendbot, no shell, non-root.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/payprint /out/demo /usr/local/bin/
# Mount a volume at /data to keep jobs and the operator key (docker-compose.yml
# does). No VOLUME instruction: hosts such as Railway refuse it and attach
# their own volumes. A named volume takes this directory's owner on first mount.
COPY --from=build --chown=65532:65532 /out/data /data
ENV PAYPRINT_ADDR=:8080 PAYPRINT_DB=/data/payprint.db
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/payprint"]
