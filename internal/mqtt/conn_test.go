package mqtt

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

func TestBatchConn(t *testing.T) {
	server, client := net.Pipe()
	c := newBatchConn(client)
	var want bytes.Buffer
	for i := range 1000 {
		packet := fmt.Sprintf("packet %d;", i)
		want.WriteString(packet)
		if _, err := c.Write([]byte(packet)); err != nil {
			t.Fatal(err)
		}
	}
	got := make(chan []byte)
	go func() { b, _ := io.ReadAll(server); got <- b }()
	c.Close() // надсилає залишок
	if !bytes.Equal(<-got, want.Bytes()) {
		t.Fatal("data lost or reordered")
	}
	if _, err := c.Write([]byte("x")); err == nil {
		t.Fatal("write after close")
	}
}

func TestBatchConnError(t *testing.T) {
	server, client := net.Pipe()
	c := newBatchConn(client)
	server.Close()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if _, err := c.Write([]byte("x")); err != nil {
			return
		}
	}
	t.Fatal("the write error was not reported")
}
