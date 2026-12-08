# The PDF Executor: one static Go binary beside poppler and ffmpeg. Built from
# the repository root, which is Railway's build context.
FROM golang:1.27-trixie AS build
WORKDIR /src
COPY apps/executor-go/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/executor ./cmd/executor-pdf

FROM debian:trixie-slim
# Recommended packages would add Mesa, GTK, and systemd to ffmpeg. Skipping them
# also skips ca-certificates, which every HTTPS read and Media Store write
# needs, and poppler-data, which poppler needs to render CJK text.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates ffmpeg poppler-data poppler-utils \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --create-home --home-dir /home/shutter shutter
COPY --from=build /out/executor /usr/local/bin/executor
USER shutter
ENV HOME=/home/shutter
ENTRYPOINT ["/usr/local/bin/executor"]
