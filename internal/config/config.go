// Package config читає ті самі змінні середовища, що й сервер на NestJS.
// Порожня змінна означає "не задано": так їх передає docker compose.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"termigram-server/pb"
)

const (
	defaultURL        = "mqtt://broker.emqx.io:1883"
	defaultPrefix     = "tg/1a352404-1d5f-464d-b4c0-e55b77cd3d0c"
	defaultICEServers = `[{"urls":"stun:stun.l.google.com:19302"}]`
)

type Config struct {
	Port       string
	Production bool
	RedisURL   string
	MQTT       MQTT
	DB         DB
	Mail       Mail
	ICEServers []*pb.IceServer

	LoginMaxAttempts int // невдалих входів в один акаунт за LoginWindow
	LoginWindow      time.Duration
}

type MQTT struct {
	URL                string // без логіна і пароля, із портом
	Username, Password string
	ClientID           string
	TopicPrefix        string
	RequestTopic       string // <prefix>/<handshake|session>/<id>/req
	SharedGroup        string
}

type DB struct {
	Postgres                             bool
	Host, Port, Username, Password, Name string
	SQLitePath                           string
	AutoMigrate                          bool
}

type Mail struct {
	Host, Port, User, Password, From string
}

// Load читає конфігурацію; env — зазвичай os.Getenv.
func Load(env func(string) string) (*Config, error) {
	or := func(name, fallback string) string {
		if v := env(name); v != "" {
			return v
		}
		return fallback
	}
	c := &Config{
		Port:       or("PORT", "3000"),
		Production: env("NODE_ENV") == "production",
		RedisURL:   env("REDIS_URL"),
		DB:         LoadDB(env),
		Mail: Mail{
			Host: env("SMTP_HOST"), Port: or("SMTP_PORT", "587"), User: env("SMTP_USER"), Password: env("SMTP_PASS"),
			From: or("MAIL_FROM", or("SMTP_USER", "termigram@localhost")),
		},
	}
	var err error
	if c.MQTT, err = loadMQTT(env, or); err != nil {
		return nil, err
	}
	positive := func(name string, fallback int) (n int) {
		n, parseErr := strconv.Atoi(or(name, strconv.Itoa(fallback)))
		if parseErr != nil || n < 1 || n > 999999 {
			err = fmt.Errorf("%s must be a whole number from 1 to 999999", name)
		}
		return n
	}
	c.LoginMaxAttempts = positive("LOGIN_MAX_ATTEMPTS", 5)
	c.LoginWindow = time.Duration(positive("LOGIN_WINDOW_MINUTES", 10)) * time.Minute
	if err != nil {
		return nil, err
	}
	c.ICEServers, err = parseICEServers(env("WEBRTC_ICE_SERVERS"))
	return c, err
}

func LoadDB(env func(string) string) DB {
	port := env("DB_PORT")
	if port == "" {
		port = "5432"
	}
	return DB{
		Postgres: env("DB_TYPE") == "postgres",
		Host:     env("DB_HOST"), Port: port, Username: env("DB_USERNAME"), Password: env("DB_PASSWORD"), Name: env("DB_DATABASE"),
		SQLitePath:  "data/termigram.db",
		AutoMigrate: env("DB_AUTO_MIGRATE") != "false",
	}
}

