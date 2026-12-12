# Image of hardness-mcp, built by goreleaser from the binaries it already
# built: see .goreleaser.yaml. The binary embeds the WebAssembly module and
# needs nothing else.
#
#   docker run -i --rm ghcr.io/bornholm/hardness-mcp                  one session on stdio
#   docker run -i --rm ghcr.io/bornholm/hardness-mcp -policy /etc/hardness/restrictive.json
#   docker run --rm -p 8080:8080 -e HARDNESS_MCP_TOKEN=... \
#     ghcr.io/bornholm/hardness-mcp -http 0.0.0.0:8080                sessions over HTTP
FROM scratch
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/hardness-mcp /hardness-mcp
COPY mcp/policies/ /etc/hardness/
USER 65532:65532
ENTRYPOINT ["/hardness-mcp"]
