// Package mqtt publishes the service's status as retained messages and takes settings and
// commands from the broker.
//
// Topics below the configured prefix P (every payload is plain text, except P itself and
// P/errors, which are JSON):
//
//	P                       whole status as JSON (includes the masked device configuration)
//	P/online                true while the service runs (last will: false)
//	P/active                false while device traffic is paused
//	P/paused_until          end of the pause (RFC 3339 UTC), absent when active
//	P/service/version       version of this program
//	P/device/...            power, power_changed and the device's /v1/info fields
//	P/sync/...              file counts, backup progress, last complete sync/crawl
//	P/snapshots/...         snapshot summary
//	P/verify/...            verification summary
//	P/settings/...          speed_limit_kib, command_delay_ms (read here, written via set/)
//	P/errors                JSON list of failing files
//	P/config/<category>/<item>   the device configuration, secrets replaced by **REDACTED**
//
// Input, consumed once and then deleted from the broker (so a retained message is not
// replayed on every reconnect):
//
//	P/set/speed_limit_kib   KiB/s, integer >= 0 (0 = unlimited)
//	P/set/command_delay_ms  integer 0..60000
//	P/cmd/pause             a duration, 5 minutes to 24 hours: seconds, or with m or h suffix
//	P/cmd/resume, crawl, snapshot, retry_all     any non-empty payload
//
// Empty values are not published as topics (an empty retained payload deletes the topic).
package mqtt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"github.com/schorsch3000/u64-sync/internal/config"
	"github.com/schorsch3000/u64-sync/internal/copier"
	"github.com/schorsch3000/u64-sync/internal/crawler"
	"github.com/schorsch3000/u64-sync/internal/devconfig"
	"github.com/schorsch3000/u64-sync/internal/device"
	"github.com/schorsch3000/u64-sync/internal/snapshot"
	"github.com/schorsch3000/u64-sync/internal/store"
	"github.com/schorsch3000/u64-sync/internal/throttle"
	"github.com/schorsch3000/u64-sync/internal/verify"
)

type Deps struct {
	Cfg       config.MQTT
	Version   string
	Store     *store.Store
	Device    *device.Monitor
	Crawler   *crawler.Crawler
	Copier    *copier.Copier
	Snapshots *snapshot.Manager
	Verifier  *verify.Verifier
	Throttle  *throttle.Throttle
	DevConfig *devconfig.Syncer
	Roots     []string
}

type event struct {
	topic     string
	payload   string
	connected bool
}

type Bridge struct {
	d      Deps
	prefix string
	client paho.Client
	events chan event

	// Settle is how long after connecting we wait for retained messages before publishing
	// our own state; Tick is how often state is compared with what was published.
	Settle, Tick time.Duration

	// owned by the loop goroutine
	ready        bool
	restored     bool                // retained state was applied (first connection only)
	last         map[string]string   // what the broker holds, as far as we know
	stale        map[string]struct{} // retained config topics seen at startup
	power        string
	powerChanged time.Time
	lastForce    time.Time
	closeOnce    sync.Once
}

func New(d Deps) *Bridge {
	b := &Bridge{d: d, prefix: d.Cfg.Prefix, events: make(chan event, 1024),
		Settle: 2 * time.Second, Tick: 5 * time.Second, last: map[string]string{}, stale: map[string]struct{}{}}
	b.power = d.Store.GetKV("power_state")
	if t, err := time.Parse(time.RFC3339, d.Store.GetKV("power_changed")); err == nil {
		b.powerChanged = t
	}
	return b
}

func (b *Bridge) topic(rel string) string {
	if rel == "" {
		return b.prefix
	}
	return b.prefix + "/" + rel
}

func (b *Bridge) options() (*paho.ClientOptions, error) {
	c := b.d.Cfg
	o := paho.NewClientOptions().AddBroker(c.Broker).SetClientID(c.ClientID).
		SetCleanSession(true).SetKeepAlive(30*time.Second).SetPingTimeout(10*time.Second).
		SetAutoReconnect(true).SetConnectRetry(true).SetConnectRetryInterval(10*time.Second).
		SetMaxReconnectInterval(time.Minute).SetOrderMatters(true).
		SetWill(b.topic("online"), "false", 1, true)
	if c.Username != "" {
		o.SetUsername(c.Username).SetPassword(c.Password)
	}
	tc := &tls.Config{InsecureSkipVerify: c.TLSSkip}
	if c.TLSCA != "" {
		pem, err := os.ReadFile(c.TLSCA)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s: no certificates found", c.TLSCA)
		}
		tc.RootCAs = pool
	}
	o.SetTLSConfig(tc)
	o.SetOnConnectHandler(func(paho.Client) { b.push(event{connected: true}) })
	o.SetConnectionLostHandler(func(_ paho.Client, err error) { slog.Warn("mqtt connection lost", "err", err) })
	return o, nil
}

// push never blocks: the client's router goroutine must not stall.
func (b *Bridge) push(ev event) {
	select {
	case b.events <- ev:
	default:
		slog.Warn("mqtt: event queue full, dropping a message", "topic", ev.topic)
	}
}

