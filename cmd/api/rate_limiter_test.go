package main

import (
	"testing"
	"time"
)

func TestRateLimiterAllowsFivePerMinute(t *testing.T) {
	limiter := newRateLimiter()

	for i := 1; i <= 5; i++ {
		if !limiter.allow("1.2.3.4") {
			t.Fatalf("call %d: got false, want true", i)
		}
	}

	if limiter.allow("1.2.3.4") {
		t.Fatal("call 6: got true, want false")
	}

	if got := len(limiter.hits["1.2.3.4"]); got != 5 {
		t.Fatalf("stored hits = %d, want 5", got)
	}

	if !limiter.allow("5.6.7.8") {
		t.Fatal("other key: got false, want true")
	}
}

func TestRateLimiterDropsExpiredHits(t *testing.T) {
	limiter := newRateLimiter()
	old := time.Now().Add(-2 * time.Minute)
	limiter.hits["1.2.3.4"] = []time.Time{old, old, old, old, old}

	if !limiter.allow("1.2.3.4") {
		t.Fatal("expired window: got false, want true")
	}

	if got := len(limiter.hits["1.2.3.4"]); got != 1 {
		t.Fatalf("stored hits = %d, want 1", got)
	}
}
