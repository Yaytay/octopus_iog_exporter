FROM gcr.io/distroless/static-debian13:nonroot

COPY octopus_iog_exporter /usr/local/bin/octopus_iog_exporter

EXPOSE 9862

# The image has no shell or curl: the exporter checks itself by calling its
# own /health endpoint. It uses the same OCTOPUS_LISTEN_ADDRESS as the server.
HEALTHCHECK --interval=30s --timeout=10s --start-period=30s --retries=3 \
  CMD ["/usr/local/bin/octopus_iog_exporter", "-health"]

ENTRYPOINT ["/usr/local/bin/octopus_iog_exporter"]
