# Keep the Go version in sync with mise.toml.
FROM golang:1.27.5-bookworm AS build
WORKDIR /src
COPY go.mod ./
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/agent-poke ./cmd/agent-poke

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends bash ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --uid 10001 --create-home --shell /bin/bash app \
    && install -d -o app -g app -m 0700 /data

ARG CLAUDE_VERSION=2.1.355
USER app
# pipefail makes a failed download fail the build.
SHELL ["/bin/bash", "-o", "pipefail", "-c"]
RUN curl -fsSL https://claude.ai/install.sh | bash -s -- "$CLAUDE_VERSION"

COPY --from=build /out/agent-poke /usr/local/bin/agent-poke

ENV PATH=/home/app/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    DISABLE_AUTOUPDATER=1 \
    LISTEN_ADDR=0.0.0.0:8080 \
    DATA_DIR=/data
WORKDIR /home/app
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=6s --retries=3 --start-period=5s CMD ["agent-poke", "healthcheck"]
ENTRYPOINT ["agent-poke"]
