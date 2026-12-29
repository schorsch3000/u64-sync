package mqtt

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	mochi "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"

	"github.com/schorsch3000/u64-sync/internal/config"
	"github.com/schorsch3000/u64-sync/internal/copier"
	"github.com/schorsch3000/u64-sync/internal/crawler"
	"github.com/schorsch3000/u64-sync/internal/devconfig"
	"github.com/schorsch3000/u64-sync/internal/device"
	"github.com/schorsch3000/u64-sync/internal/mirror"
	"github.com/schorsch3000/u64-sync/internal/snapshot"
	"github.com/schorsch3000/u64-sync/internal/store"
	"github.com/schorsch3000/u64-sync/internal/throttle"
	"github.com/schorsch3000/u64-sync/internal/verify"
)

const prefix = "u64test"

// startBroker runs an in-process MQTT broker (retained messages included).
func startBroker(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	s := mochi.New(&mochi.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := s.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AddListener(listeners.NewTCP(listeners.Config{ID: "t", Address: addr})); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(func() { s.Close() })
	url := "tcp://" + addr
	eventually(t, "broker up", func() bool {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			c.Close()
		}
		return err == nil
	})
	return url
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

var clientSeq int

func dial(t *testing.T, url string) paho.Client {
	t.Helper()
	clientSeq++
	c := paho.NewClient(paho.NewClientOptions().AddBroker(url).SetClientID(fmt.Sprintf("test-%d", clientSeq)).SetCleanSession(true))
	if tok := c.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("test client: %v", tok.Error())
	}
	t.Cleanup(func() { c.Disconnect(100) })
	return c
}

// retainedOnBroker is what a new subscriber receives right away: the retained messages.
func retainedOnBroker(t *testing.T, url string) map[string]string {
	t.Helper()
	c := dial(t, url)
	var mu sync.Mutex
	got := map[string]string{}
	// "prefix/#" also matches "prefix" itself on a real broker; the embedded one needs both
	tok := c.SubscribeMultiple(map[string]byte{prefix + "/#": 1, prefix: 1}, func(_ paho.Client, m paho.Message) {
		if m.Retained() {
			mu.Lock()
			got[m.Topic()] = string(m.Payload())
			mu.Unlock()
		}
	})
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatal(tok.Error())
	}
	time.Sleep(250 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	out := map[string]string{}
	for k, v := range got {
		out[k] = v
	}
	return out
}

func publish(t *testing.T, url, topic, payload string, retain bool) {
	t.Helper()
	c := dial(t, url)
	if tok := c.Publish(topic, 1, retain, payload); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatal(tok.Error())
	}
}

type fixture struct {
	b      *Bridge
	st     *store.Store
	th     *throttle.Throttle
	cr     *crawler.Crawler
	cp     *copier.Copier
	dc     *devconfig.Syncer
	dev    *device.Monitor
	rest   *httptest.Server
	cancel context.CancelFunc
	done   chan struct{}
}

type fixtureOpts struct {
	configEnabled bool
	st            *store.Store
	republish     time.Duration
}

// restHandler imitates the parts of the Ultimate's REST API the program uses.
func restHandler(cats map[string]string, order []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/version":
			w.Write([]byte(`{ "version" : "1.0", "errors" : [  ] }`))
		case r.URL.Path == "/v1/info":
			w.Write([]byte(`{ "product" : "Ultimate 64-II", "firmware_version" : "3.16", "hostname" : "u64-test", "unique_id" : "77E73E", "errors" : [  ] }`))
		case r.URL.Path == "/v1/configs":
			names, _ := json.Marshal(order)
			w.Write([]byte(`{ "categories" : ` + string(names) + `, "errors" : [  ] }`))
		case strings.HasPrefix(r.URL.Path, "/v1/configs/"):
			cat := strings.TrimPrefix(r.URL.Path, "/v1/configs/")
			name, _ := json.Marshal(cat)
			w.Write([]byte(`{ ` + string(name) + ` : ` + cats[cat] + `, "errors" : [  ] }`))
		default:
			http.NotFound(w, r)
		}
	})
}

