# ADR-0014: what karga-sdk holds, and how the API changes

**Status:** accepted; replaces the package list and the compatibility part of ADR-0013.

**Decision:** karga-sdk holds only the contract between the CLI and the server:

- **The package format:** the resource model (`resource`), and loading, linting and rendering
  packages (`packages`; `karga create` writes a new one in the CLI). The CLI renders offline (`lint`, `template`, `show`); the server
  renders what it deploys. Both must agree, so the code is shared.
- **The API** (`api`): the request and result types, the `Backend` interface, the unix socket
  client and the HTTP handler (`api/server`). Each request type carries only what its endpoints
  read and has a `Validate` method; the
  handler checks every request (release names included) before the backend sees it, so the
  server's checks of names do not depend on each operation remembering them.

Code both happen to need (a logger, file helpers, plan display) is not a reason to put it in the
SDK: each repository keeps its own. The server has its own request, result, plan and state types;
only `internal/adapters/socketapi` knows the API and maps between them (`depguard` forbids
`karga-sdk/api` in `internal/application`, `internal/ports` and `internal/domain`).

**Versions:** none until the first release (D50). The API had a `Major.Minor` version (a
`Karga-Api` header, a `/v1/server/version` endpoint and `/v1` paths); with no users yet it was
removed.

- A client and a server work together when they are built with the same karga-sdk.
- Paths are `/<noun>/<verb>` (`/release/install`, `/gateway/get`, `/volume/backup`), each verb the
  CLI command's.
- A server refuses a request with a field or an endpoint it does not know as incompatible ("build
  karga and karga-agent with the same karga-sdk"), instead of ignoring it: a CLI never has an
  option silently dropped. A client ignores result fields it does not know.

**Errors:** the server sends an error kind with every error: not found, conflict, invalid,
incompatible. Streamed responses (logs, backups, exec) keep the kind too. The CLI maps them to exit codes: 1 other failure, 2 usage (and invalid
requests), 3 server unavailable or incompatible, 4 not found, 5 conflict, 6 `status` unhealthy, 7
the CLI stopped waiting (Ctrl-C) for an operation that goes on. Scripts may rely on the codes and on
the shapes of `-o json` and `-o yaml` (the API's views), which only grow until the first release defines versions (D50).

**Reason:** an SDK that collects whatever is shared couples the CLI and the server through
internals and makes every refactor an SDK release. Keeping it to the wire and the package format
makes its surface the compatibility promise, and lets the server change its own model freely.

**Consequences:** the server maps every request and result (`backend.go`); adding an API field
means an SDK change, then the mapping. A newer CLI against an older server fails loudly for new
options until the server is upgraded.
