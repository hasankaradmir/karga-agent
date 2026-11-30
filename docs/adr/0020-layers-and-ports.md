# ADR-0020: Layers, a domain and ports for every file

**Status:** accepted

**Decision:** karga-server is layered domain, application, adapters, composition root, and the
layers are a rule, not a convention. The domain (`internal/domain`: `release`, `planning`,
`hostgateway`, `mounts`, `fault`) is plain Go over `karga-sdk/resource`, the language the SDK
publishes and the server shares: it imports no port, use case, adapter or file helper. The
application (`internal/application`) holds the use cases and reaches everything outside the process
through ports, the files under `KARGA_HOME` included: the state key (`KeyStore`), the releases'
files (`ReleaseFiles`), the gateway's files and settings revisions (`GatewayFiles`,
`GatewaySettings`) and the volumes' (`VolumeFiles`), implemented by `adapters/homefs`. Adapters
live in `internal/adapters`, the API on the socket (`socketapi`) among them; `internal/bootstrap` wires
them. The layout is by layer, then by context; the contexts are the release lifecycle, planning, the
host gateway and volumes.

**Reason:** The rules that matter most (what a plan does, which addresses a gateway change opens,
when a repair gives up, what a restore stops) are tested without a runtime, a state or a disk, and
read in one place. A file is reached in one way, so a crash-safe write, a mode or a layout change is
made once. `depguard` keeps the imports in order and `forbidigo` keeps file calls out of the
application; review need not.

**Consequences:** A use case that needs a new file asks its port for it, and the port grows a method
(homefs implements it). Layer first rather than context first keeps the shared ports and the
dependencies between contexts simple; a context's domain and use cases are two directories apart.
The CLI is a driving adapter of its own (commands, and their output in `internal/output`); the SDK is
the published language, the contract and the package engine, and has no layers.
