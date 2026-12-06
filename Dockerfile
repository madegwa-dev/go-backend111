# ---- build stage ----
FROM golang:1.22-alpine AS build
WORKDIR /app

COPY go.mod ./
COPY main.go index.html ./

RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /fpl-api .

# ---- runtime stage ----
FROM alpine:3.20

# CA certificates are needed to call the HTTPS FPL API
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 appuser
USER appuser

COPY --from=build /fpl-api /fpl-api

EXPOSE 8080
ENTRYPOINT ["/fpl-api"]