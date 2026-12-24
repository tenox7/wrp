package main

import (
	"net/http/httptest"
	"testing"
	"time"
)

// The pace of the live answers: half of a slow client's time is its own,
// but the user's pause is not the client's work (live.go)
func TestLivePace(t *testing.T) {
	const path = "/img/x.gif"
	r := httptest.NewRequest("GET", path, nil)
	r.RemoteAddr = "192.0.2.1:1000"
	// an answer went out ago, and the client asks again now
	ask := func(ago time.Duration) (wait, turn time.Duration) {
		liveSent(r, path, 0, 300, 5, false)
		liveClients.Lock()
		c := liveClients.m["192.0.2.1"]
		c.sent = c.sent.Add(-ago)
		c.at = c.at.Add(-ago)
		liveClients.Unlock()
		return liveArrive(r, path, 0, 300, 5)
	}
	near := func(what string, got, want time.Duration) {
		t.Helper()
		if d := got - want; d < -200*time.Millisecond || d > 200*time.Millisecond {
			t.Errorf("%s: %v, want about %v", what, got, want)
		}
	}

	liveHand(r)
	wait, turn := ask(500 * time.Millisecond)
	near("a fast client's time", turn, 500*time.Millisecond)
	near("a fast client waits", wait, 0)

	liveHand(r)
	for range 12 {
		wait, _ = ask(3 * time.Second)
		liveClients.Lock() // the answer waited
		liveClients.m["192.0.2.1"].at = time.Now().Add(-wait)
		liveClients.Unlock()
	}
	near("a client that needs 3 s waits", wait, 3*time.Second)

	liveHand(r)
	wait, _ = ask(20 * time.Second) // live updates off and on
	if wait > liveWaitMax {
		t.Errorf("after a pause of 20 s the client waits %v", wait)
	}
	wait, _ = ask(time.Second)
	if wait > liveWaitMax {
		t.Errorf("the answer after that waits %v", wait)
	}

	liveSent(r, path, 0, 300, 5, false)
	liveHand(r) // a key
	wait, turn = liveArrive(r, path, 0, 300, 5)
	near("after a key the client's time", turn, 0)
	near("after a key the client waits", wait, 0)
}
