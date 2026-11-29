FROM golang:1.24-alpine AS builder

WORKDIR /src

COPY go.mod main.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/k8secommerce .

FROM alpine:3.20

WORKDIR /app
RUN addgroup -S -g 10001 app && adduser -S -u 10001 -G app app

COPY --from=builder /out/k8secommerce /app/k8secommerce
COPY templates /app/templates

ENV PORT=8080
EXPOSE 8080

USER 10001

CMD ["./k8secommerce"]
