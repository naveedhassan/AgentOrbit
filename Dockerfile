FROM golang:latest AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /bin/orchestrator ./cmd/orchestrator

FROM alpine:3.20
RUN apk add --no-cache docker-cli ca-certificates tzdata
COPY --from=builder /bin/orchestrator /bin/orchestrator
ENTRYPOINT ["/bin/orchestrator"]
