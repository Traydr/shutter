# Shutter Control: one static Go binary and a certificate store. Built from the
# repository root, which is Railway's build context.
FROM golang:1.27-trixie AS build
WORKDIR /src
COPY apps/go/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/control ./cmd/control

FROM debian:trixie-slim
# Control runs no media tool. It needs certificates for every HTTPS call it
# makes (the Media Store, Cloudflare, the log export, a resolver test), and a
# shell is kept so a command Railway wraps in one still starts.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --create-home --home-dir /home/shutter shutter
COPY --from=build /out/control /usr/local/bin/control
USER shutter
ENV HOME=/home/shutter
# The image serves by default. Its other commands (`migrate`, `import-spaces`,
# `check`, `predeploy`) are run by naming the binary: `control check`. This is
# CMD and not ENTRYPOINT so that a command a platform passes, such as Railway's
# `/usr/local/bin/control predeploy`, runs as written whether the platform
# replaces the entrypoint or appends arguments to it.
CMD ["/usr/local/bin/control"]
