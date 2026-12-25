//go:build linux

package server

import (
	"net"
	"strings"
	"testing"
	"time"
)

// A listener for one interface takes the connections that arrive there and no others. Both halves
// are asked of the kernel by connecting, over loopback: a connection a machine makes to itself
// arrives on `lo` whatever address it dials, so `lo` is the interface that must accept it and any
// other is one that must not.
func TestAListenerForOneInterfaceRefusesTheOthers(t *testing.T) {
	connects := func(iface string) error {
		ln, err := Listen(":0", iface)
		if err != nil {
			t.Fatalf("listening on %q: %v", iface, err)
		}
		defer ln.Close()
		_, port, err := net.SplitHostPort(ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 5*time.Second)
		if err == nil {
			conn.Close()
		}
		return err
	}

	if err := connects("lo"); err != nil {
		t.Errorf("the interface the connection arrived on was refused: %v", err)
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if connects(iface.Name) == nil {
			t.Errorf("a listener for %q accepted a connection that arrived on lo", iface.Name)
		}
		return
	}
	t.Log("this machine has no interface but lo, so nothing could be refused")
}

func TestAListenerForAnInterfaceThatIsNotThereSaysWhich(t *testing.T) {
	ln, err := Listen(":0", "tether-none")
	if err == nil {
		ln.Close()
		t.Fatal("listening on an interface that does not exist succeeded")
	}
	if !strings.Contains(err.Error(), "tether-none") {
		t.Errorf("the error does not name the interface: %v", err)
	}
}
