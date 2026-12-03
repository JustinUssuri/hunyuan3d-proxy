FROM golang:1.26-alpine AS builder
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /out/hunyuan3d-proxy .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates curl
WORKDIR /app
COPY --from=builder /out/hunyuan3d-proxy /app/hunyuan3d-proxy
COPY web ./web
RUN mkdir -p /app/data
ENV HOST=0.0.0.0
ENV PORT=8812
ENV DATA_DIR=/app/data
ENV UPSTREAM=https://3d.hunyuan.tencent.com
EXPOSE 8812
CMD ["/app/hunyuan3d-proxy"]
