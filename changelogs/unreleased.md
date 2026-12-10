# Unreleased

## Features

- **Authentication and TLS for NATS** ([#1497](https://github.com/Tochemey/goakt/issues/1497)). The NATS discovery provider and the NATS control plane can connect to a secured NATS server. Both `Config` types have the new optional fields `TLS`, `CredentialsFile`, `NKeySeedFile`, `Username`, `Password` and `Token`. `TLS` takes a private CA and a client certificate. Only one kind of credential can be set, and not along with credentials in the server URL. Existing configurations connect as before.
  - The discovery provider accepts `tls://` addresses.
  - The discovery provider logs a warning when it loses the connection to the NATS server, and an error when the connection closes for good, for example after the server rejected an expired credential. Set a logger with `nats.WithLogger` to see them.

## Fixes

- **A malformed NATS server address no longer panics** ([#1497](https://github.com/Tochemey/goakt/issues/1497)). The discovery provider returns an error for an address without a scheme, such as `nats-server:4222`.
- **NATS address errors no longer contain credentials** ([#1497](https://github.com/Tochemey/goakt/issues/1497)). The discovery provider masks them in the address it rejects, and neither integration quotes a server URL that cannot be parsed.

## Behavior Changes

- **The etcd configurations reject settings that silently weaken the connection.** This applies to the etcd discovery provider and the etcd control plane.
  - A configuration that sets `TLS` or has an `https://` endpoint is rejected when the etcd client would connect in plain text. The client takes the transport of all its connections from the first endpoint, so an `http://` one there, or one without a scheme when `TLS` is not set, sent everything in plain text. Change the first endpoint to `https://`, or remove `TLS` and `https://` if the servers do not use TLS.
  - `Username` and `Password` must be set together. The etcd client ignored one set without the other and connected without authentication.
- **GoAkt now requires Go 1.27.** The minimum version declared in `go.mod` goes from 1.26.0 to 1.27.0, because the upgraded indirect module `github.com/nats-io/nkeys` v0.5.0 requires it. Upgrade your Go toolchain before you upgrade GoAkt.
