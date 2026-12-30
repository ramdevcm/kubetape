# Changelog

All notable changes are documented here. Format: [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Versioning: [SemVer](https://semver.org/) (see [RELEASING.md](RELEASING.md)).

## [Unreleased]

### Fixed
- Capture correctness: every lost byte is now detectable. The kernel program keeps a per-connection stream offset and per-CPU drop counters; the agent resets a connection's parser on a gap instead of pairing later responses with the wrong requests.
- Sends are captured at syscall exit with the returned byte count, so short writes and EAGAIN retries no longer duplicate bytes. `MSG_PEEK` receives are skipped.
- The agent no longer captures its own hub traffic, and only real sockets are captured (not pipes, files or log output). IPv4-mapped IPv6 sockets resolve their address in the kernel.
- The ring-buffer reader no longer blocks on the network: events go through a bounded queue and are posted in batches (`POST /ingest` now also accepts a JSON array). Overflow is counted, not blocking.
- Idle connection state is swept after 5 minutes.

### Added
- Agent metrics (kernel drops by reason, stream resets, send counters) at `KUBETAPE_METRICS_ADDR` / Helm `agent.metricsAddr`.
- CI loads every BPF program through the kernel verifier on 5.10 to 7.2.
- eBPF L7 (HTTP/1.1) capture agent, hub with journeys by header, replay with response diff, tagged-only forwarding, optional ClickHouse storage, Helm chart.
- Journey headers accept an optional value prefix (`name=prefix`).
