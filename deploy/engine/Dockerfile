# syntax=docker/dockerfile:1
# PostgreSQL with pgBackRest for GoreeCloud Database. Linux x86-64 only.
FROM postgres:18.7-bookworm@sha256:e742a2668255221388004f3a42b6150a2103f5054ab3a4a93ae9e4f01e551c35

# The PostgreSQL project's package archive keeps every version, so this pin
# stays available. Versions before 2.59.3 could create weak encryption keys.
ADD --checksum=sha256:37f2297931b2f02f5fbeb7edf1c746aa1d487c26494fc7272ffd5daa3f077fc5 \
    https://apt-archive.postgresql.org/pub/repos/apt/pool/main/p/pgbackrest/pgbackrest_2.60.2-1.pgdg12+1_amd64.deb \
    /tmp/pgbackrest.deb
RUN apt-get update \
 && apt-get install -y --no-install-recommends /tmp/pgbackrest.deb \
 && install -d -m 0755 /etc/pgbackrest \
 && rm -rf /tmp/pgbackrest.deb /var/lib/apt/lists/* /etc/pgbackrest.conf /var/lib/pgbackrest /var/log/pgbackrest

COPY --chmod=0644 pgbackrest.conf /etc/pgbackrest/pgbackrest.conf
COPY --chmod=0755 gc-recovery /usr/local/bin/gc-recovery

# Secrets are mounted at run time and are never part of the image.
ENV PGBACKREST_CONFIG_INCLUDE_PATH=/run/secrets/pgbackrest.d PGPASSFILE=/run/secrets/backup.pgpass
