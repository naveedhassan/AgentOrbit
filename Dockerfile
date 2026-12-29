FROM node:20-alpine AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM golang:latest AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /web/dist ./web/dist
RUN CGO_ENABLED=0 go build -o /bin/orchestrator ./cmd/orchestrator

FROM alpine:3.20
RUN apk add --no-cache docker-cli ca-certificates tzdata
COPY --from=builder /bin/orchestrator /bin/orchestrator
ENTRYPOINT ["/bin/orchestrator"]
