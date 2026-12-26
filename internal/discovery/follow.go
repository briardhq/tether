package discovery

import (
	"context"
	"log"
	"net"
	"slices"
	"time"
)

// networkPoll is how often the machine's addresses are looked at where nothing reports a change.
const networkPoll = 5 * time.Second

// keepCurrent runs an advert for as long as ctx lasts, on a network that changes under it. It
// waits for the first address a client could dial, and starts the advert again when there is one
// more: a responder joins its multicast group on the addresses there are when it opens, so one
// opened before the machine had any is never heard, and never hears a question.
//
// That is an ordinary boot and not a corner of one. Measured on Windows with a service that starts
// with the system: the advert went out before the IPv4 address was usable, carried none, and
// nothing after it said better.
//
// Only a gain starts it again. An address that went away is not in the next answer, and the
// goodbye that a restart sends would take the coordinator off a client's list for nothing.
func keepCurrent(ctx context.Context, poll time.Duration, addresses func() map[string]bool, advertise func(context.Context) error) error {
	for {
		covered := addresses()
		for len(covered) == 0 {
			if !wait(ctx, poll) {
				return nil // withdrawn before it was ever announced
			}
			covered = addresses()
		}

		round, end := context.WithCancel(ctx)
		go func() {
			for wait(round, poll) {
				for address := range addresses() {
					if !covered[address] {
						log.Printf("discovery: this machine is now at %s too; advertising again", address)
						end()
						return
					}
				}
			}
		}()
		err := advertise(round)
		again := round.Err() != nil && ctx.Err() == nil
		end()
		if !again {
			return err
		}
	}
}

// dialable is the addresses a client could reach this machine at, on the named interface or on
// every one an advert goes out on.
func dialable(only string) map[string]bool {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	names := advertisable(ifaces)
	found := map[string]bool{}
	for _, iface := range ifaces {
		if !slices.Contains(names, iface.Name) || only != "" && iface.Name != only {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			// An IPv6 link-local address means nothing without the name of an interface on the
			// client's side, and every interface has one long before it has another.
			n, ok := addr.(*net.IPNet)
			if !ok || n.IP.To4() == nil && n.IP.IsLinkLocalUnicast() {
				continue
			}
			// Listed is not usable: an address is there while the system still checks that no
			// other machine has it, and binding to it fails until that is over.
			conn, err := net.ListenPacket("udp", net.JoinHostPort(n.IP.String(), "0"))
			if err != nil {
				continue
			}
			conn.Close()
			found[n.IP.String()] = true
		}
	}
	return found
}

// wait pauses for d, and says whether ctx is still going.
func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
