//go:build !linux

package socketapi

import "net"

// peerUser is only known on Linux (SO_PEERCRED), where karga-agent runs.
func peerUser(net.Conn) string { return unknownPeer }
