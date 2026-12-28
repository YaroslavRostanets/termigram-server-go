package queue

import (
	"testing"
	"time"
)

func TestKeyed(t *testing.T) {
	q := New()
	block, other := make(chan struct{}), make(chan struct{})
	var order []int
	q.Do("a", func() { <-block })
	q.Do("a", func() { panic("one request must not stop the others") })
	for i := range 100 {
		q.Do("a", func() { order = append(order, i) })
	}
	q.Do("b", func() { close(other) })
	select {
	case <-other: // інший ключ не чекає
	case <-time.After(5 * time.Second):
		t.Fatal("keys block each other")
	}
	if q.Wait(10 * time.Millisecond) {
		t.Fatal("did not wait")
	}
	close(block)
	if !q.Wait(5*time.Second) || len(order) != 100 || len(q.pending) != 0 {
		t.Fatal("not finished")
	}
	for i, n := range order {
		if i != n {
			t.Fatal("wrong order")
		}
	}
}
