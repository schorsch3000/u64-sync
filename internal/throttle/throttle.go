// Package throttle paces FTP commands and bytes so the device is never flooded.
// One Throttle is shared by every worker. Settings can change at runtime.
package throttle

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const chunk = 8192

type Throttle struct {
	mu    sync.Mutex
	last  time.Time
	delay time.Duration
	bps   int
	bytes *rate.Limiter // nil = unlimited
	until time.Time     // device traffic is paused until then; zero = not paused
}

// Pause limits: a pause always ends by itself, so a forgotten pause cannot stop the sync for good.
const (
	MinPause = 5 * time.Minute
	MaxPause = 24 * time.Hour
)

// ParsePause reads a pause duration: a plain number is seconds, an "m" or "h" suffix means
// minutes or hours ("90", "15m", "0.5h"). It must lie within MinPause..MaxPause.
func ParsePause(s string) (time.Duration, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	unit := time.Second
	switch {
	case strings.HasSuffix(s, "h"):
		unit, s = time.Hour, s[:len(s)-1]
	case strings.HasSuffix(s, "m"):
		unit, s = time.Minute, s[:len(s)-1]
	case strings.HasSuffix(s, "s"):
		s = s[:len(s)-1]
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f != f || f <= 0 || f > float64(MaxPause/unit)+1 {
		return 0, fmt.Errorf("invalid pause duration")
	}
	d := time.Duration(f * float64(unit))
	if d < MinPause || d > MaxPause {
		return 0, fmt.Errorf("pause must be between %v and %v", MinPause, MaxPause)
	}
	return d, nil
}

func New(bytesPerSecond int, commandDelay time.Duration) *Throttle {
	t := &Throttle{}
	t.Set(bytesPerSecond, commandDelay)
	return t
}

// Set changes the byte rate (0 = unlimited) and the gap between commands.
func (t *Throttle) Set(bytesPerSecond int, commandDelay time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.delay, t.bps = commandDelay, bytesPerSecond
	if bytesPerSecond <= 0 {
		t.bytes = nil
		return
	}
	t.bytes = rate.NewLimiter(rate.Limit(bytesPerSecond), max(chunk, bytesPerSecond/10))
}

func (t *Throttle) Settings() (bytesPerSecond int, commandDelay time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.bps, t.delay
}

// PauseFor stops all device traffic at the next command or read for d; a running transfer
// continues afterwards. A second call replaces the first.
func (t *Throttle) PauseFor(d time.Duration) {
	t.mu.Lock()
	t.until = time.Now().Add(d)
	t.mu.Unlock()
}

// Resume ends a pause at once.
func (t *Throttle) Resume() {
	t.mu.Lock()
	t.until = time.Time{}
	t.mu.Unlock()
}

// PausedUntil is the end of the current pause, or the zero time when not paused.
func (t *Throttle) PausedUntil() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if time.Now().Before(t.until) {
		return t.until
	}
	return time.Time{}
}

func (t *Throttle) Paused() bool { return !t.PausedUntil().IsZero() }

func (t *Throttle) waitResume(ctx context.Context) error {
	for t.Paused() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return ctx.Err()
}

func (t *Throttle) limiter() *rate.Limiter {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.bytes
}

// Command blocks until at least the command delay passed since the previous command.
func (t *Throttle) Command(ctx context.Context) error {
	if err := t.waitResume(ctx); err != nil {
		return err
	}
	t.mu.Lock()
	wait := time.Until(t.last.Add(t.delay))
	if wait < 0 {
		wait = 0
	}
	t.last = time.Now().Add(wait) // reserve the slot
	t.mu.Unlock()
	if wait == 0 {
		return ctx.Err()
	}
	select {
	case <-time.After(wait):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Reader wraps r so reads honor pause and the byte rate.
func (t *Throttle) Reader(ctx context.Context, r io.Reader) io.Reader {
	return &reader{ctx: ctx, r: r, t: t}
}

type reader struct {
	ctx context.Context
	r   io.Reader
	t   *Throttle
}

func (r *reader) Read(p []byte) (int, error) {
	if err := r.t.waitResume(r.ctx); err != nil {
		return 0, err
	}
	if len(p) > chunk {
		p = p[:chunk]
	}
	n, err := r.r.Read(p)
	if l := r.t.limiter(); l != nil && n > 0 {
		if werr := l.WaitN(r.ctx, n); werr != nil {
			return n, werr
		}
	}
	return n, err
}
