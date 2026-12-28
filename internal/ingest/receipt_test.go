package ingest

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

var receivedAt = time.Date(2026, 12, 5, 10, 0, 0, 123456789, time.UTC)

func postBatch(t *testing.T, h *Handler, batch []interface{}) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/ingest", bytes.NewReader(mustJSON(batch)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (%s)", rec.Code, rec.Body.String())
	}
}

func TestHandler_StampsReceiptOnEveryEvent(t *testing.T) {
	var processed []map[string]interface{}
	h := makeTestHandler(t)
	h.Now = func() time.Time { return receivedAt }
	h.ProcessBatch = func(_ string, events []map[string]interface{}) error {
		processed = events
		return nil
	}
	forged := spipStyleEvent("8.8.8.8", "sensor-b")
	forged["event"].(map[string]interface{})["ingested"] = "1999-01-01T00:00:00Z"
	forged["loom"] = map[string]interface{}{"sensor_id": "sensor-b", "extra": "x"}
	postBatch(t, h, []interface{}{spipStyleEvent("167.94.146.54", "sensor-a"), forged})

	if len(processed) != 2 {
		t.Fatalf("got %d events, want 2", len(processed))
	}
	for i, ev := range processed {
		e := ev["event"].(map[string]interface{})
		if e["ingested"] != "2026-12-05T10:00:00.123Z" {
			t.Errorf("event %d: event.ingested = %v, want the receive time in UTC with milliseconds", i, e["ingested"])
		}
		if e["ingested_by"] != "spip" {
			t.Errorf("event %d: event.ingested_by = %v, the sensor's own fields must stay", i, e["ingested_by"])
		}
		loom := ev["loom"].(map[string]interface{})
		if loom["sensor_id"] != "sensor-a" || len(loom) != 1 {
			t.Errorf("event %d: loom = %v, want only the token's sensor", i, loom)
		}
	}
	// The sensor's self-description is kept as sent; only loom.* says who authenticated.
	if processed[1]["observer"].(map[string]interface{})["hostname"] != "sensor-b" {
		t.Error("observer.hostname was changed")
	}
}

func TestStampReceipt_EventWithoutEventObjectOrTimestamp(t *testing.T) {
	ev := map[string]interface{}{"source": map[string]interface{}{"ip": "8.8.8.8"}}
	odd := map[string]interface{}{"event": "not an object", "@timestamp": "2026-12-05T10:00:00Z"}
	s := stampReceipt([]map[string]interface{}{ev, odd, nil}, "sensor-a", receivedAt)
	if got := ev["event"].(map[string]interface{})["ingested"]; got != "2026-12-05T10:00:00.123Z" {
		t.Errorf("event.ingested = %v", got)
	}
	if ev["@timestamp"] != receivedAt.Format(time.RFC3339Nano) {
		t.Errorf("@timestamp = %v, want the receive time for an event that has none", ev["@timestamp"])
	}
	if odd["event"] != "not an object" {
		t.Errorf("a non-object event field was replaced: %v", odd["event"])
	}
	if odd["loom"].(map[string]interface{})["sensor_id"] != "sensor-a" {
		t.Error("loom.sensor_id missing on the event with a non-object event field")
	}
	if s.Ahead != 0 || s.Behind != 0 {
		t.Errorf("skew = %+v, want none", s)
	}
}

func TestStampReceipt_CountsEventsMoreThanFiveMinutesOff(t *testing.T) {
	at := func(d time.Duration) map[string]interface{} {
		return map[string]interface{}{"@timestamp": receivedAt.Add(d).Format(time.RFC3339Nano)}
	}
	events := []map[string]interface{}{
		at(8 * time.Hour),            // the case of 2026-12-05
		at(6 * time.Minute),          // ahead
		at(4 * time.Minute),          // inside the tolerance
		at(-4 * time.Minute),         // inside
		at(-2 * time.Hour),           // behind: slow clock or a backlog
		{"@timestamp": "not a date"}, // unparsable: not counted
	}
	s := stampReceipt(events, "sensor-a", receivedAt)
	if s.Ahead != 2 || s.Behind != 1 {
		t.Errorf("ahead=%d behind=%d, want 2 and 1", s.Ahead, s.Behind)
	}
	if s.Worst != 8*time.Hour {
		t.Errorf("worst = %v, want 8h", s.Worst)
	}
	if s := stampReceipt(events[3:5], "sensor-a", receivedAt); s.Worst != -2*time.Hour {
		t.Errorf("worst with nothing ahead = %v, want -2h", s.Worst)
	}
}

func TestHandler_LogsAClockAheadOncePerMinutePerSensor(t *testing.T) {
	var buf bytes.Buffer
	h := makeTestHandler(t)
	h.Log = zerolog.New(&buf)
	now := receivedAt
	h.Now = func() time.Time { return now }
	ahead := map[string]interface{}{"@timestamp": receivedAt.Add(8 * time.Hour).Format(time.RFC3339)}

	postBatch(t, h, []interface{}{ahead})
	now = now.Add(30 * time.Second)
	postBatch(t, h, []interface{}{map[string]interface{}{"@timestamp": now.Add(8 * time.Hour).Format(time.RFC3339)}})
	if n := strings.Count(buf.String(), "the sensor clock is ahead"); n != 1 {
		t.Errorf("%d warnings within a minute, want 1:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), `"dated_ahead":1`) {
		t.Errorf("the batch line does not count the event dated ahead:\n%s", buf.String())
	}
	now = now.Add(time.Minute)
	postBatch(t, h, []interface{}{map[string]interface{}{"@timestamp": now.Add(8 * time.Hour).Format(time.RFC3339)}})
	if n := strings.Count(buf.String(), "the sensor clock is ahead"); n != 2 {
		t.Errorf("%d warnings after a minute, want 2", n)
	}
	if !strings.Contains(buf.String(), `"worst":"8h0m0s"`) {
		t.Errorf("the warning does not say how far ahead:\n%s", buf.String())
	}
}

func TestHandler_OnTimeBatchLogsNoSkew(t *testing.T) {
	var buf bytes.Buffer
	h := makeTestHandler(t)
	h.Log = zerolog.New(&buf)
	h.Now = func() time.Time { return receivedAt }
	postBatch(t, h, []interface{}{map[string]interface{}{"@timestamp": receivedAt.Add(-time.Second).Format(time.RFC3339Nano)}})
	if strings.Contains(buf.String(), "dated_") || strings.Contains(buf.String(), "clock is ahead") {
		t.Errorf("an on-time batch logged skew:\n%s", buf.String())
	}
}
