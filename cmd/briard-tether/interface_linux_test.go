//go:build linux

package main

import (
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The configured interface comes and goes while tether runs, and tether stays up through all of
// it: not there, there without an address, usable, and then replaced by another one of the same
// name — which the bound listener cannot notice, since it goes on listening on nothing.
//
// What the system says about the interface is staged, because making one takes a privilege this
// test does not ask for. The binding is real, to `lo`, where a client on this machine arrives.
func TestServeFollowsTheInterfaceItWasGiven(t *testing.T) {
	type state struct {
		index  int
		usable bool
	}
	var now atomic.Value
	now.Store(state{})
	real := findInterface
	findInterface = func(string) (int, bool, error) {
		s := now.Load().(state)
		return s.index, s.usable, nil
	}
	// Registered before stopServing's own cleanup, so it runs after serve has stopped reading it.
	t.Cleanup(func() { findInterface = real })

	master, slave := newPTY(t)
	opts := servingOptions(t, slave)
	_, port, err := net.SplitHostPort(opts.Listen)
	if err != nil {
		t.Fatal(err)
	}
	client := opts.Listen
	opts.Listen, opts.Interface = ":"+port, "lo"
	stopServing(t, opts)

	refusedWhileAbsent(t, client)
	if card := readCard(t, opts.StatusSocket); !strings.Contains(card.DeviceAbsentReason, `"lo"`) {
		t.Errorf("the card does not name the interface tether is waiting for: %q", card.DeviceAbsentReason)
	}

	now.Store(state{index: 1})
	refusedWhileAbsent(t, client)

	now.Store(state{index: 1, usable: true})
	first := waitForClient(t, client)
	carries(t, first, master, []byte{0x02, 0xFF, 0x00, 0x41})

	// Down, or between two addresses: the same interface, and the client keeps the radio.
	now.Store(state{index: 1})
	time.Sleep(maxRetry + time.Second)
	carries(t, first, master, []byte{0x02, 0xFF, 0x00, 0x42})

	now.Store(state{index: 2, usable: true})
	first.SetReadDeadline(time.Now().Add(2 * maxRetry))
	if _, err := first.Read(make([]byte, 1)); err == nil {
		t.Fatal("bytes arrived from nowhere")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("the client was left on an interface that has been replaced; INV 3 requires a close")
	}
	carries(t, waitForClient(t, client), master, []byte{0x02, 0xFF, 0x00, 0x43})
}

// An address in `listen` that this machine does not have is waited for, like the adapter: at boot
// it comes with the lease, after tether. Ending on it instead leaves a tether that nothing starts
// again. 192.0.2.0/24 is reserved for documentation, so no machine has it.
func TestServeWaitsForTheAddressInListen(t *testing.T) {
	_, slave := newPTY(t)
	opts := servingOptions(t, slave)
	opts.Listen = "192.0.2.1:6638"
	stopServing(t, opts) // fails the test if serve ends by itself with an error

	time.Sleep(2 * time.Second)
	card := readCard(t, opts.StatusSocket)
	if !strings.Contains(card.DeviceAbsentReason, "192.0.2.1") {
		t.Errorf("the card does not name the address tether is waiting for: %q", card.DeviceAbsentReason)
	}
	if card.OpenAttempts < 3 {
		t.Errorf("tried %d times in two seconds; it is not trying again", card.OpenAttempts)
	}
}
