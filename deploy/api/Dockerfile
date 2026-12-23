# The data API, and nothing else. scripts/start-data-api.sh builds it.
FROM scratch
COPY gc-database /gc-database
USER 65534:65534
ENTRYPOINT ["/gc-database"]
CMD ["serve", "--config", "/config/api.json"]
