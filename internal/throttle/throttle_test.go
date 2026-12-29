package throttle

import (
	"context"
	"testing"
	"time"
)

func TestParsePause(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"300":   5 * time.Minute, // plain number: seconds
		"300s":  5 * time.Minute,
		"5m":    5 * time.Minute,
		"15M":   15 * time.Minute,
		" 90m ": 90 * time.Minute,
		"0.5h":  30 * time.Minute,
		"1.5h":  90 * time.Minute,
		"24h":   24 * time.Hour,
		"86400": 24 * time.Hour,
		"7.5m":  450 * time.Second,
	} {
		got, err := ParsePause(in)
		if err != nil || got != want {
			t.Errorf("ParsePause(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "abc", "-5m", "0", "0m", "4m", "299", "0.08h", "25h", "86401", "1e9", "NaN", "Inf", "5x", "m", "h", "1,5h", "5 m 3"} {
		if d, err := ParsePause(in); err == nil {
			t.Errorf("ParsePause(%q) = %v, want error", in, d)
		}
	}
}

func TestPauseExpiresAndResumes(t *testing.T) {
	th := New(0, 0)
	if th.Paused() || !th.PausedUntil().IsZero() {
		t.Fatal("paused at start")
	}
	th.PauseFor(time.Hour)
	if !th.Paused() || time.Until(th.PausedUntil()) < 59*time.Minute {
		t.Fatal("not paused")
	}
	// traffic blocks while paused
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := th.Command(ctx); err == nil {
		t.Fatal("command passed during a pause")
	}
	th.Resume()
	if th.Paused() {
		t.Fatal("still paused after Resume")
	}
	if err := th.Command(context.Background()); err != nil {
		t.Fatal(err)
	}
	// a pause ends by itself
	th.PauseFor(30 * time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	if th.Paused() || !th.PausedUntil().IsZero() {
		t.Fatal("pause did not expire")
	}
}
