package mqtt

import (
	"encoding/json"
	"log/slog"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
)

// tree gathers the status. Nothing here is runtime detail (current file, progress,
// speeds): only what describes the machine and the state of the sync.
func (b *Bridge) tree() map[string]any {
	d := b.d
	c, _ := d.Store.Counts()
	dev := d.Device.State()
	bps, delay := d.Throttle.Settings()
	until := d.Throttle.PausedUntil()
	cr, cp := d.Crawler.Status(), d.Copier.Status()
	sn, vf := d.Snapshots.Status(), d.Verifier.Status()

	device := map[string]any{}
	if !dev.Checked.IsZero() {
		b.trackPower(dev.Up, dev.Since)
	}
	if b.power != "" {
		device["power"] = b.power
		device["power_changed"] = ts(b.powerChanged)
	}
	for k, v := range dev.Info {
		switch v.(type) {
		case string, float64, bool:
			if k != "errors" {
				device[k] = v
			}
		}
	}

	brake := ""
	for i, r := range cr.Brake {
		if i > 0 {
			brake += ","
		}
		brake += r
	}
	roots := ""
	for i, r := range d.Roots {
		if i > 0 {
			roots += ","
		}
		roots += r
	}
	t := map[string]any{
		"active":       until.IsZero(),
		"paused_until": ts(until),
		"service":      map[string]any{"version": d.Version},
		"device":       device,
		"sync": map[string]any{
			"roots":               roots,
			"files":               c.Files,
			"bytes":               c.Bytes,
			"backed_up_files":     c.Files - c.Pending,
			"backed_up_percent":   percent(c.Files-c.Pending, c.Files),
			"pending":             c.Pending,
			"pending_bytes":       c.PendingByte,
			"failing":             c.Failing,
			"deleted_remote":      c.Deleted,
			"last_complete_sync":  d.Store.GetKV("complete_at"),
			"last_complete_crawl": d.Store.GetKV("crawl_ok_at"),
			"deletion_brake":      brake,
			"crawler_error":       cr.LastError,
			"copier_error":        cp.LastError,
		},
		"snapshots": snapshots(sn.Enabled, sn.Names, sn.LastError),
		"verify": map[string]any{
			"enabled":     vf.Enabled,
			"verified":    vf.Verified,
			"stale":       vf.Stale,
			"repaired":    vf.Repaired,
			"last_bad":    vf.LastBad,
			"last_bad_at": ts(vf.LastTime),
		},
		"settings": map[string]any{
			"speed_limit_kib":  bps / 1024,
			"command_delay_ms": int(delay / time.Millisecond),
		},
	}
	if d.DevConfig != nil && d.DevConfig.Status().Enabled {
		if secs := d.DevConfig.Sections(); secs != nil {
			cfg := map[string]any{}
			for _, s := range secs {
				items := map[string]any{}
				for _, it := range s.Items {
					items[it.Key] = mask(it.Key, it.Value)
				}
				cfg[s.Name] = items
			}
			t["config"] = cfg
		}
	}
	return t
}

// ts formats a time for the status; the zero time (never, not paused) is empty.
func ts(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func snapshots(enabled bool, names []string, lastErr string) map[string]any {
	m := map[string]any{"enabled": enabled, "count": len(names), "last_error": lastErr}
	if len(names) > 0 {
		m["newest"], m["oldest"] = names[0], names[len(names)-1] // names are newest first
	}
	return m
}

// trackPower remembers when the device was last seen switching on or off. The state
// survives restarts (kv, and the retained topics, which win at startup).
func (b *Bridge) trackPower(up bool, since time.Time) {
	cur := "off"
	if up {
		cur = "on"
	}
	if cur == b.power {
		return
	}
	first := b.power == ""
	b.power = cur
	if first || b.powerChanged.IsZero() {
		b.powerChanged = since // first sighting: the monitor knows since when the state holds
	} else {
		b.powerChanged = time.Now()
	}
	b.d.Store.SetKV("power_state", b.power)
	b.d.Store.SetKV("power_changed", b.powerChanged.UTC().Format(time.RFC3339))
}

// desired is every topic that should currently hold a retained message.
func (b *Bridge) desired() map[string]string {
	tree := b.tree()
	want := flatten(b.prefix, tree)
	js, _ := json.Marshal(tree)
	want[b.topic("")] = string(js)
	want[b.topic("online")] = "true"
	ps, _ := b.d.Store.Problems(maxErrors)
	want[b.topic("errors")] = errorList(ps)
	return want
}

// publishState sends what changed since the last call (everything when force is set or
// the periodic republish is due), and deletes topics that no longer exist.
func (b *Bridge) publishState(force bool) {
	if b.client == nil || !b.client.IsConnectionOpen() {
		return
	}
	if time.Since(b.lastForce) >= b.d.Cfg.Republish {
		force, b.lastForce = true, time.Now()
	}
	want := b.desired()
	type sent struct {
		topic, payload string
		tok            paho.Token
	}
	var batch []sent
	send := func(topic, payload string) {
		batch = append(batch, sent{topic, payload, b.client.Publish(topic, 1, true, payload)})
	}
	for _, topic := range sortedKeys(want) {
		if force || b.last[topic] != want[topic] {
			send(topic, want[topic])
		}
	}
	for topic := range b.last {
		if _, ok := want[topic]; !ok {
			send(topic, "")
		}
	}
	// Settings that disappeared from the device configuration, found at startup.
	if len(b.stale) > 0 && b.d.DevConfig != nil && b.d.DevConfig.Sections() != nil {
		for topic := range b.stale {
			if _, ok := want[topic]; !ok {
				send(topic, "")
			}
		}
		b.stale = map[string]struct{}{}
	}
	failed := 0
	for _, s := range batch {
		if !s.tok.WaitTimeout(10*time.Second) || s.tok.Error() != nil {
			failed++
			continue
		}
		if s.payload == "" {
			delete(b.last, s.topic)
		} else {
			b.last[s.topic] = s.payload
		}
	}
	if failed > 0 {
		slog.Warn("mqtt: some messages were not delivered; they are retried", "failed", failed, "of", len(batch))
	} else if force && len(batch) > 0 {
		slog.Info("mqtt: state published", "topics", len(batch), "prefix", b.prefix)
	}
}
