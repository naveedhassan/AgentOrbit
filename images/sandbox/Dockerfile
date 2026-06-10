FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates curl git ripgrep jq unzip bash \
    && rm -rf /var/lib/apt/lists/* \
    && adduser --disabled-password --gecos "" agent

USER agent
WORKDIR /home/agent

RUN curl -fsSL https://opencode.ai/install | bash /dev/stdin

RUN mkdir -p /home/agent/.config/opencode /home/agent/.opencode/skills /home/agent/output /home/agent/.local/state /home/agent/.local/share /home/agent/.templates

COPY --chown=agent:agent images/sandbox/opencode.json /home/agent/.config/opencode/opencode.json
COPY --chown=agent:agent templates/. /home/agent/.templates/
COPY --chown=agent:agent images/sandbox/entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh

EXPOSE 4096

ENTRYPOINT ["/entrypoint.sh"]
