package main

import (
	"context"
	"testing"
	"time"
)

func TestSleepCtx_ReturnsEarlyOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if sleepCtx(ctx, 30*time.Second) {
		t.Fatal("sleepCtx reported a full sleep after cancel")
	}
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("sleepCtx returned %v after cancel, want promptly", waited)
	}
}

func TestSleepCtx_SleepsTheFullDuration(t *testing.T) {
	start := time.Now()
	if !sleepCtx(context.Background(), 30*time.Millisecond) {
		t.Fatal("sleepCtx reported cancel without one")
	}
	if waited := time.Since(start); waited < 30*time.Millisecond {
		t.Fatalf("sleepCtx returned after %v, want >= 30ms", waited)
	}
}
