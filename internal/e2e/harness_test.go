// Package e2e запускає сервер окремим процесом разом із MQTT-брокером у пам'яті і перевіряє його
// через справжній протокол.
//
//	E2E_POSTGRES=user:password@host:port  два екземпляри з PostgreSQL і Redis замість SQLite
//	E2E_SERVER="node C:/path/dist/main"   інший сервер, напр. на NestJS (для порівняння поведінки)
package e2e

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	broker "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"google.golang.org/protobuf/proto"

	"termigram-server/pb"
)

const (
	prefix = "e2e/test"
	wait   = 10 * time.Second
)

type output struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

type stack struct {
	brokerURL string
	out       *output
	cmds      []*exec.Cmd
	dbEnv     []string // змінні DB_* і робоча тека сервера
	dir       string
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func freePort(t testing.TB) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func startStack(t testing.TB, extraEnv ...string) *stack {
	t.Helper()
	s := &stack{out: &output{}, dir: t.TempDir()}
	port := freePort(t)
	s.brokerURL = "tcp://127.0.0.1:" + port
	caps := broker.NewDefaultServerCapabilities()
	b := broker.New(&broker.Options{Capabilities: caps, Logger: slog.New(slog.DiscardHandler)})
	must(t, b.AddHook(new(auth.AllowHook), nil))
	must(t, b.AddListener(listeners.NewTCP(listeners.Config{ID: "t", Address: "127.0.0.1:" + port})))
	go b.Serve()
	t.Cleanup(func() { b.Close() })

	command := strings.Fields(os.Getenv("E2E_SERVER"))
	if len(command) == 0 {
		binary := filepath.Join(t.TempDir(), "server")
		if runtime.GOOS == "windows" {
			binary += ".exe"
		}
		if out, err := exec.Command("go", "build", "-o", binary, "../../cmd/server").CombinedOutput(); err != nil {
			t.Fatalf("build: %v\n%s", err, out)
		}
		command = []string{binary}
	}

	instances := 1
	env := append(os.Environ(), "NODE_ENV=development", "LOG_LEVEL=info", "MQTT_URL=mqtt://127.0.0.1:"+port,
		"MQTT_TOPIC_PREFIX="+prefix, "DB_TYPE=sqlite", "REDIS_URL=", "MQTT_SHARED_GROUP=", "SMTP_HOST=", "WEBRTC_ICE_SERVERS=")
	if pg := os.Getenv("E2E_POSTGRES"); pg != "" {
		instances = 2
		cfg, err := pgx.ParseConfig("postgres://" + pg + "/postgres?sslmode=disable")
		must(t, err)
		name := "e2e_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		admin := func(sql string) {
			conn, err := pgx.ConnectConfig(context.Background(), cfg)
			must(t, err)
			defer conn.Close(context.Background())
			_, err = conn.Exec(context.Background(), sql)
			must(t, err)
		}
		admin("CREATE DATABASE " + name)
		t.Cleanup(func() { admin("DROP DATABASE " + name + " WITH (FORCE)") })
		redis := miniredis.RunT(t)
		s.dbEnv = []string{"DB_TYPE=postgres", "DB_HOST=" + cfg.Host, fmt.Sprint("DB_PORT=", cfg.Port), "DB_USERNAME=" + cfg.User,
			"DB_PASSWORD=" + cfg.Password, "DB_DATABASE=" + name}
		env = append(env, s.dbEnv...)
		env = append(env, "REDIS_URL=redis://"+redis.Addr(), "MQTT_SHARED_GROUP=workers")
	}
	env = append(env, extraEnv...)

	for range instances {
		httpPort := freePort(t)
		cmd := exec.Command(command[0], command[1:]...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = s.dir, s.out, s.out
		cmd.Env = append(env, "PORT="+httpPort)
		must(t, cmd.Start())
		s.cmds = append(s.cmds, cmd)
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		// Наступний екземпляр — після готовності попереднього, який створює схему БД
		s.waitHealthy(t, httpPort)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("server output:\n%s", s.out)
		}
	})
	return s
}

func (s *stack) waitHealthy(t testing.TB, port string) {
	t.Helper()
	for deadline := time.Now().Add(40 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		res, err := http.Get("http://127.0.0.1:" + port + "/health")
		if err != nil {
			continue
		}
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			return
		}
	}
	t.Fatalf("the server did not become healthy:\n%s", s.out)
}

// client повторює протокол справжнього клієнта.
type client struct {
	t      testing.TB
	s      *stack
	conn   paho.Client
	sid    string
	aead   cipher.AEAD
	userID string

	mu      sync.Mutex
	changed *sync.Cond
	inbox   []*pb.ServerMessage
	hook    func(*pb.ServerMessage) // якщо задано, отримує все замість inbox
}

