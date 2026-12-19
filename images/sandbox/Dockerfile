FROM debian:bookworm-slim

# gosu is a static binary; it joins the toolbox (/opt/agentorbit) below.
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates curl git ripgrep jq unzip bash gosu \
    && rm -rf /var/lib/apt/lists/* \
    && adduser --disabled-password --gecos "" agent

# /workspace is the mount point of the per-execution working tree; owned by
# agent so an unmounted run (or a fresh named volume) is writable too.
RUN mkdir -p /workspace && chown agent:agent /workspace

USER agent
WORKDIR /home/agent

# Pinned: the opencode.ai installer now ships OpenCode 2.x, which has no
# `opencode web` and a different API. The orchestrator speaks the 1.x API.
# Checksums are sha256 of the npm tarballs (cross-checked against the
# registry's dist.integrity); bump them together with the version.
ARG OPENCODE_VERSION=1.19.6
ARG OPENCODE_SHA256_X64=378f7ba827c63e61390e35b9b26336c56b202bfe71a531cd10b488da771321ff
ARG OPENCODE_SHA256_ARM64=a5931cbf47a2ddd72b966e2e46b7752902026f54d088736337a524ee198232e3
RUN set -eux; \
    arch="$(dpkg --print-architecture | sed 's/amd64/x64/')"; \
    case "$arch" in \
      x64) sum="$OPENCODE_SHA256_X64" ;; \
      arm64) sum="$OPENCODE_SHA256_ARM64" ;; \
      *) echo "unsupported architecture: $arch" >&2; exit 1 ;; \
    esac; \
    mkdir -p /home/agent/.opencode/bin /tmp/oc; \
    curl -fsSL -o /tmp/oc.tgz "https://registry.npmjs.org/opencode-linux-${arch}/-/opencode-linux-${arch}-${OPENCODE_VERSION}.tgz"; \
    echo "${sum}  /tmp/oc.tgz" | sha256sum -c -; \
    tar -xzf /tmp/oc.tgz -C /tmp/oc; \
    rm -f /tmp/oc.tgz; \
    mv /tmp/oc/package/bin/opencode /home/agent/.opencode/bin/opencode; \
    rm -rf /tmp/oc; \
    /home/agent/.opencode/bin/opencode --version

RUN mkdir -p /home/agent/.config/opencode /home/agent/.opencode/skills /home/agent/output /home/agent/.local/state /home/agent/.local/share /home/agent/.templates

COPY --chown=agent:agent images/sandbox/opencode.json /home/agent/.config/opencode/opencode.json
COPY --chown=agent:agent templates/. /home/agent/.templates/
COPY --chown=agent:agent images/sandbox/entrypoint.sh /entrypoint.sh

# The toolbox: what a runner image (any glibc image with bash and git) needs
# to run the agent, copied into the toolbox volume (make toolbox, or by the
# orchestrator at first use) and mounted read-only at /opt/agentorbit.
# opencode lives here and is linked from the agent's home; jq is the static
# release build so it runs on any glibc image.
USER root
ARG JQ_VERSION=1.7.1
ARG JQ_SHA256_AMD64=5942c9b0934e510ee61eb3e30273f1b3fe2590df93933a93d7c58b81d19c8ff5
ARG JQ_SHA256_ARM64=4dd2d8a0661df0b22f1bb9a1f9830f06b6f3b8f7d91211a1ef5d7c4f06a8b4a5
RUN set -eux; \
    mkdir -p /opt/agentorbit/bin; \
    mv /home/agent/.opencode/bin/opencode /opt/agentorbit/bin/opencode; \
    ln -s /opt/agentorbit/bin/opencode /home/agent/.opencode/bin/opencode; \
    cp /usr/sbin/gosu /opt/agentorbit/bin/gosu; \
    arch="$(dpkg --print-architecture)"; \
    case "$arch" in \
      amd64) sum="$JQ_SHA256_AMD64" ;; \
      arm64) sum="$JQ_SHA256_ARM64" ;; \
      *) echo "unsupported architecture: $arch" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /tmp/jq "https://github.com/jqlang/jq/releases/download/jq-${JQ_VERSION}/jq-linux-${arch}"; \
    echo "${sum}  /tmp/jq" | sha256sum -c -; \
    mv /tmp/jq /opt/agentorbit/bin/jq; \
    chmod 0755 /opt/agentorbit/bin/*; \
    cp /entrypoint.sh /opt/agentorbit/entrypoint.sh; \
    chmod 0755 /entrypoint.sh /opt/agentorbit/entrypoint.sh
USER agent

EXPOSE 4096

ENTRYPOINT ["/entrypoint.sh"]
