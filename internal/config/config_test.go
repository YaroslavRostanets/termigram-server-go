package config

import (
	"strings"
	"testing"
	"time"
)

func load(vars map[string]string) (*Config, error) {
	return Load(func(name string) string { return vars[name] })
}

func TestMQTT(t *testing.T) {
	c, err := load(map[string]string{"MQTT_BROKER_URL": "mqtt://u:p@old", "APP_PREFIX": "/tg/a/"})
	if err != nil || c.MQTT.URL != "mqtt://old:1883" || c.MQTT.Username != "u" || c.MQTT.Password != "p" || c.MQTT.RequestTopic != "tg/a/+/+/req" {
		t.Fatalf("%+v %v", c, err)
	}
	c, _ = load(map[string]string{"MQTT_URL": "mqtts://new", "MQTT_BROKER_URL": "mqtt://old", "MQTT_USERNAME": "x"})
	if c.MQTT.URL != "mqtts://new:8883" || c.MQTT.Username != "x" {
		t.Fatalf("%+v", c.MQTT)
	}
	for _, prefix := range []string{"a/+", "#", "a b", "/", "$share/x"} {
		if _, err := load(map[string]string{"MQTT_TOPIC_PREFIX": prefix}); err == nil {
			t.Errorf("prefix %q accepted", prefix)
		}
	}
	shared := map[string]string{"MQTT_TOPIC_PREFIX": "a", "MQTT_SHARED_GROUP": "g", "DB_TYPE": "postgres", "REDIS_URL": "redis://r"}
	if c, err = load(shared); err != nil || c.MQTT.RequestTopic != "$share/g/a/+/+/req" {
		t.Fatalf("%+v %v", c, err)
	}
	shared["REDIS_URL"] = ""
	if _, err = load(shared); err == nil {
		t.Error("a shared group without Redis accepted")
	}
}

func TestICEServers(t *testing.T) {
	for _, raw := range []string{"", "[]", `[{"urls":["turn:t:1","turns:t:2"],"username":"u","credential":"p"}]`} {
		if _, err := parseICEServers(raw); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	for _, raw := range []string{"{", "{}", "[{}]", "[null]", `[{"urls":"http://x"}]`, `[{"urls":"turn:x","username":"hunter2"}]`} {
		if _, err := parseICEServers(raw); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestLoginLimit(t *testing.T) {
	c, err := load(map[string]string{"LOGIN_MAX_ATTEMPTS": ""})
	if err != nil || c.LoginMaxAttempts != 5 || c.LoginWindow != 10*time.Minute {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = load(map[string]string{"LOGIN_MAX_ATTEMPTS": "3", "LOGIN_WINDOW_MINUTES": "1"})
	if err != nil || c.LoginMaxAttempts != 3 || c.LoginWindow != time.Minute {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []string{"0", "-1", "5.5", "many"} {
		if _, err := load(map[string]string{"LOGIN_WINDOW_MINUTES": bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
