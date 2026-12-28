FROM golang:1.24-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /out/davault ./cmd/davault

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /out/davault /usr/local/bin/davault
VOLUME ["/data"]
EXPOSE 8080
ENV DAVAULT_DATA_DIR=/data
ENV DAVAULT_LISTEN=:8080
ENTRYPOINT ["/usr/local/bin/davault"]