func (b *Bridge) onMessage(_ paho.Client, m paho.Message) {
	b.push(event{topic: m.Topic(), payload: string(m.Payload())})
}

// Run connects (retrying while the broker is unreachable) and serves until ctx ends.
func (b *Bridge) Run(ctx context.Context) {
	opts, err := b.options()
	if err != nil {
		slog.Error("mqtt disabled", "err", err)
		return
	}
	b.client = paho.NewClient(opts)
	b.client.Connect() // retries in the background; the connect handler tells us when it worked
	slog.Info("mqtt started", "broker", b.d.Cfg.Broker, "prefix", b.prefix)

	tick := time.NewTicker(b.Tick)
	defer tick.Stop()
	var settle <-chan time.Time
	var queue []event
	for {
		select {
		case <-ctx.Done():
			b.shutdown()
			return
		case ev := <-b.events:
			switch {
			case ev.connected:
				b.ready, queue = false, nil
				b.onConnected()
				settle = time.After(b.Settle)
			case !b.ready:
				queue = append(queue, ev)
			default:
				b.handle(ev)
			}
		case <-settle:
			settle = nil
			b.finishSettle(queue)
			queue = nil
		case <-tick.C:
			if b.ready {
				b.publishState(false)
			}
		}
	}
}

func (b *Bridge) shutdown() {
	b.closeOnce.Do(func() {
		if b.client != nil && b.client.IsConnectionOpen() {
			b.client.Publish(b.topic("online"), 1, true, "false").WaitTimeout(2 * time.Second)
		}
		if b.client != nil {
			b.client.Disconnect(500)
		}
	})
}

func (b *Bridge) onConnected() {
	b.last = map[string]string{} // a new session: everything is published again
	filters := map[string]byte{
		b.topic("set/+"):                1,
		b.topic("cmd/+"):                1,
		b.topic("settings/+"):           1, // retained values restore settings after a restart
		b.topic("device/power"):         1,
		b.topic("device/power_changed"): 1,
		b.topic("paused_until"):         1,
	}
	if b.d.DevConfig != nil && b.d.DevConfig.Status().Enabled {
		filters[b.topic("config/#")] = 1 // to find topics of settings that no longer exist
	}
	if t := b.client.SubscribeMultiple(filters, b.onMessage); !t.WaitTimeout(10*time.Second) || t.Error() != nil {
		slog.Warn("mqtt subscribe failed", "err", t.Error())
	} else if st, ok := t.(*paho.SubscribeToken); ok {
		for topic, qos := range st.Result() {
			if qos == 0x80 { // the broker refuses it, typically an access rule
				slog.Warn("mqtt: broker refused subscription, settings and commands will not work there", "topic", topic)
			}
		}
	}
	if err := b.publish(b.topic("online"), "true"); err != nil {
		slog.Warn("mqtt: publish failed", "err", err)
	}
	slog.Info("mqtt connected")
}

// finishSettle applies what the broker held at startup (MQTT wins over local data), then
// handles the commands that arrived meanwhile, then publishes everything.
func (b *Bridge) finishSettle(queue []event) {
	var rest []event
	for _, ev := range queue {
		rel := strings.TrimPrefix(ev.topic, b.prefix+"/")
		switch {
		case !b.restored && strings.HasPrefix(rel, "settings/"):
			if err := b.applySetting(strings.TrimPrefix(rel, "settings/"), ev.payload); err != nil {
				slog.Warn("mqtt: ignoring retained setting", "topic", ev.topic, "value", ev.payload, "err", err)
			}
		case !b.restored && rel == "device/power":
			if ev.payload == "on" || ev.payload == "off" {
				b.power = ev.payload
				b.d.Store.SetKV("power_state", b.power)
			}
		case !b.restored && rel == "device/power_changed":
			if t, err := time.Parse(time.RFC3339, ev.payload); err == nil {
				b.powerChanged = t
				b.d.Store.SetKV("power_changed", ev.payload)
			}
		case !b.restored && rel == "paused_until":
			if t, err := time.Parse(time.RFC3339, ev.payload); err == nil && time.Until(t) > 0 && time.Until(t) <= throttle.MaxPause {
				b.d.Throttle.PauseFor(time.Until(t))
				slog.Info("mqtt: pause restored", "until", t)
			}
		case strings.HasPrefix(rel, "config/"):
			b.stale[ev.topic] = struct{}{}
		case strings.HasPrefix(rel, "set/") || strings.HasPrefix(rel, "cmd/"):
			rest = append(rest, ev)
		}
	}
	b.restored = true
	b.ready = true
	for _, ev := range rest {
		b.handle(ev)
	}
	b.publishState(true)
}

// publish sends one retained message and waits for the broker. Empty payload deletes the topic.
func (b *Bridge) publish(topic, payload string) error {
	t := b.client.Publish(topic, 1, true, payload)
	if !t.WaitTimeout(5 * time.Second) {
		return fmt.Errorf("publish %s: timeout", topic)
	}
	return t.Error()
}
