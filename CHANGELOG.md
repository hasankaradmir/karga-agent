# Changelog

All notable changes are listed here, newest first ([Keep a Changelog](https://keepachangelog.com)).
There are no releases or versions until the first release (D50); changes go under Unreleased.
The history before it is in git.

## [Unreleased]

karga-agent before its first release: the per-host server of karga (D49).

- **Releases:** install, upgrade, rollback and uninstall of packages rendered with karga-sdk; every
  change is an immutable revision; plans with `recreate` and `replace` strategies; dry runs. A workload
  that does not get ready is named in the error, not the workload that waited for it.
  `--reuse-values` names every writeOnly value it needs again at once.
- **Repairs:** a reconciler keeps every release as declared (removed, stopped, unhealthy or
  hand-changed containers), with back-off, give-up and pause/resume. Each missing resource backs
  off on its own: a workload removed right after another was recreated is recreated at once.
- **Networking:** nothing a package runs publishes a port; a release proxy per release and a host
  gateway (Envoy) whose listeners are set by gateway documents with history and rollback.
  Release networks get a `/24` of `--release-subnets` (default `10.214.0.0/16`), which packages
  read as `.Host.ReleaseSubnets` to trust their release proxy (D51).
- **Volumes:** backups and restores with restore points and undo.
- **State and operations:** YAML files under `KARGA_HOME`, written crash-safe; an operation per
  file with its user (from the socket's peer credentials); operations a stop interrupted are
  finished or undone at start; secret values masked in logs and records.
- **The API** of karga-sdk on a local unix socket, without a version: build karga and karga-agent
  with the same karga-sdk.
- **Install:** `make dist` and `scripts/install.sh` (checksums, a `karga` system user, the
  `karga-agent` systemd unit).
- **Code layout:** domain, application, ports and adapters (ADR-0020); the release service's use
  cases hold only what they use; secret material is kept in one package
  (`application/secrets`); repairs, recovery and the deploy steps they share have their own packages, and so does the
  release proxy. What the proxies and probes need of the machine is `application/platform`; there is
  no "host" in the code's names any more (`domain/gateway`, `adapters/netprobe`, `ports.NetProbe`).
  The address pools' rules are pure functions in `domain/addressing`.
  Progress events are one type in `application/progress`, shared by deployments and volumes.
  The health check rules are `domain/health`; waiting for and checking workloads is
  `application/readiness`, which status and repairs use without the deployment executor.
  The edge network is `application/edge`; the gateway lock is `journal.LockGateway`.
  Who may claim a gateway listener, route or certificate is a domain rule (`gateway.Claims`).
  Volume backups and restores are separate use cases (`application/backups`, `application/restores`),
  sharing `application/mounting`.
  `golangci-lint` keeps functions small: cognitive complexity 20, nesting 6, 70 lines or 45 statements.
  Which files a Config or Secret gives is `domain/materials`; writing and reading them is
  `application/materials`, and the file adapter no longer knows resource kinds.
