# The dummy MCP server of the end-to-end tests. Build context: the e2e
# directory. scripts/up.sh builds the static binary first (build/dummymcp), so
# that the image needs no base image and no registry besides the two under
# test.
FROM scratch
COPY build/dummymcp /dummymcp
EXPOSE 9000 9001
USER 65532:65532
ENTRYPOINT ["/dummymcp"]
