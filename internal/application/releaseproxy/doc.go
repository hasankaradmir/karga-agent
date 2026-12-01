// Package releaseproxy runs a release's proxy (ADR-0010): one Envoy per release, on the release's
// networks and the edge network, listening on every Service port and routing it to the backend alias
// of the container its workload runs as. The deployment executor decides when; this package knows
// how: the configuration, the container, its edge address, what it routes to, and its removal.
package releaseproxy
