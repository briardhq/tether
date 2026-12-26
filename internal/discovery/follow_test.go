package discovery

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"
)

// A boot, a second network, and a lease that lapses, as the advert meets them where the library
// follows none of it. What is asserted is which rounds there were and what each could cover, since
// a round that starts too early is announced to nobody and never repeated.
func TestTheAdvertFollowsTheMachinesAddresses(t *testing.T) {
	var mu sync.Mutex
	now := map[string]bool{}
	set := func(addresses ...string) {
		mu.Lock()
		defer mu.Unlock()
		now = map[string]bool{}
		for _, a := range addresses {
			now[a] = true
		}
	}
	addresses := func() map[string]bool {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(now)
	}

	rounds := make(chan []string, 10)
	advertise := func(ctx context.Context) error {
		rounds <- slices.Sorted(maps.Keys(addresses()))
		<-ctx.Done()
		return nil
	}
	const poll = 5 * time.Millisecond
	next := func(want ...string) {
		t.Helper()
		select {
		case got := <-rounds:
			if !slices.Equal(got, want) {
				t.Fatalf("advertised with %v, want %v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("never advertised with %v", want)
		}
	}
	none := func(when string) {
		t.Helper()
		select {
		case got := <-rounds:
			t.Fatalf("%s: advertised with %v", when, got)
		case <-time.After(20 * poll):
		}
	}

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- keepCurrent(ctx, poll, addresses, advertise) }()

	none("before there is an address")
	set("192.168.1.5")
	next("192.168.1.5")
	none("while nothing changes")
	set("192.168.1.5", "10.0.0.5")
	next("10.0.0.5", "192.168.1.5")
	set("10.0.0.5")
	none("when an address goes")

	stop()
	if err := <-done; err != nil {
		t.Errorf("a withdrawal is not a failure, and it returned %v", err)
	}
}

// An advert that fails is reported and not tried again: the caller says so once and goes on
// serving. One withdrawn while it still waits for an address never had anything to withdraw.
func TestKeepCurrentEndsWithTheAdvert(t *testing.T) {
	broken := errors.New("no responder")
	here := func() map[string]bool { return map[string]bool{"192.168.1.5": true} }
	err := keepCurrent(context.Background(), time.Millisecond, here,
		func(context.Context) error { return broken })
	if !errors.Is(err, broken) {
		t.Errorf("the advert failed with %v and keepCurrent returned %v", broken, err)
	}

	ctx, stop := context.WithCancel(context.Background())
	stop()
	err = keepCurrent(ctx, time.Millisecond, func() map[string]bool { return nil },
		func(context.Context) error { t.Error("advertised with no address"); return nil })
	if err != nil {
		t.Errorf("withdrawn while waiting: %v", err)
	}
}
