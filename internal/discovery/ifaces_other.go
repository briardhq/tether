//go:build !linux

package discovery

import "net"

// libraryFollowsNetwork is false here: the library says it is "unable to wait for link updates"
// off Linux, so Run does it (see keepCurrent).
const libraryFollowsNetwork = false

// registerOn is the interfaces the advert is registered at: the multicast-capable ones that
// are not loopback, as they are when a responder is opened. The loopback interface has to be
// named out, because on Windows and macOS it is multicast-capable and the library's default
// would announce its addresses (see advertisable).
func registerOn() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	return advertisable(ifaces)
}
