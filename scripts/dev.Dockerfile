# Disposable machine for privileged tests. See scripts/dev-test.sh.
FROM golang:1.27
RUN apt-get update && apt-get install -y --no-install-recommends nftables git iproute2 && rm -rf /var/lib/apt/lists/*
