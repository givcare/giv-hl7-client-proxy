# giv-hl7-client-proxy

A small TCP proxy that accepts plain MLLP locally and forwards traffic to an upstream MLLP endpoint over mutual TLS (mTLS).

## What `main.go` does

At startup, the program:

1. Parses CLI flags into runtime config.
2. Sets up structured logging (`slog`) with level/output controls.
3. Validates that required flags are present (`-listen`, `-upstream`, `-ca`, `-cert`, `-key`, `-servername`).
4. Loads the client certificate/key and CA bundle for upstream certificate validation.
5. Listens on the local `-listen` address.
6. For each incoming client connection:
   - Dials the upstream address with timeout.
   - Performs TLS handshake using mTLS.
   - Proxies bytes both directions until one side closes/errors.
7. Handles `SIGINT`/`SIGTERM` for graceful shutdown.

## CLI arguments

All options are passed as command-line flags.

| Flag | Default | Required | Description |
|---|---|---|---|
| `-listen` | `""` | Yes | Local TCP listen address for incoming plain MLLP clients. |
| `-upstream` | `""` | Yes | Upstream MLLP server address (`host:port`) reached over mTLS. |
| `-ca` | `""` | Yes | CA cert PEM file used to verify upstream server cert. |
| `-cert` | `""` | Yes | Client certificate PEM for mTLS client auth. |
| `-key` | `""` | Yes | Client private key PEM for mTLS client auth. |
| `-servername` | `""` | Yes | TLS SNI/hostname to verify against the upstream certificate. |
| `-dial-timeout` | `10` | No | Upstream dial timeout in seconds. |
| `-log-level` | `INFO` | No | Log level: `DEBUG`, `INFO`, `WARN`, or `ERROR`. |
| `-log-file` | `""` | No | Log output file path. If empty, logs go to stdout. |

## Usage

### Run Using the Binary

```bash
giv-client-proxy . \
  -listen=127.0.0.1:6660 \
  -upstream=giv-hl7-bridge-sdev.api.givhealthcare.com:3575 \
  -ca=./output/root-ca.pem \
  -cert=./output/sdev/client-ec384-fullchain.crt \
  -key=./output/sdev/client-ec384.key \
  -servername=giv-hl7-bridge-sdev.api.givhealthcare.com \
  -dial-timeout=10 \
  -log-level=INFO
```

### Build and run binary yourself

```bash
go build -o giv-client-proxy .
./giv-client-proxy \
  -listen=127.0.0.1:6660 \
  -upstream=host:port \
  -ca=./ca.pem \
  -cert=./client.crt \
  -key=./client.key \
  -servername=host
```

## Notes

- If TLS fails with hostname mismatch, check:
  - `-servername` value
  - SAN/CN values in the server certificate presented by the upstream endpoint.
- `-log-file` uses append mode and creates the file if missing.
