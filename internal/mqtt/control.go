package mqtt

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/schorsch3000/u64-sync/internal/throttle"
)

const (
	maxSpeedKiB = 1 << 20
	maxDelayMS  = 60000
)

// handle processes one message after startup: set/<name> and cmd/<name>. Everything else
// (our own echoes, retained state of other topics) is ignored.
func (b *Bridge) handle(ev event) {
	rel := strings.TrimPrefix(ev.topic, b.prefix+"/")
	switch {
	case strings.HasPrefix(rel, "set/"), strings.HasPrefix(rel, "cmd/"):
	default:
		return
	}
	if ev.payload == "" {
		return // the deletion of a consumed message, ours or somebody's
	}
	// Consumed: delete it on the broker whether or not it was retained (a retained message
	// is delivered as such only at subscribe time, so we cannot tell later). Otherwise it
	// would be issued again on every reconnect.
	defer func() {
		if err := b.publish(ev.topic, ""); err != nil {
			slog.Warn("mqtt: could not delete consumed message", "topic", ev.topic, "err", err)
		}
	}()

	name := rel[strings.Index(rel, "/")+1:]
	if strings.HasPrefix(rel, "set/") {
		if err := b.applySetting(name, ev.payload); err != nil {
			slog.Warn("mqtt: setting ignored", "name", name, "value", ev.payload, "err", err)
		}
		// Valid or not, publish the current value again: that is what restores the
		// last good value after a bad write, and makes a non-retained write permanent.
		delete(b.last, b.topic("settings/"+name)) // forces it out again
		b.publishState(false)
		return
	}
	if err := b.command(name, ev.payload); err != nil {
		slog.Warn("mqtt: command ignored", "name", name, "payload", ev.payload, "err", err)
	}
	b.publishState(false)
}

// applySetting validates and applies one setting, and stores it like the web UI does.
func (b *Bridge) applySetting(name, payload string) error {
	th := b.d.Throttle
	bps, delay := th.Settings()
	switch name {
	case "speed_limit_kib":
		n, err := parseSetting(payload, 0, maxSpeedKiB)
		if err != nil {
			return err
		}
		th.Set(n*1024, delay)
		return b.d.Store.SetKV("throttle_bps", strconv.Itoa(n*1024))
	case "command_delay_ms":
		n, err := parseSetting(payload, 0, maxDelayMS)
		if err != nil {
			return err
		}
		th.Set(bps, time.Duration(n)*time.Millisecond)
		return b.d.Store.SetKV("throttle_delay_ms", strconv.Itoa(n))
	}
	return fmt.Errorf("unknown setting")
}

func (b *Bridge) command(name, payload string) error {
	switch name {
	case "pause":
		d, err := throttle.ParsePause(payload)
		if err != nil {
			return err
		}
		b.d.Throttle.PauseFor(d)
	case "resume":
		b.d.Throttle.Resume()
	case "crawl":
		select {
		case b.d.Crawler.Trigger <- struct{}{}:
		default:
		}
	case "snapshot":
		go func() {
			if err := b.d.Snapshots.Now(); err != nil {
				slog.Warn("mqtt: snapshot", "err", err)
			}
		}()
	case "retry_all":
		if _, err := b.d.Store.RetryFailing("", ""); err != nil {
			return err
		}
		select {
		case b.d.Copier.Wake <- struct{}{}:
		default:
		}
	default:
		return fmt.Errorf("unknown command")
	}
	return nil
}
