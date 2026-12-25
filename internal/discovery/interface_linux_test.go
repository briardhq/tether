//go:build linux

package discovery

import (
	"bytes"
	"context"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"briard.io/tether/internal/family"
)

// An advert given one interface is on that one and on no other: not announced there, and not told
// to somebody who asks there. Two segments, and what is read is the frames that reach the far end
// of each, so nothing in between has a say in it.
//
// It makes the second segment itself, which takes the privilege `scripts/wire-tests.sh` has inside
// its namespace and an ordinary run does not.
func TestAnAdvertKeepsToItsInterface(t *testing.T) {
	requireMulticast(t)
	for _, args := range []string{
		"link add other0 type veth peer name other1",
		"addr add 10.87.0.1/24 dev other0",
		"link set other1 multicast off",
		"link set other0 up",
		"link set other1 up",
	} {
		if out, err := exec.Command("ip", strings.Fields(args)...).CombinedOutput(); err != nil {
			t.Skipf("cannot make a second segment here: ip %s: %v: %s", args, err, out)
		}
	}
	t.Cleanup(func() { exec.Command("ip", "link", "del", "other0").Run() })

	instance := uniqueInstance()
	advert, err := New(Config{
		Instance:  instance,
		Port:      20109,
		Interface: "wire0",
		Params:    family.Params{Radio: family.ZNP, Baud: 115200, Flow: family.FlowNone},
	})
	if err != nil {
		t.Fatalf("building the advert: %v", err)
	}
	named, other := sniff(t, "wire1"), sniff(t, "other1")

	ctx, stop := context.WithCancel(context.Background())
	run := make(chan error, 1)
	go func() { run <- advert.Run(ctx) }()

	// Asked until it answers, because the probes that come first carry the name too and nothing
	// is answered until they are done. Only then does silence on the other interface mean anything.
	asked := false
	for deadline := time.Now().Add(10 * time.Second); !asked && time.Now().Before(deadline); {
		asked = answers(t, "10.86.0.1", instance)
	}
	if !asked {
		t.Fatal("a client asking on the advert's interface got no answer")
	}
	if !carried(named, instance, time.Second) {
		t.Fatal("no advert on the interface it was given")
	}
	if answers(t, "10.87.0.1", instance) {
		t.Error("a client asking on the other interface was told about this coordinator")
	}
	stop()
	if err := <-run; err != nil {
		t.Errorf("Run returned %v, want nil on a cancelled context", err)
	}
	if carried(other, instance, time.Second) {
		t.Error("the advert went out on the other interface")
	}
}

// sniff opens a raw socket that sees every frame arriving on the interface from now on.
func sniff(t *testing.T, iface string) int {
	t.Helper()
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		t.Fatal(err)
	}
	const everyProtocol = unix.ETH_P_ALL<<8&0xff00 | unix.ETH_P_ALL>>8 // network byte order
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, everyProtocol)
	if err != nil {
		t.Fatalf("opening a raw socket: %v", err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: everyProtocol, Ifindex: ifi.Index}); err != nil {
		t.Fatalf("listening on %s: %v", iface, err)
	}
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 100_000}); err != nil {
		t.Fatal(err)
	}
	return fd
}

// carried says whether a frame with the name in it arrives, among those already there and those
// still to come.
func carried(fd int, name string, within time.Duration) bool {
	buf := make([]byte, 65536)
	for deadline := time.Now().Add(within); time.Now().Before(deadline); {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err == nil && bytes.Contains(buf[:n], []byte(name)) {
			return true
		}
	}
	return false
}

// answers asks for the service type once, by multicast out of the interface holding from, and says
// whether the reply names the instance. The question comes from an ordinary port, so whoever
// answers it answers this socket directly (RFC 6762 6.7).
func answers(t *testing.T, from, instance string) bool {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(from)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var opterr error
	if err := raw.Control(func(fd uintptr) {
		opterr = unix.SetsockoptInet4Addr(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_IF, [4]byte(net.ParseIP(from).To4()))
	}); err != nil || opterr != nil {
		t.Fatalf("choosing the interface to ask on: %v, %v", err, opterr)
	}

	question := []byte{0, 7, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0} // id 7, one question
	for _, label := range strings.Split(serviceType+"."+domain, ".") {
		question = append(append(question, byte(len(label))), label...)
	}
	question = append(question, 0, 0, 12, 0, 1) // the root label, PTR, IN
	if _, err := conn.WriteToUDP(question, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}); err != nil {
		t.Fatalf("asking from %s: %v", from, err)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	reply := make([]byte, 65536)
	n, err := conn.Read(reply)
	return err == nil && bytes.Contains(reply[:n], []byte(instance))
}
