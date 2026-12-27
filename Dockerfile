# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/bot ./cmd/bot

FROM alpine:3.20
# ca-certificates: HTTPS to api.telegram.org and the 1xbet gateways
RUN apk add --no-cache ca-certificates \
 && adduser -D -u 10001 app
USER app
WORKDIR /app
COPY --from=build /out/bot /app/bot
EXPOSE 8080
ENTRYPOINT ["/app/bot"]