func newFixture(t *testing.T, url string, o fixtureOpts) *fixture {
	t.Helper()
	d := t.TempDir()
	st := o.st
	if st == nil {
		var err error
		if st, err = store.Open(filepath.Join(d, "db")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
	}
	cfg := config.Default()
	cfg.DeviceConfig.Enabled = o.configEnabled
	mir := &mirror.Mirror{Current: filepath.Join(d, "cur"), Tmp: filepath.Join(d, "tmp")}
	rest := httptest.NewServer(restHandler(map[string]string{
		"Network Settings":    `{ "Host Name" : "u64", "Network Password" : "s3cret", "WiFi Password" : "" }`,
		"SID Socket 1: PDsid": `{ "Volume" : "+1 dB" }`,
		"A/B":                 `{ "x+y" : "1" }`,
	}, []string{"Network Settings", "SID Socket 1: PDsid", "A/B"}))
	t.Cleanup(rest.Close)
	dev := device.New("127.0.0.1", rest.Listener.Addr().(*net.TCPAddr).Port, "", time.Second)
	th := throttle.New(200*1024, 200*time.Millisecond)
	cp := copier.New(cfg, st, dev, th, mir)
	cr := crawler.New(cfg, st, dev, th, mir, cp.Wake)
	dc := devconfig.New(cfg.DeviceConfig, dev, mir, th)

	mc := config.Default().MQTT
	mc.Enabled, mc.Broker, mc.Prefix = true, url, prefix
	if o.republish > 0 {
		mc.Republish = o.republish
	}
	b := New(Deps{Cfg: mc, Version: "v-test", Store: st, Device: dev, Crawler: cr, Copier: cp,
		Snapshots: snapshot.New(cfg, st, mir), Verifier: verify.New(cfg.Verify, st, mir, cp.Wake),
		Throttle: th, DevConfig: dc, Roots: []string{"/SD", "/Flash"}})
	b.Settle, b.Tick = 150*time.Millisecond, 50*time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	f := &fixture{b: b, st: st, th: th, cr: cr, cp: cp, dc: dc, dev: dev, rest: rest, cancel: cancel, done: make(chan struct{})}
	go dev.Run(ctx, 50*time.Millisecond)
	if o.configEnabled {
		if _, _, err := dc.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	go func() { defer close(f.done); b.Run(ctx) }()
	t.Cleanup(f.stop)
	return f
}

func (f *fixture) stop() {
	f.cancel()
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
	}
}

func get(t *testing.T, url, topic string) (string, bool) {
	t.Helper()
	full := prefix
	if topic != "" {
		full += "/" + topic
	}
	v, ok := retainedOnBroker(t, url)[full]
	return v, ok
}

func waitTopic(t *testing.T, url, topic, want string) {
	t.Helper()
	var last string
	eventually(t, fmt.Sprintf("%s = %q (last %q)", topic, want, last), func() bool {
		v, ok := get(t, url, topic)
		last = v
		return ok && v == want
	})
}

func waitGone(t *testing.T, url, topic string) {
	t.Helper()
	eventually(t, topic+" removed", func() bool { _, ok := get(t, url, topic); return !ok })
}

func seedFiles(t *testing.T, st *store.Store) {
	t.Helper()
	files := []store.File{{Root: "/SD", Path: "a", Size: 10, MTime: 1}, {Root: "/SD", Path: "b", Size: 20, MTime: 1}, {Root: "/SD", Path: "c", Size: 30, MTime: 1}}
	if err := st.Upsert(files, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkBackedUp(files[0], "x"); err != nil {
		t.Fatal(err)
	}
	if err := st.Fail(files[1], fmt.Errorf("boom")); err != nil {
		t.Fatal(err)
	}
	st.SetKV("complete_at", "2026-05-06T07:08:09Z")
}

func TestPublishesStatusTree(t *testing.T) {
	url := startBroker(t)
	f := newFixture(t, url, fixtureOpts{})
	seedFiles(t, f.st)
	waitTopic(t, url, "sync/files", "3")

	all := retainedOnBroker(t, url)
	for topic, want := range map[string]string{
		"online":                    "true",
		"active":                    "true",
		"service/version":           "v-test",
		"device/power":              "on",
		"device/product":            "Ultimate 64-II",
		"device/firmware_version":   "3.16",
		"device/hostname":           "u64-test",
		"device/unique_id":          "77E73E",
		"sync/roots":                "/SD,/Flash",
		"sync/bytes":                "60",
		"sync/backed_up_files":      "1",
		"sync/backed_up_percent":    "33.3",
		"sync/pending":              "2",
		"sync/pending_bytes":        "50",
		"sync/failing":              "1",
		"sync/last_complete_sync":   "2026-05-06T07:08:09Z",
		"snapshots/enabled":         "false",
		"snapshots/count":           "0",
		"verify/enabled":            "true",
		"settings/speed_limit_kib":  "200",
		"settings/command_delay_ms": "200",
	} {
		if got, ok := all[prefix+"/"+topic]; !ok || got != want {
			t.Errorf("%s = %q (present %v), want %q", topic, got, ok, want)
		}
	}
	if _, ok := all[prefix+"/device/power_changed"]; !ok {
		t.Error("power_changed missing")
	}
	for _, absent := range []string{"paused_until", "sync/deletion_brake", "sync/crawler_error"} {
		if v, ok := all[prefix+"/"+absent]; ok {
			t.Errorf("%s published as %q: empty values must not be", absent, v)
		}
	}
	// nothing that is only runtime detail
	for topic := range all {
		for _, bad := range []string{"current", "rate", "done_bytes", "dir"} {
			if strings.HasSuffix(topic, "/"+bad) {
				t.Errorf("runtime topic %s published", topic)
			}
		}
	}

	// the whole status as one JSON at exactly the prefix
	var doc map[string]any
	if err := json.Unmarshal([]byte(all[prefix]), &doc); err != nil {
		t.Fatalf("%q: %v", all[prefix], err)
	}
	if doc["active"] != true || doc["paused_until"] != "" {
		t.Errorf("doc: %v", doc)
	}
	if sync, _ := doc["sync"].(map[string]any); sync["files"] != float64(3) || sync["pending"] != float64(2) {
		t.Errorf("doc sync: %v", sync)
	}
	if dev, _ := doc["device"].(map[string]any); dev["power"] != "on" || dev["product"] != "Ultimate 64-II" {
		t.Errorf("doc device: %v", dev)
	}

	// the error list is JSON, one entry per failing file
	var errs []failure
	if err := json.Unmarshal([]byte(all[prefix+"/errors"]), &errs); err != nil || len(errs) != 1 || errs[0].File != "/SD/b" || errs[0].Error != "boom" || errs[0].Fails != 1 {
		t.Fatalf("errors: %v %s", err, all[prefix+"/errors"])
	}

	// a change shows up without restart
	f.st.SetKV("complete_at", "2027-01-01T00:00:00Z")
	waitTopic(t, url, "sync/last_complete_sync", "2027-01-01T00:00:00Z")
	f.st.Forget(store.File{Root: "/SD", Path: "b"}) // only deleted ones; failing stays
	st := f.st
	st.ForgetFailing()
	waitTopic(t, url, "errors", "[]")
	waitTopic(t, url, "sync/failing", "0")
}

func TestErrorListIsCapped(t *testing.T) {
	url := startBroker(t)
	f := newFixture(t, url, fixtureOpts{})
	var files []store.File
	for i := 0; i < 130; i++ {
		files = append(files, store.File{Root: "/SD", Path: fmt.Sprintf("f%03d", i), Size: 1, MTime: 1})
	}
	f.st.Upsert(files, 1)
	for _, file := range files {
		f.st.Fail(file, fmt.Errorf("e"))
	}
	waitTopic(t, url, "sync/failing", "130")
	var errs []failure
	v, _ := get(t, url, "errors")
	if err := json.Unmarshal([]byte(v), &errs); err != nil || len(errs) != maxErrors {
		t.Fatalf("%d errors listed (%v), want %d", len(errs), err, maxErrors)
	}
}

func TestSettingsReadWriteAndInvalidValues(t *testing.T) {
	url := startBroker(t)
	f := newFixture(t, url, fixtureOpts{})
	waitTopic(t, url, "settings/speed_limit_kib", "200")

	// a valid write, not retained: applied, stored for restarts, and made permanent (retained state)
	publish(t, url, prefix+"/set/speed_limit_kib", "50", false)
	eventually(t, "speed applied", func() bool { bps, _ := f.th.Settings(); return bps == 50*1024 })
	waitTopic(t, url, "settings/speed_limit_kib", "50")
	if f.st.GetKV("throttle_bps") != "51200" {
		t.Fatalf("not stored locally: %q", f.st.GetKV("throttle_bps"))
	}
	waitGone(t, url, "set/speed_limit_kib") // consumed
	publish(t, url, prefix+"/set/command_delay_ms", "350", false)
	eventually(t, "delay applied", func() bool { _, d := f.th.Settings(); return d == 350*time.Millisecond })
	waitTopic(t, url, "settings/command_delay_ms", "350")
	if bps, _ := f.th.Settings(); bps != 50*1024 {
		t.Fatalf("setting the delay changed the speed: %d", bps)
	}

	// invalid values are ignored and the last good value is written again, even over garbage
	for _, bad := range []string{"-5", "abc", "1.5", "99999999999", "5 KiB", "0x10"} {
		publish(t, url, prefix+"/settings/speed_limit_kib", "garbage", true) // somebody damaged the state topic
		publish(t, url, prefix+"/set/speed_limit_kib", bad, false)
		waitTopic(t, url, "settings/speed_limit_kib", "50")
		if bps, _ := f.th.Settings(); bps != 50*1024 {
			t.Fatalf("%q changed the speed to %d", bad, bps)
		}
		waitGone(t, url, "set/speed_limit_kib")
	}
	publish(t, url, prefix+"/set/command_delay_ms", "-1", false)
	waitTopic(t, url, "settings/command_delay_ms", "350")
	publish(t, url, prefix+"/set/command_delay_ms", "70000", false) // above the UI's own limit
	waitTopic(t, url, "settings/command_delay_ms", "350")
	publish(t, url, prefix+"/set/nonsense", "1", false) // unknown: ignored, and removed
	waitGone(t, url, "set/nonsense")

	// zero means unlimited
	publish(t, url, prefix+"/set/speed_limit_kib", "0", false)
	waitTopic(t, url, "settings/speed_limit_kib", "0")
}

func TestRetainedInputIsConsumedOnce(t *testing.T) {
	url := startBroker(t)
	// left behind on the broker before the service starts (or while it was down)
	publish(t, url, prefix+"/set/command_delay_ms", "123", true)
	publish(t, url, prefix+"/cmd/crawl", "1", true)

	f := newFixture(t, url, fixtureOpts{})
	eventually(t, "retained set applied", func() bool { _, d := f.th.Settings(); return d == 123*time.Millisecond })
	eventually(t, "retained command issued", func() bool { return len(f.cr.Trigger) == 1 })
	waitGone(t, url, "set/command_delay_ms")
	waitGone(t, url, "cmd/crawl")
	f.stop()

	// a second start must not issue them again
	f2 := newFixture(t, url, fixtureOpts{})
	waitTopic(t, url, "online", "true")
	time.Sleep(400 * time.Millisecond)
	if len(f2.cr.Trigger) != 0 {
		t.Fatal("retained command replayed on the next start")
	}
	if _, d := f2.th.Settings(); d != 123*time.Millisecond {
		// the setting itself persists as retained state, which is how it survives
		t.Fatalf("setting lost: %v", d)
	}

	// retained while running: the broker does not tell us, so it is deleted anyway
	publish(t, url, prefix+"/cmd/crawl", "1", true)
	eventually(t, "command issued", func() bool { return len(f2.cr.Trigger) == 1 })
	waitGone(t, url, "cmd/crawl")
}

func TestPauseAndResumeCommands(t *testing.T) {
	url := startBroker(t)
	f := newFixture(t, url, fixtureOpts{})
	waitTopic(t, url, "active", "true")

	for _, bad := range []string{"4m", "1", "299", "abc", "-30m", "25h", "0", "1e9"} {
		publish(t, url, prefix+"/cmd/pause", bad, false)
		waitGone(t, url, "cmd/pause")
		if f.th.Paused() {
			t.Fatalf("%q paused the service", bad)
		}
	}
	waitTopic(t, url, "active", "true")
	if _, ok := get(t, url, "paused_until"); ok {
		t.Fatal("paused_until published while active")
	}

	publish(t, url, prefix+"/cmd/pause", "0.5h", false)
	eventually(t, "paused", func() bool { return f.th.Paused() })
	if left := time.Until(f.th.PausedUntil()); left < 29*time.Minute || left > 30*time.Minute {
		t.Fatalf("paused for %v", left)
	}
	waitTopic(t, url, "active", "false")
	until, _ := get(t, url, "paused_until")
	if tt, err := time.Parse(time.RFC3339, until); err != nil || time.Until(tt) < 29*time.Minute {
		t.Fatalf("paused_until %q (%v)", until, err)
	}
	var doc map[string]any
	js, _ := get(t, url, "")
	json.Unmarshal([]byte(js), &doc)
	if doc["active"] != false || doc["paused_until"] != until {
		t.Fatalf("whole status disagrees: %v", doc)
	}

	publish(t, url, prefix+"/cmd/resume", "1", false)
	eventually(t, "resumed", func() bool { return !f.th.Paused() })
	waitTopic(t, url, "active", "true")
	waitGone(t, url, "paused_until")

	// seconds, minutes and hours with fractions
	for in, min := range map[string]time.Duration{"600": 9 * time.Minute, "7.5m": 7 * time.Minute, "2h": 119 * time.Minute} {
		publish(t, url, prefix+"/cmd/pause", in, false)
		eventually(t, in, func() bool { return f.th.Paused() && time.Until(f.th.PausedUntil()) > min })
		f.th.Resume()
		waitTopic(t, url, "active", "true")
	}
}

func TestPauseFromOtherSourcesIsPublishedAndExpires(t *testing.T) {
	url := startBroker(t)
	f := newFixture(t, url, fixtureOpts{})
	waitTopic(t, url, "active", "true")
	f.th.PauseFor(1500 * time.Millisecond) // like the web UI, but short
	waitTopic(t, url, "active", "false")
	waitTopic(t, url, "active", "true") // ended by itself
	waitGone(t, url, "paused_until")
}

func TestRetryAllCommand(t *testing.T) {
	url := startBroker(t)
	f := newFixture(t, url, fixtureOpts{})
	seedFiles(t, f.st)
	if p, _ := f.st.Problems(5); len(p) != 1 || p[0].NextTry == 0 {
		t.Fatalf("setup: %+v", p)
	}
	publish(t, url, prefix+"/cmd/retry_all", "1", false)
	eventually(t, "backoff skipped", func() bool { p, _ := f.st.Problems(5); return len(p) == 1 && p[0].NextTry == 0 })
	eventually(t, "copier woken", func() bool { return len(f.cp.Wake) == 1 })
}

func TestStartupMQTTWinsOverLocalData(t *testing.T) {
	url := startBroker(t)
	until := time.Now().Add(40 * time.Minute).UTC().Format(time.RFC3339)
	for topic, v := range map[string]string{
		"settings/speed_limit_kib":  "77",
		"settings/command_delay_ms": "-4", // damaged: local value stays
		"device/power":              "on",
		"device/power_changed":      "2020-01-02T03:04:05Z",
		"paused_until":              until,
	} {
		publish(t, url, prefix+"/"+topic, v, true)
	}
	f := newFixture(t, url, fixtureOpts{}) // local: 200 KiB/s, 200 ms, power unknown, not paused
	waitTopic(t, url, "settings/command_delay_ms", "200")

	if bps, d := f.th.Settings(); bps != 77*1024 || d != 200*time.Millisecond {
		t.Fatalf("settings %d / %v", bps, d)
	}
	if f.st.GetKV("throttle_bps") != "78848" {
		t.Fatalf("not stored locally: %q", f.st.GetKV("throttle_bps"))
	}
	waitTopic(t, url, "settings/speed_limit_kib", "77")
	waitTopic(t, url, "device/power_changed", "2020-01-02T03:04:05Z") // same power state: the old time stays
	if !f.th.Paused() || time.Until(f.th.PausedUntil()) < 39*time.Minute {
		t.Fatal("pause not restored")
	}
	waitTopic(t, url, "active", "false")
	waitTopic(t, url, "paused_until", until)
}

func TestPowerChangeIsTracked(t *testing.T) {
	url := startBroker(t)
	publish(t, url, prefix+"/device/power", "off", true)
	publish(t, url, prefix+"/device/power_changed", "2020-01-02T03:04:05Z", true)
	f := newFixture(t, url, fixtureOpts{})

	// the device is up but was last published as off: the change is noticed now
	waitTopic(t, url, "device/power", "on")
	v, _ := get(t, url, "device/power_changed")
	if tt, err := time.Parse(time.RFC3339, v); err != nil || time.Since(tt) > time.Minute {
		t.Fatalf("power_changed %q (%v)", v, err)
	}
	if f.st.GetKV("power_state") != "on" {
		t.Fatalf("power state not kept locally: %q", f.st.GetKV("power_state"))
	}
	first := v

	f.rest.Close() // device off
	waitTopic(t, url, "device/power", "off")
	eventually(t, "power_changed moved", func() bool { v, _ := get(t, url, "device/power_changed"); return v != "" && v >= first })
	var doc map[string]map[string]any
	js, _ := get(t, url, "")
	json.Unmarshal([]byte(js), &doc)
	if doc["device"]["power"] != "off" || doc["device"]["product"] != "Ultimate 64-II" {
		t.Fatalf("device in doc: %v", doc["device"])
	}
}

func TestDeviceConfigIsPublishedMasked(t *testing.T) {
	url := startBroker(t)
	// retained leftovers of a setting that no longer exists, and an unrelated topic
	publish(t, url, prefix+"/config/Old Category/gone", "1", true)
	publish(t, url, prefix+"/config/Network Settings/Removed Item", "1", true)

	f := newFixture(t, url, fixtureOpts{configEnabled: true})
	waitTopic(t, url, "config/Network Settings/Host Name", "u64")

	all := retainedOnBroker(t, url)
	if all[prefix+"/config/Network Settings/Network Password"] != "**REDACTED**" {
		t.Errorf("password published as %q", all[prefix+"/config/Network Settings/Network Password"])
	}
	if v, ok := all[prefix+"/config/Network Settings/WiFi Password"]; ok {
		t.Errorf("an empty secret published as %q", v)
	}
	if all[prefix+"/config/SID Socket 1: PDsid/Volume"] != "+1 dB" {
		t.Errorf("category with colon and spaces: %v", all)
	}
	if all[prefix+"/config/A_B/x_y"] != "1" {
		t.Errorf("topic characters not made safe: %v", all)
	}
	for topic, v := range all {
		if strings.Contains(v, "s3cret") {
			t.Errorf("secret leaked at %s", topic)
		}
	}
	waitGone(t, url, "config/Old Category/gone")
	waitGone(t, url, "config/Network Settings/Removed Item")

	var doc struct {
		Config map[string]map[string]string `json:"config"`
	}
	if err := json.Unmarshal([]byte(all[prefix]), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Config["Network Settings"]["Network Password"] != "**REDACTED**" || doc.Config["Network Settings"]["WiFi Password"] != "" || doc.Config["Network Settings"]["Host Name"] != "u64" {
		t.Errorf("config in the whole status: %v", doc.Config)
	}
	if strings.Contains(all[prefix], "s3cret") {
		t.Error("secret leaked in the whole status")
	}
	_ = f
}

func TestOnlineIsFalseAfterShutdown(t *testing.T) {
	url := startBroker(t)
	f := newFixture(t, url, fixtureOpts{})
	waitTopic(t, url, "online", "true")
	f.stop()
	waitTopic(t, url, "online", "false")
}

func TestReconnectRepublishesEverything(t *testing.T) {
	url := startBroker(t)
	newFixture(t, url, fixtureOpts{republish: 700 * time.Millisecond})
	waitTopic(t, url, "sync/files", "0")
	// the broker lost a retained topic (restart without persistence, manual cleanup)
	publish(t, url, prefix+"/sync/files", "", true)
	waitGone(t, url, "sync/files")
	// a periodic full republish heals it
	waitTopic(t, url, "sync/files", "0")
}
