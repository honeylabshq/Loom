package ingest

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/honeylabshq/Loom/internal/auth"
	"github.com/honeylabshq/Loom/internal/ratelimit"
	"github.com/rs/zerolog"
)

// Handler handles POST ingest requests (JSON array of ECS events).
type Handler struct {
	Validator     *auth.Validator
	RateLimiter   *ratelimit.PerSensorLimiter
	EventLimiter  *ratelimit.EventLimiter
	MaxBodyBytes  int64
	MaxEvents     int
	MaxEventBytes int64
	ProcessBatch  func(sensorID string, events []map[string]interface{}) error
	Log           zerolog.Logger
	Metrics       *Metrics
	// Versions records the X-Sensor-Version each authenticated sensor sends;
	// nil records nothing.
	Versions *SensorVersions
	// Now is the clock the receive time comes from; nil means time.Now.
	Now func() time.Time

	skewMu     sync.Mutex
	skewLogged map[string]time.Time

	taken takenBatches
}

// skewLogEvery limits the warning about events dated ahead of their receipt
// to one line per sensor per interval: a sensor whose clock is hours ahead
// sends every batch that way.
const skewLogEvery = time.Minute

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	received := time.Now()
	if h.Now != nil {
		received = h.Now()
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method_not_allowed"}`))
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnsupportedMediaType)
		_, _ = w.Write([]byte(`{"error":"invalid_content_type"}`))
		return
	}

	// Bearer token validation
	authz := r.Header.Get("Authorization")
	if authz == "" || !strings.HasPrefix(strings.ToLower(authz), "bearer ") {
		if h.Metrics != nil {
			h.Metrics.IncRequests("unknown", http.StatusUnauthorized)
		}
		h.respondErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	// Lowercase prefix already verified above; slice off "bearer " (7 bytes) regardless of case.
	token := strings.TrimSpace(authz[len("bearer "):])
	sensorID := h.Validator.Validate(token)
	if sensorID == "" {
		if h.Metrics != nil {
			h.Metrics.IncRequests("unknown", http.StatusUnauthorized)
		}
		h.respondErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	// X-Spip-ID must match the sensor for this token (one token per sensor)
	headerSensorID := r.Header.Get("X-Spip-ID")
	if headerSensorID != "" && headerSensorID != sensorID {
		h.respondErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if headerSensorID == "" {
		headerSensorID = sensorID
	}
	// Recorded for every authenticated request, a rate-limited one included:
	// which version a sensor runs does not depend on whether this batch fits.
	h.Versions.Observe(headerSensorID, r.Header.Get(VersionHeader))

	// Per-sensor rate limit
	if !h.RateLimiter.Allow(headerSensorID) {
		h.Log.Warn().Str("sensor_id", headerSensorID).Msg("rate limit exceeded (429)")
		if h.Metrics != nil {
			h.Metrics.IncRequests(headerSensorID, http.StatusTooManyRequests)
		}
		w.Header().Set("Retry-After", "1")
		h.respondErr(w, http.StatusTooManyRequests, "rate_limit_exceeded")
		return
	}

	// Body size limit
	r.Body = http.MaxBytesReader(w, r.Body, h.MaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		if strings.Contains(err.Error(), "request body too large") {
			if h.Metrics != nil {
				h.Metrics.IncRequests(headerSensorID, http.StatusRequestEntityTooLarge)
			}
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":"payload_too_large"}`))
			return
		}
		h.Log.Debug().Err(err).Msg("read body")
		if h.Metrics != nil {
			h.Metrics.IncRequests(headerSensorID, http.StatusBadRequest)
		}
		h.respondErr(w, http.StatusBadRequest, "invalid_request")
		return
	}

	// Request body must be a JSON array
	bodyTrim := strings.TrimSpace(string(body))
	if bodyTrim == "" || bodyTrim[0] != '[' {
		if h.Metrics != nil {
			h.Metrics.IncRequests(headerSensorID, http.StatusBadRequest)
		}
		h.respondErr(w, http.StatusBadRequest, "invalid_request")
		return
	}
	var events []map[string]interface{}
	if err := json.Unmarshal(body, &events); err != nil {
		if h.Metrics != nil {
			h.Metrics.IncRequests(headerSensorID, http.StatusBadRequest)
		}
		h.respondErr(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if events == nil {
		if h.Metrics != nil {
			h.Metrics.IncRequests(headerSensorID, http.StatusBadRequest)
		}
		h.respondErr(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if len(events) > h.MaxEvents {
		if h.Metrics != nil {
			h.Metrics.IncRequests(headerSensorID, http.StatusRequestEntityTooLarge)
		}
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte(`{"error":"batch_too_large"}`))
		return
	}
	for i := range events {
		if events[i] == nil {
			if h.Metrics != nil {
				h.Metrics.IncRequests(headerSensorID, http.StatusBadRequest)
			}
			h.respondErr(w, http.StatusBadRequest, "invalid_request")
			return
		}
		b, _ := json.Marshal(events[i])
		if int64(len(b)) > h.MaxEventBytes {
			if h.Metrics != nil {
				h.Metrics.IncRequests(headerSensorID, http.StatusRequestEntityTooLarge)
			}
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":"event_too_large"}`))
			return
		}
	}

	// A batch sent again gets the answer its first copy earned, and is not
	// stored again.
	key := keyOf(sensorID, body)
	claim, err := h.taken.claim(r.Context(), key)
	if err != nil {
		return // the sensor hung up while the first copy was in progress
	}
	if claim == nil {
		h.Metrics.IncRequests(headerSensorID, http.StatusOK)
		h.Metrics.IncRepeats(headerSensorID)
		h.Log.Info().Str("sensor_id", headerSensorID).Int("events", len(events)).
			Msg("ingest batch sent again, already taken")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	stored := false
	defer func() { h.taken.finish(key, claim, stored) }()

	if !h.EventLimiter.AllowN(headerSensorID, len(events)) {
		h.Log.Warn().Str("sensor_id", headerSensorID).Int("events", len(events)).Msg("event rate limit exceeded (429)")
		if h.Metrics != nil {
			h.Metrics.IncRequests(headerSensorID, http.StatusTooManyRequests)
		}
		w.Header().Set("Retry-After", "1")
		h.respondErr(w, http.StatusTooManyRequests, "event_rate_limit_exceeded")
		return
	}

	if h.Metrics != nil {
		h.Metrics.IncRequests(headerSensorID, http.StatusOK)
		h.Metrics.AddEvents(headerSensorID, len(events))
	}

	// The receive time and the token's sensor go into every event before
	// anything else touches it.
	skew := stampReceipt(events, sensorID, received)
	if skew.Ahead > 0 && h.shouldLogSkew(sensorID, received) {
		h.Log.Warn().Str("sensor_id", sensorID).Int("ahead", skew.Ahead).Int("behind", skew.Behind).
			Str("worst", skew.Worst.Round(time.Second).String()).
			Msg("events dated more than 5 minutes after Loom received them: the sensor clock is ahead")
	}

	// Process (enrich + output)
	if err := h.ProcessBatch(headerSensorID, events); err != nil {
		h.Log.Error().Err(err).Str("sensor_id", headerSensorID).Msg("process batch")
		if h.Metrics != nil {
			h.Metrics.IncRequests(headerSensorID, http.StatusInternalServerError)
		}
		h.respondErr(w, http.StatusInternalServerError, "internal_error")
		return
	}
	stored = true

	logOK := h.Log.Info().Str("sensor_id", headerSensorID).Int("events", len(events))
	if skew.Ahead > 0 || skew.Behind > 0 {
		logOK = logOK.Int("dated_ahead", skew.Ahead).Int("dated_behind", skew.Behind)
	}
	logOK.Msg("ingest batch ok")
	w.WriteHeader(http.StatusNoContent)
}

// shouldLogSkew reports whether sensorID's skew warning is due, and if so
// records that it was logged at now.
func (h *Handler) shouldLogSkew(sensorID string, now time.Time) bool {
	h.skewMu.Lock()
	defer h.skewMu.Unlock()
	if last, ok := h.skewLogged[sensorID]; ok && now.Sub(last) < skewLogEvery {
		return false
	}
	if h.skewLogged == nil {
		h.skewLogged = map[string]time.Time{}
	}
	h.skewLogged[sensorID] = now
	return true
}

func (h *Handler) respondErr(w http.ResponseWriter, code int, errMsg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(`{"error":"` + errMsg + `"}`))
}
