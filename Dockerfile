FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY . .
RUN go build -o /server .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
    chromium ca-certificates fonts-liberation && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=build /server /app/server
COPY static /app/static
ENV CHROME_PATH=/usr/bin/chromium
ENV MEDIA_DIR=/data/mediastorage
CMD ["/app/server"]