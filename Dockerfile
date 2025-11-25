FROM golang:1.24-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -o /leaderboard-server .

FROM alpine:latest

WORKDIR /app

COPY --from=builder /leaderboard-server .

COPY static ./static

EXPOSE 8080

CMD ["./leaderboard-server"]