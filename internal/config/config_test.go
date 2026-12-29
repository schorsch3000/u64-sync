package config

import (
	"testing"
	"time"
)

func TestNormalizeRoots(t *testing.T) {
	got, err := NormalizeRoots([]string{"SD/", "/Flash"})
	if err != nil || got[0] != "/SD" || got[1] != "/Flash" {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range [][]string{{"/"}, {"/SD", "/SD/Games"}, {"/SD", "/SD"}, {}} {
		if _, err := NormalizeRoots(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestMQTTValidation(t *testing.T) {
	check := func(mod func(*MQTT)) error {
		c := Default()
		c.Device.Host = "x"
		c.MQTT.Enabled, c.MQTT.Broker = true, "tcp://broker:1883"
		mod(&c.MQTT)
		_, err := Validate(c)
		return err
	}
	if err := check(func(*MQTT) {}); err != nil {
		t.Fatalf("defaults must be valid: %v", err)
	}
	for _, ok := range []string{"u64", "home/u64", "a b", "Ü"} {
		if err := check(func(m *MQTT) { m.Prefix = ok }); err != nil {
			t.Errorf("prefix %q rejected: %v", ok, err)
		}
	}
	for _, b := range []string{"ssl://b:8883", "ws://b:80/mqtt", "wss://b/mqtt", "mqtt://b"} {
		if err := check(func(m *MQTT) { m.Broker = b }); err != nil {
			t.Errorf("broker %q rejected: %v", b, err)
		}
	}
	for name, mod := range map[string]func(*MQTT){
		"no broker":         func(m *MQTT) { m.Broker = "" },
		"no scheme":         func(m *MQTT) { m.Broker = "broker:1883" },
		"http":              func(m *MQTT) { m.Broker = "http://broker" },
		"no client id":      func(m *MQTT) { m.ClientID = "" },
		"empty prefix":      func(m *MQTT) { m.Prefix = "" },
		"wildcard +":        func(m *MQTT) { m.Prefix = "a/+" },
		"wildcard #":        func(m *MQTT) { m.Prefix = "#" },
		"leading slash":     func(m *MQTT) { m.Prefix = "/u64" },
		"trailing slash":    func(m *MQTT) { m.Prefix = "u64/" },
		"empty level":       func(m *MQTT) { m.Prefix = "a//b" },
		"broker topics ($)": func(m *MQTT) { m.Prefix = "$SYS/u64" },
		"republish too low": func(m *MQTT) { m.Republish = time.Second },
	} {
		if err := check(mod); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// disabled: nothing is checked
	c := Default()
	c.Device.Host = "x"
	c.MQTT.Prefix = "#"
	if _, err := Validate(c); err != nil {
		t.Fatalf("disabled MQTT validated: %v", err)
	}
}

func TestMQTTEnvOverrides(t *testing.T) {
	t.Setenv("U64_HOST", "x")
	t.Setenv("U64_MQTT_BROKER", "tcp://env:1883")
	t.Setenv("U64_MQTT_USER", "me")
	t.Setenv("U64_MQTT_PASSWORD", "pw")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.MQTT.Broker != "tcp://env:1883" || c.MQTT.Username != "me" || c.MQTT.Password != "pw" {
		t.Fatalf("%+v", c.MQTT)
	}
}
