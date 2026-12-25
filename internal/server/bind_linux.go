//go:build linux

package server

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// bindTo ties the listening socket to one network interface, so the kernel refuses a connection
// that arrives on any other — including one to an address the interface holds, which a machine
// answers on every interface it has. Accepted connections inherit it.
//
// The kernel resolves the name to the interface that carries it now and never again: one that is
// removed and created anew under the same name leaves this socket listening on nothing, which is
// why whoever asked for the interface has to watch it.
//
// Kernels before 5.7 ask for CAP_NET_RAW, which a system service has and a user one does not.
func bindTo(iface string) func(network, address string, c syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		var bindErr error
		if err := c.Control(func(fd uintptr) {
			bindErr = unix.BindToDevice(int(fd), iface)
		}); err != nil {
			return err
		}
		if bindErr != nil {
			return fmt.Errorf("binding to the network interface %q: %w", iface, bindErr)
		}
		return nil
	}
}
