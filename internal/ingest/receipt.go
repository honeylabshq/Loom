package ingest

import (
	"time"
)

// SkewTolerance is how far an event's own @timestamp may sit from the time
// Loom received it before the event counts as dated wrongly. A sensor stamps
// @timestamp when the connection happens and ships within seconds, so five
// minutes leaves room for batching and retries while catching a clock that is
// off: a sensor wrote 135 records eight hours ahead on 2026-12-05.
const SkewTolerance = 5 * time.Minute

// ingestedLayout is event.ingested's format: UTC with milliseconds, the
// precision ClickHouse keeps (DateTime64(3)).
const ingestedLayout = "2006-01-02T15:04:05.000Z"

// receiptSkew counts the events of one batch dated more than SkewTolerance
// from the receive time.
type receiptSkew struct {
	Ahead  int           // dated after Loom received them: the sensor clock is ahead
	Behind int           // dated before: a slow clock or a delivered backlog
	Worst  time.Duration // the largest offset ahead (positive) or, with none ahead, behind (negative)
}

// stampReceipt writes what Loom itself knows into every event, overwriting
// anything a sensor sent under the same names, so neither value can be
// forged by a sensor:
//
//   - event.ingested: the time Loom received the batch (ECS: when the event
//     arrived in the central data store). It is taken before ClickHouse or
//     the outbox are involved, so a database outage does not move it.
//   - loom.sensor_id: the sensor the bearer token belongs to.
//   - observer.hostname, where a sensor sends one: the same name. The rest of
//     observer.* is whatever the sensor says about itself.
//
// An event without @timestamp gets the receive time there too. The fields
// travel inside the event JSON, so the ClickHouse insert (one `event`
// column) does not change: a schema that does not map them yet keeps them in
// raw_json only.
func stampReceipt(events []map[string]interface{}, sensorID string, received time.Time) receiptSkew {
	received = received.UTC()
	stamp := received.Format(ingestedLayout)
	var s receiptSkew
	var worstAhead, worstBehind time.Duration
	for _, event := range events {
		if event == nil {
			continue
		}
		switch ev := event["event"].(type) {
		case map[string]interface{}:
			ev["ingested"] = stamp
		case nil:
			event["event"] = map[string]interface{}{"ingested": stamp}
		default:
			// "event" is present but not an object. Replacing it would drop
			// what the sensor sent, so this one event goes without
			// event.ingested; loom.sensor_id below still marks it.
		}
		event["loom"] = map[string]interface{}{"sensor_id": sensorID}
		if o, ok := event["observer"].(map[string]interface{}); ok && o["hostname"] != nil {
			o["hostname"] = sensorID
		}

		raw, present := event["@timestamp"]
		if !present {
			event["@timestamp"] = received.Format(time.RFC3339Nano)
			continue
		}
		str, _ := raw.(string)
		ts, err := time.Parse(time.RFC3339Nano, str)
		if err != nil {
			continue
		}
		d := ts.Sub(received)
		switch {
		case d > SkewTolerance:
			s.Ahead++
			if d > worstAhead {
				worstAhead = d
			}
		case d < -SkewTolerance:
			s.Behind++
			if d < worstBehind {
				worstBehind = d
			}
		}
	}
	if worstAhead > 0 {
		s.Worst = worstAhead
	} else {
		s.Worst = worstBehind
	}
	return s
}
