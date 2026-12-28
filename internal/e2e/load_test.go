package e2e

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"termigram-server/pb"
)

const (
	loadClients = 100
	loadGroup   = 10
)

type usage struct{ cpu, ramMB float64 } // секунди процесора і пікова пам'ять

func (s *stack) usage(t testing.TB) (u usage) {
	t.Helper()
	for _, c := range s.cmds {
		pid := strconv.Itoa(c.Process.Pid)
		var out []byte
		var err error
		if runtime.GOOS == "windows" {
			out, err = exec.Command("powershell", "-NoProfile", "-Command",
				"$p = Get-Process -Id "+pid+"; [string]::Format([cultureinfo]::InvariantCulture, '{0} {1}', $p.TotalProcessorTime.TotalSeconds, $p.PeakWorkingSet64 / 1MB)").Output()
		} else {
			out, err = exec.Command("sh", "-c", `awk '{printf "%f ", ($14 + $15) / 100}' /proc/`+pid+`/stat; awk '/VmHWM/ {print $2 / 1024}' /proc/`+pid+`/status`).Output()
		}
		must(t, err)
		var cpu, ram float64
		if _, err := fmt.Sscan(string(out), &cpu, &ram); err != nil {
			t.Fatalf("usage: %v", err)
		}
		u.cpu, u.ramMB = u.cpu+cpu, u.ramMB+ram
	}
	return u
}

// tracker чекає, поки повідомлення підтвердить сервер і отримають усі учасники групи.
type tracker struct {
	mu      sync.Mutex
	pending map[string]*sent
	took    []float64
	idle    *sync.Cond
}

type sent struct {
	at   time.Time
	left int
	done func()
}

func (tr *tracker) start(key string, done func()) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.pending[key] = &sent{time.Now(), loadGroup, done}
}

func (tr *tracker) received(key string) {
	tr.mu.Lock()
	m := tr.pending[key]
	if m == nil {
		tr.mu.Unlock()
		return
	}
	if m.left--; m.left > 0 {
		tr.mu.Unlock()
		return
	}
	delete(tr.pending, key)
	tr.took = append(tr.took, float64(time.Since(m.at).Microseconds())/1000)
	if len(tr.pending) == 0 {
		tr.idle.Broadcast()
	}
	tr.mu.Unlock()
	if m.done != nil {
		m.done()
	}
}

// drain чекає доставки всього надісланого і повертає час доставки, мс, за зростанням.
func (tr *tracker) drain(t testing.TB, timeout time.Duration) []float64 {
	t.Helper()
	timer := time.AfterFunc(timeout, func() { t.Errorf("not delivered in %v", timeout); tr.idle.Broadcast() })
	defer timer.Stop()
	deadline := time.Now().Add(timeout)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for len(tr.pending) > 0 && time.Now().Before(deadline) {
		tr.idle.Wait()
	}
	took := tr.took
	tr.took = nil
	slices.Sort(took)
	return took
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[min(len(sorted)-1, int(float64(len(sorted))*p))]
}

// TestLoad вимірює швидкодію: E2E_LOAD=1 go test -run TestLoad -v ./internal/e2e
// Генератор і брокер працюють на тому ж комп'ютері, тож порівнювати варто лише запуски на одній машині.
func TestLoad(t *testing.T) {
	if os.Getenv("E2E_LOAD") == "" {
		t.Skip("set E2E_LOAD=1")
	}
	loadRate := 100 // повідомлень за секунду
	if os.Getenv("E2E_POSTGRES") == "" {
		loadRate = 10 // SQLite чекає запису кожної зміни на диск
	}
	s := startStack(t, "LOG_LEVEL=warn")
	idle := s.usage(t)

	args, _ := json.Marshal(map[string]any{"action": "create", "run": "load", "password": password, "clients": loadClients, "groupSize": loadGroup})
	binary := t.TempDir() + "/benchdata.exe"
	if out, err := exec.Command("go", "build", "-o", binary, "../../cmd/benchdata").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(binary)
	cmd.Dir, cmd.Stderr = s.dir, os.Stderr
	cmd.Env = append(append(os.Environ(), "BENCH_ARGS="+base64.StdEncoding.EncodeToString(args)), s.dbEnv...)
	raw, err := cmd.Output()
	must(t, err)
	var data struct {
		Users  []struct{ Email string }
		Groups []string
	}
	must(t, json.Unmarshal(raw, &data))

	tr := &tracker{pending: map[string]*sent{}}
	tr.idle = sync.NewCond(&tr.mu)
	clients := make([]*client, loadClients)
	started := time.Now()
	var ready sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i := range clients {
		slots <- struct{}{}
		ready.Go(func() {
			defer func() { <-slots }()
			c := s.connect(t).login(data.Users[i].Email)
			c.mu.Lock()
			c.hook = func(m *pb.ServerMessage) {
				if m.RequestId == "" {
					tr.received(c.open(m).GetNewMessage().GetMessage().GetText())
				}
			}
			c.mu.Unlock()
			clients[i] = c
		})
	}
	ready.Wait()
	if t.Failed() {
		return
	}
	logins := time.Since(started)
	send := func(i, n int, done func()) {
		key := fmt.Sprintf("%d/%d", i, n)
		tr.start(key, done)
		clients[i].send(sendText(data.Groups[i/loadGroup], key))
	}

	// 1. Прогрів, потім сталий темп, що не залежить від сервера
	paced := func(seconds, base int) {
		ticker := time.NewTicker(time.Second / time.Duration(loadRate))
		defer ticker.Stop()
		for n := range seconds * loadRate {
			<-ticker.C
			go send(n%loadClients, base+n, nil)
		}
	}
	paced(3, 0)
	time.Sleep(200 * time.Millisecond)
	tr.drain(t, 30*time.Second)
	before := s.usage(t)
	paced(10, 100_000)
	time.Sleep(200 * time.Millisecond)
	steady := tr.drain(t, 30*time.Second)
	after := s.usage(t)

	// 2. Найбільша пропускна здатність: кожен клієнт одразу після доставки надсилає наступне
	const seconds = 8
	stop := time.Now().Add(seconds * time.Second)
	var loop func(i, n int)
	loop = func(i, n int) {
		send(i, n, func() {
			if time.Now().Before(stop) {
				go loop(i, n+1)
			}
		})
	}
	started = time.Now()
	for i := range clients {
		go loop(i, 1_000_000)
	}
	time.Sleep(seconds * time.Second)
	full := tr.drain(t, 60*time.Second)
	elapsed := time.Since(started).Seconds()
	end := s.usage(t)

	check(t, "all messages delivered", len(steady), 10*loadRate)
	fmt.Println(strings.Join([]string{
		fmt.Sprintf("RESULT start: %.0f MB, %d logins %.1f s", idle.ramMB, loadClients, logins.Seconds()),
		fmt.Sprintf("RESULT %d msg/s: p50 %.1f ms, p95 %.1f ms, p99 %.1f ms, server CPU %.2f ms per message", loadRate,
			percentile(steady, .5), percentile(steady, .95), percentile(steady, .99), (after.cpu-before.cpu)*1000/float64(len(steady))),
		fmt.Sprintf("RESULT maximum: %.0f msg/s, p50 %.1f ms, p99 %.1f ms, server CPU %.2f ms per message, peak RAM %.0f MB",
			float64(len(full))/elapsed, percentile(full, .5), percentile(full, .99), (end.cpu-after.cpu)*1000/float64(len(full)), end.ramMB),
	}, "\n"))
}
