package db

import (
	"context"
	"errors"
	"github.com/dcnetio/gothreads-lib/core/thread"
	"testing"
	"time"
)

func TestSyncConcurrentInitByThread(t *testing.T) {
	m := new(Manager)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	a, b := thread.NewIDV1(thread.Raw, 32), thread.NewIDV1(thread.Raw, 32)
	release, err := m.lockInit(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.lockInit(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	second()
	short, stop := context.WithTimeout(ctx, time.Millisecond)
	defer stop()
	if _, err := m.lockInit(short, a); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same thread must wait: %v", err)
	}
	release()
	retry, err := m.lockInit(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	retry()
	if len(m.initializing) != 0 {
		t.Fatal("leaked init locks")
	}
}
