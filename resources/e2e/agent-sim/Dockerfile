# An OTLP sender for the collector to receive from: curl and a shell, nothing
# else. See ../README.md.

FROM alpine:3.22

# coreutils for GNU date: the generator needs `date -u -d @<epoch>` to stamp a
# backfill batch, and busybox date's support for that is not something to bet
# the harness on.
RUN apk add --no-cache curl coreutils

WORKDIR /sim
COPY gen-report.sh loop.sh ./
RUN chmod +x gen-report.sh loop.sh

ENTRYPOINT ["./loop.sh"]
