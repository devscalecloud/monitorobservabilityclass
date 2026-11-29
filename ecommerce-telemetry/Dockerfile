FROM golang:1.24-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ecommerce .

FROM alpine:3.20

WORKDIR /app
RUN addgroup -S -g 10001 app && adduser -S -u 10001 -G app app

COPY --from=builder /out/ecommerce /app/ecommerce
COPY templates /app/templates

ENV PORT=8080
EXPOSE 8080

USER 10001

CMD ["./ecommerce"]
