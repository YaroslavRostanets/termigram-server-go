package mqtt

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
)

const (
	dialTimeout  = 15 * time.Second
	writeTimeout = 10 * time.Second
	maxBuffered  = 1 << 20
)

func dial(uri *url.URL, opts paho.ClientOptions) (net.Conn, error) {
	conn, err := open(uri, opts)
	if err != nil {
		return nil, err
	}
	return newBatchConn(conn), nil
}

func open(uri *url.URL, opts paho.ClientOptions) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: dialTimeout}
	switch uri.Scheme {
	case "mqtt", "tcp":
		return dialer.Dial("tcp", uri.Host)
	case "mqtts", "ssl":
		return tls.DialWithDialer(dialer, "tcp", uri.Host, opts.TLSConfig)
	case "ws":
		return paho.NewWebsocket(uri.String(), nil, dialTimeout, nil, nil)
	case "wss":
		return paho.NewWebsocket(uri.String(), opts.TLSConfig, dialTimeout, nil, nil)
	}
	return nil, fmt.Errorf("unknown scheme %q", uri.Scheme)
}

// batchConn об'єднує пакети, що накопичились за час попереднього запису, в один системний виклик.
// Одне повідомлення в групі — це пакет кожному учаснику, а paho пише їх по одному. Поодинокий
// пакет іде одразу, без затримки.
type batchConn struct {
	net.Conn
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	err    error // перша помилка запису або net.ErrClosed
	closed chan struct{}
}

func newBatchConn(conn net.Conn) *batchConn {
	c := &batchConn{Conn: conn, closed: make(chan struct{})}
	c.cond = sync.NewCond(&c.mu)
	go c.flush()
	return c
}

func (c *batchConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.buf) >= maxBuffered && c.err == nil {
		c.cond.Wait()
	}
	if c.err != nil {
		return 0, c.err
	}
	c.buf = append(c.buf, p...)
	c.cond.Broadcast()
	return len(p), nil
}

func (c *batchConn) flush() {
	defer close(c.closed)
	var out []byte
	for {
		c.mu.Lock()
		for len(c.buf) == 0 && c.err == nil {
			c.cond.Wait()
		}
		if len(c.buf) == 0 { // після Close спершу надсилаємо залишок
			c.mu.Unlock()
			return
		}
		out, c.buf = c.buf, out[:0]
		c.cond.Broadcast()
		c.mu.Unlock()

		c.Conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		if _, err := c.Conn.Write(out); err != nil {
			c.mu.Lock()
			c.err, c.buf = err, nil
			c.cond.Broadcast()
			c.mu.Unlock()
			c.Conn.Close() // читання теж завершиться, і paho під'єднається знову
			return
		}
	}
}

// Дедлайн запису ставить flush
func (c *batchConn) SetWriteDeadline(time.Time) error { return nil }

func (c *batchConn) Close() error {
	c.mu.Lock()
	if c.err == nil {
		c.err = net.ErrClosed
	}
	c.cond.Broadcast()
	c.mu.Unlock()
	select {
	case <-c.closed:
	case <-time.After(time.Second):
	}
	return c.Conn.Close()
}
