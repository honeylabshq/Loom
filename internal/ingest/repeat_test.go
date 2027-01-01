package ingest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/honeylabshq/Loom/internal/auth"
	"github.com/prometheus/client_golang/prometheus"
)

const batchOfTwo = `[{"event":{"id":"a"}},{"event":{"id":"b"}}]`

func postAs(ctx context.Context, h http.Handler, token, body string) int {
	req := httptest.NewRequest(http.MethodPost, "/ingest", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// repeatHandler counts the events it stores, per sensor, and calls hook (when
// set) before it stores a batch.
func repeatHandler(t *testing.T, hook func(call int64) error) (*Handler, func(sensor string) int) {
	t.Helper()
	h := makeTestHandler(t)
	h.Validator = auth.NewValidator(map[string]string{"token-a": "sensor-a", "token-b": "sensor-b"})
	var calls atomic.Int64
	var mu sync.Mutex
	stored := map[string]int{}
	h.ProcessBatch = func(sensor string, events []map[string]interface{}) error {
		if hook != nil {
			if err := hook(calls.Add(1)); err != nil {
				return err
			}
		}
		mu.Lock()
		defer mu.Unlock()
		stored[sensor] += len(events)
		return nil
	}
	return h, func(sensor string) int {
		mu.Lock()
		defer mu.Unlock()
		return stored[sensor]
	}
}

// The database is slow, the sensor stops waiting and sends the batch again
// while the first copy is still being stored.
func TestHandler_BatchSentAgainWhileTheFirstIsStored(t *testing.T) {
	started, release := make(chan struct{}, 8), make(chan struct{})
	h, stored := repeatHandler(t, func(int64) error {
		started <- struct{}{}
		<-release
		return nil
	})
	reg := prometheus.NewRegistry()
	h.Metrics = NewMetrics(reg)

	hungUp, hangUp := context.WithCancel(context.Background())
	first := make(chan int, 1)
	go func() { first <- postAs(hungUp, h, "token-a", batchOfTwo) }()
	<-started
	hangUp()

	second := make(chan int, 1)
	go func() { second <- postAs(context.Background(), h, "token-a", batchOfTwo) }()
	select {
	case <-started:
		t.Error("the second copy is being stored beside the first")
	case code := <-second:
		t.Errorf("the second copy was answered %d before the first was stored", code)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-first
	if code := <-second; code != http.StatusNoContent {
		t.Errorf("second copy: status %d, want 204", code)
	}
	if code := postAs(context.Background(), h, "token-a", batchOfTwo); code != http.StatusNoContent {
		t.Errorf("third copy: status %d, want 204", code)
	}
	if n := stored("sensor-a"); n != 2 {
		t.Errorf("%d events stored for a batch of 2 sent three times", n)
	}
	for name, want := range map[string]float64{
		"loom_ingest_requests_total":         3,
		"loom_ingest_events_total":           2,
		"loom_ingest_repeated_batches_total": 2,
	} {
		if got := counterTotal(t, reg, name); got != want {
			t.Errorf("%s is %v, want %v", name, got, want)
		}
	}
}

func counterTotal(t *testing.T, reg *prometheus.Registry, name string) (total float64) {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == name {
			for _, m := range f.GetMetric() {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}

// The same batch twice, on a clock of the test's own. Every insert takes three
// seconds.
func TestHandler_SameBatchTwice(t *testing.T) {
	for name, apart := range map[string]time.Duration{
		"at the same time":                    0,
		"with the first insert still running": 2 * time.Second,
		"20 seconds apart":                    20 * time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, stored := repeatHandler(t, func(int64) error {
					time.Sleep(3 * time.Second)
					return nil
				})
				codes := make(chan int, 2)
				send := func() { codes <- postAs(context.Background(), h, "token-a", batchOfTwo) }
				go send()
				time.Sleep(apart)
				go send()
				for range 2 {
					if code := <-codes; code != http.StatusNoContent {
						t.Errorf("status %d, want 204", code)
					}
				}
				if n := stored("sensor-a"); n != 2 {
					t.Errorf("%d events stored for a batch of 2 sent twice", n)
				}
			})
		})
	}
}

func TestHandler_OnlyTheSameBatchOfTheSameSensorIsARepeat(t *testing.T) {
	h, stored := repeatHandler(t, nil)
	ctx := context.Background()
	postAs(ctx, h, "token-a", batchOfTwo)
	postAs(ctx, h, "token-b", batchOfTwo)
	postAs(ctx, h, "token-a", `[{"event":{"id":"a"}},{"event":{"id":"c"}}]`)
	if a, b := stored("sensor-a"), stored("sensor-b"); a != 4 || b != 2 {
		t.Errorf("stored %d and %d events, want 4 and 2", a, b)
	}
}

func TestHandler_BatchThatFailedIsTakenWhenSentAgain(t *testing.T) {
	for name, fail := range map[string]func() error{
		"error": func() error { return errors.New("no room") },
		"panic": func() error { panic("boom") },
	} {
		t.Run(name, func(t *testing.T) {
			h, stored := repeatHandler(t, func(call int64) error {
				if call == 1 {
					return fail()
				}
				return nil
			})
			srv := middleware.Recoverer(h)
			if code := postAs(context.Background(), srv, "token-a", batchOfTwo); code != http.StatusInternalServerError {
				t.Fatalf("first copy: status %d, want 500", code)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if code := postAs(ctx, srv, "token-a", batchOfTwo); code != http.StatusNoContent {
				t.Fatalf("second copy: status %d, want 204", code)
			}
			if n := stored("sensor-a"); n != 2 {
				t.Errorf("%d events stored, want 2", n)
			}
		})
	}
}

func TestTakenBatches_ForgetsTheOldest(t *testing.T) {
	tb := &takenBatches{max: 2}
	ctx := context.Background()
	take := func(body string) bool {
		k := keyOf("s", []byte(body))
		b, err := tb.claim(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		if b != nil {
			tb.finish(k, b, true)
		}
		return b != nil
	}
	for i, step := range []struct {
		body  string
		first bool
	}{{"1", true}, {"2", true}, {"1", false}, {"3", true}, {"2", false}, {"1", true}, {"3", false}, {"2", true}} {
		if got := take(step.body); got != step.first {
			t.Errorf("step %d, batch %s: first = %v, want %v", i, step.body, got, step.first)
		}
	}
	if len(tb.byKey) != 2 || len(tb.order) != 2 {
		t.Errorf("remembers %d batches in %d slots, want 2 in 2", len(tb.byKey), len(tb.order))
	}
}

// A first copy pushed out of memory while it is in progress still lets the
// copies that wait for it go on.
func TestTakenBatches_WaitersOutliveTheirEntry(t *testing.T) {
	tb := &takenBatches{max: 1}
	k1, k2 := keyOf("s", []byte("1")), keyOf("s", []byte("2"))
	b1, _ := tb.claim(context.Background(), k1)
	got := make(chan *takenBatch, 1)
	go func() {
		b, _ := tb.claim(context.Background(), k1)
		got <- b
	}()
	time.Sleep(50 * time.Millisecond)
	b2, _ := tb.claim(context.Background(), k2)
	tb.finish(k1, b1, true)
	select {
	case b := <-got:
		if b != nil {
			t.Error("the waiting copy was told to store the batch again")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting copy never went on")
	}
	tb.finish(k2, b2, true)
}

// What a stop writes down, the next start knows, in the same order of age.
func TestTakenBatches_SavedAndLoaded(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "taken-batches")
	key := func(body string) batchKey { return keyOf("s", []byte(body)) }

	before := &takenBatches{max: 3}
	for _, body := range []string{"1", "2", "3", "4"} { // 4 takes the place of 1
		b, _ := before.claim(ctx, key(body))
		before.finish(key(body), b, true)
	}
	if _, err := before.claim(ctx, key("5")); err != nil { // in progress, in the place of 2
		t.Fatal(err)
	}
	if err := before.save(path); err != nil {
		t.Fatal(err)
	}

	after := &takenBatches{max: 3}
	if n, err := after.load(path); err != nil || n != 2 {
		t.Fatalf("loaded %d batches, error %v, want 2 and none", n, err)
	}
	for _, body := range []string{"3", "4"} {
		if b, _ := after.claim(ctx, key(body)); b != nil {
			t.Errorf("batch %s is new after the restart", body)
		}
	}
	for _, body := range []string{"5", "6"} { // 6 takes the place of the oldest, 3
		b, _ := after.claim(ctx, key(body))
		if b == nil {
			t.Fatalf("batch %s counts as taken, and it never was", body)
		}
		after.finish(key(body), b, true)
	}
	if b, _ := after.claim(ctx, key("4")); b != nil {
		t.Error("batch 4 was forgotten before batch 3")
	}
}

func TestTakenBatches_LoadWithoutAUsableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "taken-batches")
	var tb takenBatches
	if n, err := tb.load(path); n != 0 || err != nil {
		t.Errorf("no file: %d batches, error %v, want 0 and none", n, err)
	}
	if err := os.WriteFile(path, []byte("half a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := tb.load(path); n != 0 || err == nil {
		t.Errorf("a damaged file: %d batches, error %v, want 0 and an error", n, err)
	}
	if b, err := tb.claim(context.Background(), batchKey{}); b == nil || err != nil {
		t.Errorf("a batch is refused after a damaged file: %v, %v", b, err)
	}
}
