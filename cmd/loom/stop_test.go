package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The test binary runs the real main when this is set to a config path.
const runMainEnv = "LOOM_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if cfg := os.Getenv(runMainEnv); cfg != "" {
		os.Args = []string{"loom", "-config", cfg}
		main()
		return
	}
	os.Exit(m.Run())
}

// A stop that arrives while a sensor is sending: every event Loom answered 204
// for has to reach the database. Loom used to write its buffer out and exit
// while requests were still being served, and lost what they added after that.
func TestStopStoresWhatWasAccepted(t *testing.T) {
	flushing := make(chan struct{}, 8)
	release := make(chan struct{})
	db, stored := fakeDatabase(t, func() {
		flushing <- struct{}{}
		<-release
	})
	loom := startLoom(t, t.TempDir(), db)

	// Two events wait in the buffer, as they do for up to ten seconds.
	loom.send(t, `[{"event":{"id":"1"}},{"event":{"id":"2"}}]`)

	// Three more are on their way when the stop comes.
	late := `[{"event":{"id":"3"}},{"event":{"id":"4"}},{"event":{"id":"5"}}]`
	conn := loom.dial(t)
	fmt.Fprintf(conn, "%sContent-Length: %d\r\n\r\n%s", requestHead, len(late), late[:10])
	time.Sleep(300 * time.Millisecond) // the request is being read
	loom.signal(t, syscall.SIGTERM)
	// Either the last flush is under way, too early, or Loom waits for the
	// request.
	select {
	case <-flushing:
	case <-time.After(time.Second):
	}
	fmt.Fprint(conn, late[10:])
	wantAccepted(t, conn)
	close(release)
	loom.wait(t)
	if n := stored.Load(); n != 5 {
		t.Errorf("%d of 5 accepted events were stored", n)
	}
}

// Loom ends before the sensor has its answer, and the sensor sends the batch
// again to the next process. After a clean stop the first copy is stored and
// the second is a repeat. After a crash the first copy, still in the buffer, is
// gone and the second has to be stored.
func TestBatchSentAgainAfterARestart(t *testing.T) {
	for name, end := range map[string]syscall.Signal{"stop": syscall.SIGTERM, "crash": syscall.SIGKILL} {
		t.Run(name, func(t *testing.T) {
			db, stored := fakeDatabase(t, func() {})
			dir := t.TempDir()
			batch := `[{"event":{"id":"1"}},{"event":{"id":"2"}}]`

			first := startLoom(t, dir, db)
			first.send(t, batch)
			first.signal(t, end)
			first.wait(t)

			second := startLoom(t, dir, db)
			second.send(t, batch)
			second.signal(t, syscall.SIGTERM)
			second.wait(t)
			if n := stored.Load(); n != 2 {
				t.Errorf("%d events stored for a batch of 2", n)
			}
		})
	}
}

// fakeDatabase counts the rows of every insert, after hook returns.
func fakeDatabase(t *testing.T, hook func()) (url string, stored *atomic.Int64) {
	t.Helper()
	stored = new(atomic.Int64)
	db := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("1"))
			return
		}
		body, _ := io.ReadAll(r.Body)
		hook()
		stored.Add(int64(strings.Count(string(body), "\n")))
	}))
	t.Cleanup(db.Close)
	return db.URL, stored
}

const requestHead = "POST /ingest HTTP/1.1\r\nHost: loom\r\nContent-Type: application/json\r\n" +
	"Authorization: Bearer 0123456789abcdef0123456789abcdef\r\nConnection: close\r\n"

// loomProcess is the real main in a process of its own.
type loomProcess struct {
	cmd    *exec.Cmd
	addr   string
	exited chan struct{}
}

// startLoom keeps everything Loom writes in dir, so a second start there finds
// what the first one left.
func startLoom(t *testing.T, dir, dbURL string) *loomProcess {
	t.Helper()
	p := &loomProcess{addr: freeAddr(t), exited: make(chan struct{})}
	cfg := filepath.Join(dir, "loom.toml")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf(`
[server]
listen_address = %q
management_listen_address = %q
[observability]
sensor_state_file = %q
[output]
type = "clickhouse"
clickhouse_url = %q
clickhouse_database = "d"
clickhouse_table = "t"
[output.outbox]
enabled = true
dir = %q
max_bytes = 1000000
flush_interval_ms = 600000
`, p.addr, freeAddr(t), filepath.Join(dir, "sensors.json"), dbURL, filepath.Join(dir, "outbox"))), 0o600); err != nil {
		t.Fatal(err)
	}
	p.cmd = exec.Command(os.Args[0])
	p.cmd.Env = append(os.Environ(), runMainEnv+"="+cfg, "LOOM_SENSOR_sensor_a=0123456789abcdef0123456789abcdef")
	var logs strings.Builder
	p.cmd.Stdout, p.cmd.Stderr = &logs, &logs
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = p.cmd.Wait(); close(p.exited) }()
	t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		<-p.exited
		if t.Failed() {
			t.Logf("loom's log:\n%s", logs.String())
		}
	})
	return p
}

func (p *loomProcess) send(t *testing.T, batch string) {
	t.Helper()
	conn := p.dial(t)
	fmt.Fprintf(conn, "%sContent-Length: %d\r\n\r\n%s", requestHead, len(batch), batch)
	wantAccepted(t, conn)
}

func (p *loomProcess) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
}

func (p *loomProcess) wait(t *testing.T) {
	t.Helper()
	select {
	case <-p.exited:
	case <-time.After(20 * time.Second):
		t.Fatal("loom did not stop")
	}
}

func (p *loomProcess) dial(t *testing.T) net.Conn {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		conn, err := net.Dial("tcp", p.addr)
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
			return conn
		}
		if time.Now().After(deadline) {
			t.Fatalf("loom does not listen: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func wantAccepted(t *testing.T, conn net.Conn) {
	t.Helper()
	defer conn.Close()
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status %d, want 204", resp.StatusCode)
	}
}
