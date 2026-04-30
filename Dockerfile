# ── Build stage ──────────────────────────────────────────────────────────────
FROM golang:1.24-alpine AS builder

WORKDIR /app

# Cache dependency downloads separately from source
COPY go.mod go.sum ./
RUN go mod download

# Copy source and build both binaries
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /bin/spreadsheet-llm-encode    ./cmd/spreadsheet-llm-encode
RUN CGO_ENABLED=0 GOOS=linux go build -o /bin/spreadsheet-llm-server    ./cmd/spreadsheet-llm-server

# ── Runtime stage ─────────────────────────────────────────────────────────────
FROM alpine:3.21

# ca-certificates needed for any outbound TLS calls
RUN apk add --no-cache ca-certificates

COPY --from=builder /bin/spreadsheet-llm-encode  /usr/local/bin/spreadsheet-llm-encode
COPY --from=builder /bin/spreadsheet-llm-server  /usr/local/bin/spreadsheet-llm-server

EXPOSE 8080

# Default: run the HTTP server; override with `docker run … spreadsheet-llm-encode`
ENTRYPOINT ["spreadsheet-llm-server"]
CMD ["-addr", ":8080"]
