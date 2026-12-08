# Checks the Go Executors beside the media tools their images ship:
# `pnpm test:go`, from the repository root. The checks run as build steps, so an
# unchanged tree is a cache hit.
FROM golang:1.27-trixie
RUN apt-get update \
 && apt-get install -y --no-install-recommends ffmpeg poppler-data poppler-utils \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY apps/executor-go/ ./
# Without this, a test that needs ffmpeg or poppler skips when the tool is missing.
ENV SHUTTER_REQUIRE_MEDIA_TOOLS=1
RUN unformatted="$(gofmt -l .)"; test -z "$unformatted" || { echo "gofmt would change: $unformatted"; exit 1; }
RUN go vet ./...
RUN go test -race ./...
