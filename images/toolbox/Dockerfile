# The toolbox fills the agentorbit_toolbox volume, mounted read-only at
# /opt/agentorbit in containers of runner images (factory runners with their
# own dockerImage): opencode, a static jq, gosu and the shared entrypoint.
# It is built from the sandbox image so both always carry the same versions.
#
#   make sandbox-image toolbox
#   docker run --rm -v agentorbit_toolbox:/out af-toolbox:latest
FROM af-sandbox:latest
USER root
ENTRYPOINT ["sh", "-c", "rm -rf /out/* && cp -a /opt/agentorbit/. /out/ && echo toolbox: filled /out"]