func (s *stack) connect(t testing.TB) *client {
	t.Helper()
	c := &client{t: t, s: s}
	c.changed = sync.NewCond(&c.mu)
	clientID := strings.ReplaceAll(uuid.NewString(), "-", "")
	c.conn = paho.NewClient(paho.NewClientOptions().AddBroker(s.brokerURL).SetClientID(clientID).SetLogger(slog.New(slog.DiscardHandler)).
		SetDefaultPublishHandler(func(_ paho.Client, m paho.Message) { c.receive(m.Payload()) }))
	c.wait(c.conn.Connect())
	t.Cleanup(func() { c.conn.Disconnect(0) })

	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	must(t, err)
	public := private.PublicKey().Bytes()
	id := uuid.NewString()
	topic := prefix + "/handshake/" + clientID
	c.wait(c.conn.Subscribe(topic+"/res", 1, nil))
	c.publish(topic+"/req", &pb.ClientMessage{RequestId: id, Payload: &pb.ClientMessage_HandshakeReq{HandshakeReq: &pb.HandshakeRequest{PublicKey: public}}})
	hs := c.next(id).GetHandshakeRes()
	if hs == nil || !hs.Success {
		t.Fatal("handshake rejected")
	}
	key := regexp.MustCompile(`Server key for clients: ([\w-]{43})`).FindStringSubmatch(s.out.String())
	if key == nil {
		t.Fatal("the server did not print its key")
	}
	serverKey, _ := base64.RawURLEncoding.DecodeString(key[1])
	signed := bytes.Join([][]byte{[]byte("termigram-handshake-v1\x00"), public, hs.PublicKey, []byte(hs.SessionId)}, nil)
	if !ed25519.Verify(serverKey, signed, hs.Signature) {
		t.Fatal("wrong handshake signature")
	}
	remote, err := ecdh.X25519().NewPublicKey(hs.PublicKey)
	must(t, err)
	secret, err := private.ECDH(remote)
	must(t, err)
	sum := sha256.Sum256(secret)
	block, _ := aes.NewCipher(sum[:])
	c.aead, _ = cipher.NewGCM(block)
	if c.sid = hs.SessionId; c.sid != clientID {
		t.Fatal("the session ID is not the client ID")
	}
	c.wait(c.conn.Subscribe(prefix+"/session/"+c.sid+"/res", 1, nil))
	return c
}

func (c *client) wait(token paho.Token) {
	c.t.Helper()
	if !token.WaitTimeout(wait) {
		c.t.Fatal("the broker did not answer")
	}
	must(c.t, token.Error())
}

func (c *client) publish(topic string, m *pb.ClientMessage) {
	raw, err := proto.Marshal(m)
	must(c.t, err)
	c.wait(c.conn.Publish(topic, 1, false, raw))
}

func (c *client) receive(raw []byte) {
	m := &pb.ServerMessage{}
	if proto.Unmarshal(raw, m) != nil {
		return
	}
	c.mu.Lock()
	if hook := c.hook; hook != nil {
		c.mu.Unlock()
		hook(m)
		return
	}
	c.inbox = append(c.inbox, m)
	c.mu.Unlock()
	c.changed.Broadcast()
}

// take забирає перше повідомлення з таким request_id; nil — його не було до кінця timeout.
func (c *client) take(id string, timeout time.Duration) *pb.ServerMessage {
	timer := time.AfterFunc(timeout, c.changed.Broadcast)
	defer timer.Stop()
	deadline := time.Now().Add(timeout)
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		for i, m := range c.inbox {
			if m.RequestId == id {
				c.inbox = append(c.inbox[:i:i], c.inbox[i+1:]...)
				return m
			}
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		c.changed.Wait()
	}
}

func (c *client) next(id string) *pb.ServerMessage {
	c.t.Helper()
	m := c.take(id, wait)
	if m == nil {
		c.t.Fatalf("no message %q in time", id)
	}
	return m
}

func (c *client) open(m *pb.ServerMessage) *pb.ServerPayload {
	data := m.GetEncryptedPayload()
	if data == nil {
		c.t.Errorf("not an encrypted message: %v", m)
		return &pb.ServerPayload{}
	}
	raw, err := c.aead.Open(nil, data.Nonce, data.Ciphertext, nil)
	if err != nil {
		c.t.Errorf("decrypt: %v", err)
	}
	p := &pb.ServerPayload{}
	if err := proto.Unmarshal(raw, p); err != nil {
		c.t.Errorf("decode: %v", err)
	}
	return p
}

func (c *client) send(p *pb.SessionPayload) string {
	c.t.Helper()
	raw, err := proto.Marshal(p)
	must(c.t, err)
	nonce := make([]byte, 12)
	rand.Read(nonce)
	id := uuid.NewString()
	c.publish(prefix+"/session/"+c.sid+"/req", &pb.ClientMessage{RequestId: id, Payload: &pb.ClientMessage_EncryptedPayload{
		EncryptedPayload: &pb.EncryptedData{Nonce: nonce, Ciphertext: c.aead.Seal(nil, nonce, raw, nil)}}})
	return id
}

func (c *client) do(p *pb.SessionPayload) *pb.ServerPayload {
	c.t.Helper()
	m := c.next(c.send(p))
	if e := m.GetErrorRes(); e != nil {
		c.t.Fatalf("server error %d %s", e.Code, e.Message)
	}
	return c.open(m)
}

func (c *client) doError(p *pb.SessionPayload, code int32) {
	c.t.Helper()
	if e := c.next(c.send(p)).GetErrorRes(); e == nil || e.Code != code {
		c.t.Fatalf("want error %d, got %v", code, e)
	}
}

func (c *client) push(id string) *pb.ServerPayload {
	c.t.Helper()
	return c.open(c.next(id))
}

func (c *client) quiet(id string) {
	c.t.Helper()
	if m := c.take(id, 300*time.Millisecond); m != nil {
		c.t.Fatalf("unexpected %q: %v", id, c.open(m))
	}
}

func login(email, password string) *pb.SessionPayload {
	return &pb.SessionPayload{Payload: &pb.SessionPayload_LoginReq{LoginReq: &pb.LoginRequest{Email: email, Password: password}}}
}

func (c *client) login(email string) *client {
	c.t.Helper()
	res := c.do(login(email, password)).GetLoginRes()
	if !res.GetSuccess() || res.SessionId != c.sid {
		c.t.Fatalf("login failed: %v", res)
	}
	c.userID = res.UserId
	return c
}
