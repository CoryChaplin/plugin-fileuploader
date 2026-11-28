package shardedfilestore

import (
	"fmt"
	"testing"
	"time"
)

func TestSpreadTracker(t *testing.T) {
	start := time.Unix(1000000, 0)
	tracker := newSpreadTracker(5, time.Hour, 100)
	add := func(hash, ip string, after time.Duration) bool {
		_, _, spreading := tracker.add(hash, ip, start.Add(after))
		return spreading
	}

	// one upload per IP is blocked at the 5th IP
	for i := 1; i <= 5; i++ {
		if got := add("bot", fmt.Sprintf("10.0.0.%d", i), 0); got != (i == 5) {
			t.Fatalf("bot upload %d: spreading = %v", i, got)
		}
	}

	// people who send a file again are not a botnet
	for i := 1; i <= 8; i++ {
		ip := fmt.Sprintf("10.0.1.%d", i)
		if add("meme", ip, 0) && i < 5 {
			t.Fatalf("meme blocked too early")
		}
		if add("meme", ip, 0) {
			t.Fatalf("repeated file blocked at IP %d", i)
		}
	}

	// uploads older than the window are forgotten
	for i := 1; i <= 4; i++ {
		add("slow", fmt.Sprintf("10.0.2.%d", i), 0)
	}
	if add("slow", "10.0.2.5", 2*time.Hour) {
		t.Fatal("uploads outside the window were counted")
	}
	if len(tracker.queue) != 1 || len(tracker.files) != 1 {
		t.Fatalf("expected only the last upload, got %d uploads of %d files", len(tracker.queue), len(tracker.files))
	}
}

func TestSpreadTrackerCap(t *testing.T) {
	tracker := newSpreadTracker(5, time.Hour, 10)
	for i := 0; i < 100; i++ {
		tracker.add(fmt.Sprint(i), "10.0.0.1", time.Unix(int64(i), 0))
	}
	if len(tracker.queue) != 10 || len(tracker.files) != 10 {
		t.Fatalf("got %d uploads of %d files", len(tracker.queue), len(tracker.files))
	}
}

func TestIPKey(t *testing.T) {
	for addr, want := range map[string]string{
		"192.0.2.7":                  "192.0.2.7",
		"::ffff:192.0.2.7":           "::ffff:192.0.2.7",
		"2001:db8:1:2:aaaa:bbbb::1":  "2001:db8:1:2::",
		"2001:db8:1:2:cccc:dddd::99": "2001:db8:1:2::",
	} {
		if got := ipKey(addr); got != want {
			t.Errorf("ipKey(%q) = %q, want %q", addr, got, want)
		}
	}
}