func loadMQTT(env func(string) string, or func(string, string) string) (m MQTT, err error) {
	// MQTT_BROKER_URL і APP_PREFIX — попередні назви MQTT_URL і MQTT_TOPIC_PREFIX
	prefix := strings.Trim(strings.TrimSpace(or("MQTT_TOPIC_PREFIX", or("APP_PREFIX", defaultPrefix))), "/")
	if prefix == "" || strings.ContainsAny(prefix, "+# \t\r\n") || strings.HasPrefix(prefix, "$") {
		return m, errors.New(`MQTT_TOPIC_PREFIX must be a plain topic without "+", "#" or spaces, e.g. termigram/prod`)
	}
	group := env("MQTT_SHARED_GROUP")
	if group != "" {
		if strings.ContainsAny(group, "/+# \t\r\n") {
			return m, errors.New(`MQTT_SHARED_GROUP must not contain "/", "+", "#" or spaces`)
		}
		// Запити однієї сесії потрапляють на різні екземпляри, тож їм потрібні спільні сесії та БД
		if env("REDIS_URL") == "" || env("DB_TYPE") != "postgres" {
			return m, errors.New("MQTT_SHARED_GROUP (several server instances) requires REDIS_URL and DB_TYPE=postgres")
		}
	}

	raw, err := url.Parse(or("MQTT_URL", or("MQTT_BROKER_URL", defaultURL)))
	if err != nil || raw.Hostname() == "" {
		return m, errors.New("MQTT_URL must be a URL like mqtt://host:1883") // без значення: у ньому може бути пароль
	}
	if raw.Port() == "" {
		port, ok := map[string]string{"mqtt": "1883", "tcp": "1883", "mqtts": "8883", "ssl": "8883", "ws": "80", "wss": "443"}[raw.Scheme]
		if !ok {
			return m, fmt.Errorf("MQTT_URL: unknown scheme %q", raw.Scheme)
		}
		raw.Host += ":" + port
	}
	password, _ := raw.User.Password()
	m.Username, m.Password = or("MQTT_USERNAME", raw.User.Username()), or("MQTT_PASSWORD", password)
	raw.User = nil
	m.URL = raw.String()

	// Брокер від'єднує попереднього клієнта з тим самим ID, тому ID завжди унікальний
	host, _ := os.Hostname()
	suffix := make([]byte, 3)
	rand.Read(suffix)
	m.ClientID = fmt.Sprintf("%s-%s-%s", or("MQTT_CLIENT_ID", "termigram-server"), host, hex.EncodeToString(suffix))
	m.TopicPrefix, m.SharedGroup, m.RequestTopic = prefix, group, prefix+"/+/+/req"
	if group != "" {
		m.RequestTopic = "$share/" + group + "/" + m.RequestTopic
	}
	return m, nil
}

var iceURL = regexp.MustCompile(`^(stun|turn)s?:\S+$`)

// parseICEServers: помилка зупиняє запуск, інакше секретні чати не працювали б без видимої причини.
func parseICEServers(raw string) ([]*pb.IceServer, error) {
	// Без самого значення: у ньому може бути пароль TURN
	fail := func(reason string) ([]*pb.IceServer, error) {
		return nil, fmt.Errorf("WEBRTC_ICE_SERVERS %s, e.g. %s", reason, defaultICEServers)
	}
	if raw = strings.TrimSpace(raw); raw == "" {
		raw = defaultICEServers
	}
	if !json.Valid([]byte(raw)) {
		return fail("must be valid JSON")
	}
	var items []json.RawMessage
	if raw[0] != '[' || json.Unmarshal([]byte(raw), &items) != nil {
		return fail("must be a JSON array")
	}
	servers := []*pb.IceServer{}
	for _, item := range items {
		var s struct {
			URLs                 json.RawMessage `json:"urls"`
			Username, Credential string
		}
		var urls []string
		var one string
		if json.Unmarshal(item, &s) != nil {
			return fail("has an invalid item")
		}
		if json.Unmarshal(s.URLs, &one) == nil && one != "" {
			urls = []string{one}
		} else if json.Unmarshal(s.URLs, &urls) != nil || len(urls) == 0 {
			return fail(`must have stun: or turn: "urls" in every item`)
		}
		for _, u := range urls {
			if !iceURL.MatchString(u) {
				return fail(`must have stun: or turn: "urls" in every item`)
			}
			if strings.HasPrefix(u, "turn") && (s.Username == "" || s.Credential == "") {
				return fail(`needs "username" and "credential" for turn: servers`)
			}
		}
		servers = append(servers, &pb.IceServer{Urls: urls, Username: s.Username, Credential: s.Credential})
	}
	return servers, nil
}
