package stacklock

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func init() { poll = 20 * time.Millisecond }

func TestAcquireExcludesASecondHolder(t *testing.T) {
	Dir = t.TempDir()
	proj := t.TempDir()

	first, err := Acquire(proj, "springboot postgres-upgrade", 0, nil)
	if err != nil {
		t.Fatal(err)
	}

	var told string
	_, err = Acquire(proj, "springboot deploy", 50*time.Millisecond, func(h string) { told = h })
	var busy *BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("second Acquire = %v, want a BusyError", err)
	}
	if !strings.HasPrefix(busy.Holder, "springboot postgres-upgrade (pid ") {
		t.Errorf("holder = %q, want the first command named", busy.Holder)
	}
	if told != busy.Holder {
		t.Errorf("waiting was told %q, want %q", told, busy.Holder)
	}

	first.Release()
	first.Release() // twice is harmless
	second, err := Acquire(proj, "springboot deploy", 0, nil)
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	second.Release()
}

func TestAcquireWaitsForRelease(t *testing.T) {
	Dir = t.TempDir()
	proj := t.TempDir()
	first, err := Acquire(proj, "springboot update", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		first.Release()
	}()
	l, err := Acquire(proj, "springboot deploy", 10*time.Second, nil)
	if err != nil {
		t.Fatalf("Acquire while the holder lets go: %v", err)
	}
	l.Release()
}

func TestStacksLockSeparately(t *testing.T) {
	Dir = t.TempDir()
	a, err := Acquire(t.TempDir(), "springboot deploy", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	b, err := Acquire(t.TempDir(), "springboot deploy", 0, nil)
	if err != nil {
		t.Fatalf("another stack's deploy was held up: %v", err)
	}
	b.Release()
	if Path("/srv/app") != Path("/srv/app/") || Path("/srv/app") == Path("/srv/other") {
		t.Error("Path must name a stack by its directory, cleaned")
	}
}
