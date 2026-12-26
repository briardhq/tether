//go:build !linux

package server

import (
	"log"
	"syscall"
)

// bindTo restricts nothing here and says so: Windows has no way to tie a listener to an
// interface. The advert still keeps to the one that was named.
func bindTo(iface string) func(network, address string, c syscall.RawConn) error {
	log.Printf("server: this platform cannot limit connections to %q; only the advert is limited to it, "+
		"and \"allow\" in the config is what limits who connects", iface)
	return nil
}
