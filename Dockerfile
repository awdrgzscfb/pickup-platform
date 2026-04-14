FROM golang:1.24-alpine AS builder
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN go mod tidy && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /out/pickup-server ./cmd/server

FROM alpine:3.20
RUN adduser -D -u 10001 appuser
WORKDIR /app
COPY --from=builder /out/pickup-server /app/pickup-server
COPY templates /app/templates
COPY static /app/static
RUN mkdir -p /app/data/packages && chown -R appuser:appuser /app
USER appuser
EXPOSE 8080
ENV APP_ADDR=:8080
ENV DATA_DIR=/app/data
CMD ["/app/pickup-server"]
