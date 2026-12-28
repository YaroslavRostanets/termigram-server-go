// Package mqtt — з'єднання з брокером: підписка на запити клієнтів і публікація відповідей.
package mqtt

import (
	"log/slog"
	"math"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"termigram-server/internal/config"
	"termigram-server/internal/logger"
)

const (
	retryInterval = 2 * time.Second
	subscribeWait = 10 * time.Second
	subackFailure = 0x80
)

type Gateway struct {
	cfg        config.MQTT
	client     paho.Client
	subscribed atomic.Bool

	mu        sync.Mutex
	lostAt    time.Time
	attempts  uint
	lastError string
}

func NewGateway(cfg config.MQTT) *Gateway { return &Gateway{cfg: cfg} }

// Start під'єднується у фоні: недоступний брокер не зупиняє сервер. handler не повинен блокувати.
func (g *Gateway) Start(handler func(topic string, payload []byte)) {
	opts := paho.NewClientOptions().
		AddBroker(g.cfg.URL).
		SetClientID(g.cfg.ClientID).
		SetUsername(g.cfg.Username).
		SetPassword(g.cfg.Password).
		SetProtocolVersion(4).
		SetCleanSession(true).
		SetKeepAlive(60 * time.Second).
		SetCustomOpenConnectionFn(dial).
		SetLogger(slog.New(slog.DiscardHandler)). // типовий логер форматує кожен пакет і викидає результат
		SetConnectRetry(true).
		SetConnectRetryInterval(retryInterval).
		SetAutoReconnect(true).
		SetMaxReconnectInterval(retryInterval).
		SetOrderMatters(true).
		SetDefaultPublishHandler(func(_ paho.Client, m paho.Message) { handler(m.Topic(), m.Payload()) }).
		SetOnConnectHandler(g.onConnect).
		SetConnectionLostHandler(func(paho.Client, error) {
			if g.subscribed.Swap(false) {
				g.mu.Lock()
				g.lostAt = time.Now()
				g.mu.Unlock()
				logger.Warn("[MqttGateway] Connection lost, reconnecting...")
			}
		}).
		SetConnectionNotificationHandler(g.onNotification)
	g.client = paho.NewClient(opts)
	g.client.Connect()
}

func (g *Gateway) onConnect(c paho.Client) {
	g.mu.Lock()
	restored := ""
	if !g.lostAt.IsZero() {
		restored = ", restored after " + time.Duration(math.Round(time.Since(g.lostAt).Seconds())*float64(time.Second)).String()
	}
	g.lostAt, g.attempts, g.lastError = time.Time{}, 0, ""
	g.mu.Unlock()
	logger.Info("[MqttGateway] Connected to %s as %s%s", g.cfg.URL, g.cfg.ClientID, restored)

	topic := g.cfg.RequestTopic
	token := c.Subscribe(topic, 1, nil) // nil — отримує DefaultPublishHandler
	switch {
	case !token.WaitTimeout(subscribeWait):
		logger.Error("[MqttGateway] Failed to subscribe to %s: timeout", topic)
	case token.Error() != nil:
		logger.Error("[MqttGateway] Failed to subscribe to %s: %v", topic, token.Error())
	case token.(*paho.SubscribeToken).Result()[topic] == subackFailure:
		logger.Error("[MqttGateway] Failed to subscribe to %s: refused by the broker", topic)
	default:
		g.subscribed.Store(true)
		logger.Info("[MqttGateway] Subscribed to %s", topic)
	}
}

func (g *Gateway) onNotification(_ paho.Client, n paho.ConnectionNotification) {
	failed, ok := n.(paho.ConnectionNotificationBrokerFailed)
	if !ok {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	// Спроби йдуть кожні 2 с, тож пишемо 1-шу, 2-гу, 4-ту, 8-му...
	g.attempts++
	if bits.OnesCount(g.attempts) == 1 {
		logger.Info("[MqttGateway] Connection attempt %d failed", g.attempts)
	}
	// Та сама помилка повторюється з кожною спробою
	if reason := failed.Reason.Error(); reason != g.lastError {
		logger.Error("[MqttGateway] MQTT error: %s", reason)
		g.lastError = reason
	}
}

// Ready — чи приймає сервер запити клієнтів.
func (g *Gateway) Ready() bool {
	return g.client != nil && g.client.IsConnectionOpen() && g.subscribed.Load()
}

// Publish не чекає підтвердження. Без з'єднання QoS 1 надсилається після його відновлення.
func (g *Gateway) Publish(topic string, payload []byte, qos byte) {
	g.client.Publish(topic, qos, false, payload)
}

// StopReceiving відписується, щоб нові запити отримали інші екземпляри.
func (g *Gateway) StopReceiving() {
	if g.Ready() {
		g.client.Unsubscribe(g.cfg.RequestTopic).WaitTimeout(2 * time.Second)
	}
	g.subscribed.Store(false)
}

// Close дає до пів секунди на надсилання останніх відповідей.
func (g *Gateway) Close() {
	if g.client != nil {
		g.client.Disconnect(500)
	}
}
