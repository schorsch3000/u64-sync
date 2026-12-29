package mqtt

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/schorsch3000/u64-sync/internal/store"
)

func TestSecretKey(t *testing.T) {
	for k, want := range map[string]bool{
		"Network Password":      true,
		"WiFi Password":         true,
		"Pass phrase":           false, // no word we know; names on the device say "Password"
		"Passphrase":            true,
		"Shared Secret":         true,
		"API Token":             true,
		"WPA PSK":               true,
		"Encryption Key":        true,
		"Host Name":             false,
		"Keyboard Buffer":       false,
		"Joystick Swapper":      false,
		"UserPort Power Enable": false,
		"Time Server 1":         false,
	} {
		if got := secretKey(k); got != want {
			t.Errorf("secretKey(%q) = %v, want %v", k, got, want)
		}
	}
}

func TestMask(t *testing.T) {
	if mask("Network Password", "s3cret") != "**REDACTED**" {
		t.Fatal("secret not masked")
	}
	if mask("Network Password", "") != "" {
		t.Fatal("an empty secret must stay empty: it says nothing is set")
	}
	if mask("Host Name", "u64") != "u64" {
		t.Fatal("plain value changed")
	}
}

func TestSegmentAndFlatten(t *testing.T) {
	if segment("a/b+c#d") != "a_b_c_d" || segment("") != "_" || segment("SID Socket 1: PDsid") != "SID Socket 1: PDsid" {
		t.Fatal("segment")
	}
	got := flatten("u64", map[string]any{
		"active": true,
		"sync":   map[string]any{"files": 3, "pct": 12.5, "last": "", "name": " 0 dB"},
		"config": map[string]any{"Audio/Mixer": map[string]any{"Vol": " 0 dB"}},
	})
	want := map[string]string{
		"u64/active":                 "true",
		"u64/sync/files":             "3",
		"u64/sync/pct":               "12.5",
		"u64/sync/name":              " 0 dB",
		"u64/config/Audio_Mixer/Vol": " 0 dB",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if _, ok := got["u64/sync/last"]; ok {
		t.Fatal("empty value published: it would delete the topic")
	}
}

func TestParseSetting(t *testing.T) {
	for _, ok := range []string{"0", "5", " 200 ", "007", "1048576"} {
		if _, err := parseSetting(ok, 0, 1<<20); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", " ", "-1", "+1", "1.5", "1e3", "abc", "5 KiB", "1048577", "99999999999999999999", "0x10"} {
		if n, err := parseSetting(bad, 0, 1<<20); err == nil {
			t.Errorf("%q accepted as %d", bad, n)
		}
	}
}

func TestErrorList(t *testing.T) {
	if errorList(nil) != "[]" {
		t.Fatalf("empty list is %q", errorList(nil))
	}
	var got []failure
	js := errorList([]store.Problem{{Root: "/SD", Path: "a b/c.prg", Fails: 3, Err: "boom", NextTry: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Unix()}})
	if err := json.Unmarshal([]byte(js), &got); err != nil || len(got) != 1 {
		t.Fatalf("%v %s", err, js)
	}
	if got[0].File != "/SD/a b/c.prg" || got[0].Fails != 3 || got[0].Error != "boom" || got[0].NextTry != "2026-01-02T03:04:05Z" {
		t.Fatalf("%+v", got[0])
	}
	if strings.Contains(js, "null") {
		t.Fatal(js)
	}
}

func TestPercent(t *testing.T) {
	if percent(0, 0) != 0 || percent(1, 3) != 33.3 || percent(3, 3) != 100 {
		t.Fatal(percent(1, 3))
	}
}
