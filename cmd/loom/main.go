package main

import (
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/honeylabshq/Loom/internal/auth"
	"github.com/honeylabshq/Loom/internal/buildinfo"
	"github.com/honeylabshq/Loom/internal/classify"
	"github.com/honeylabshq/Loom/internal/config"
	"github.com/honeylabshq/Loom/internal/enrich"
	"github.com/honeylabshq/Loom/internal/ingest"
	"github.com/honeylabshq/Loom/internal/output"
	"github.com/honeylabshq/Loom/internal/ratelimit"
	"github.com/honeylabshq/Loom/internal/server"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog"
)

func main() {
	configPath := flag.String("config", "loom.toml", "Path to config file (TOML)")
	showVersion := flag.Bool("version", false, "print the commit this binary was built from and exit")
	flag.Parse()
	if *showVersion {
		os.Stdout.WriteString("loom " + buildinfo.Commit() + "\n")
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		// Don't log token or config content
		os.Stderr.WriteString("config: " + err.Error() + "\n")
		os.Exit(1)
	}

	// Structured logging; do not log full request bodies or tokens
	logLevel := zerolog.InfoLevel
	switch cfg.Logging.Level {
	case "debug":
		logLevel = zerolog.DebugLevel
	case "warn":
		logLevel = zerolog.WarnLevel
	case "error":
		logLevel = zerolog.ErrorLevel
	}
	zerolog.SetGlobalLevel(logLevel)
	var log zerolog.Logger
	if cfg.Logging.Format == "console" {
		log = zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr}).With().Timestamp().Logger()
	} else {
		log = zerolog.New(os.Stderr).With().Timestamp().Logger()
	}

	if cfg.Server.ManagementListenAddress != "" && strings.HasPrefix(cfg.Server.ManagementListenAddress, ":") {
		log.Warn().Str("addr", cfg.Server.ManagementListenAddress).
			Msg("management server bound to all interfaces; consider 127.0.0.1:<port> to avoid public exposure")
	}

	validator := auth.NewValidator(cfg.Auth.Tokens)
	rateLimiter := ratelimit.NewPerSensorLimiter(cfg.Limits.PerSensorRPS)

	// Enrichment: optional GeoIP and ASN DBs
	var dnsEnricher *enrich.DNSEnricher
	if cfg.Enrichment.DNS.Enabled {
		ttl := cfg.Enrichment.DNS.CacheTTL
		if ttl <= 0 {
			ttl = 300
		}
		dnsEnricher = enrich.NewDNSEnricher(
			time.Duration(ttl)*time.Second,
			cfg.Enrichment.DNS.MaxQPS,
		)
	}
	enricher, err := enrich.NewEnricher(
		cfg.Enrichment.GeoIPDBPath,
		cfg.Enrichment.ASNDBPath,
		dnsEnricher,
		log,
	)
	if err != nil {
		log.Fatal().Err(err).Msg("enricher")
	}
	defer func() {
		if err := enricher.Close(); err != nil {
			log.Warn().Err(err).Msg("enricher close")
		}
	}()

	// Application-protocol classifier (nDPI). Built into the binary only under
	// the `ndpi` tag; otherwise this is a no-op and protocol labelling falls
	// back to ClickHouse. A classifier init failure is non-fatal: we log and
	// keep enriching everything else.
	if clf, err := classify.New(); err != nil {
		log.Warn().Err(err).Msg("protocol classifier unavailable; continuing without nDPI")
	} else {
		enricher.SetClassifier(clf)
		log.Info().Msg("nDPI protocol classifier enabled")
	}

	out, err := output.NewWriter(output.WriterConfig{
		Type:               cfg.Output.Type,
		ElasticsearchURL:   cfg.Output.ElasticsearchURL,
		ElasticsearchIndex: cfg.Output.ElasticsearchIndex,
		ElasticsearchUser:  cfg.Output.ElasticsearchUser,
		ElasticsearchPass:  cfg.Output.ElasticsearchPass,
		ClickHouseURL:      cfg.Output.ClickHouseURL,
		ClickHouseDatabase: cfg.Output.ClickHouseDatabase,
		ClickHouseTable:    cfg.Output.ClickHouseTable,
		ClickHouseUser:     cfg.Output.ClickHouseUser,
		ClickHousePassword: cfg.Output.ClickHousePassword,
		ClickHouseOutbox: output.OutboxConfig{
			Enabled:         cfg.Output.Outbox.Enabled,
			Dir:             cfg.Output.Outbox.Dir,
			MaxBytes:        cfg.Output.Outbox.MaxBytes,
			MaxBatchSize:    cfg.Output.Outbox.MaxBatchSize,
			RetryBackoff:    time.Duration(cfg.Output.Outbox.RetryBackoffMS) * time.Millisecond,
			RetryMaxBackoff: time.Duration(cfg.Output.Outbox.RetryMaxBackoffMS) * time.Millisecond,
		},
		ClickHouseFlushLog: func(rows int, err error) {
			if err != nil {
				log.Error().Err(err).Int("rows", rows).Msg("clickhouse flush failed")
			} else {
				log.Info().Int("rows", rows).Msg("clickhouse flush ok")
			}
		},
	})
	if err != nil {
		log.Fatal().Err(err).Msg("output")
	}
	// afterClose runs once the output has written its buffer for the last time.
	afterClose := func() {}
	defer func() {
		if err := out.Close(); err != nil {
			log.Warn().Err(err).Msg("output close")
			return
		}
		afterClose()
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Periodic flush for ClickHouse so buffered events are sent and logged even when volume is low
	if cfg.Output.Type == "clickhouse" {
		flushEvery := time.Duration(cfg.Output.Outbox.FlushIntervalMS) * time.Millisecond
		if flushEvery <= 0 {
			flushEvery = 10 * time.Second
		}
		go func() {
			ticker := time.NewTicker(flushEvery)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := out.Flush(); err != nil {
						log.Error().Err(err).Msg("clickhouse periodic flush")
					}
				}
			}
		}()
	}

	var metricsHandler http.Handler
	var ingestMetrics *ingest.Metrics
	var promReg *prometheus.Registry
	if cfg.Observability.MetricsEnabled {
		promReg = prometheus.NewRegistry()
		metricsHandler = promhttp.HandlerFor(promReg, promhttp.HandlerOpts{})
		ingestMetrics = ingest.NewMetrics(promReg)
		build := prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "loom_build_info",
			Help: "1 for the commit and Go version this binary was built from",
		}, []string{"commit", "go_version"})
		promReg.MustRegister(build)
		build.WithLabelValues(buildinfo.Commit(), buildinfo.GoVersion()).Set(1)
	}
	log.Info().Str("commit", buildinfo.Commit()).Msg("loom starting")

	var versionReg prometheus.Registerer
	if promReg != nil {
		versionReg = promReg
	}
	sensorVersions := ingest.NewSensorVersions(cfg.Observability.SensorStateFile, versionReg, log)
	defer sensorVersions.Save()

	ingestHandler := &ingest.Handler{
		Validator:     validator,
		RateLimiter:   rateLimiter,
		EventLimiter:  ratelimit.NewEventLimiter(cfg.Limits.PerSensorEventsRPS, cfg.Limits.MaxEventsPerBatch),
		MaxBodyBytes:  cfg.Limits.MaxBodySizeBytes,
		MaxEvents:     cfg.Limits.MaxEventsPerBatch,
		MaxEventBytes: cfg.Limits.MaxEventSizeBytes,
		ProcessBatch: func(sensorID string, events []map[string]interface{}) error {
			for _, ev := range events {
				enricher.EnrichEvent(ev)
				if err := out.Write(ev); err != nil {
					return err
				}
			}
			return nil
		},
		Log:      log,
		Metrics:  ingestMetrics,
		Versions: sensorVersions,
	}
	if cfg.Observability.SensorStateFile != "" {
		takenFile := filepath.Join(filepath.Dir(cfg.Observability.SensorStateFile), "taken-batches")
		if n, err := ingestHandler.LoadTaken(takenFile); err != nil {
			log.Warn().Err(err).Msg("batches taken before this start are unknown; one sent again is stored again")
		} else {
			log.Info().Int("batches", n).Msg("batches taken before this start loaded")
		}
		afterClose = func() {
			if err := ingestHandler.SaveTaken(takenFile); err != nil {
				log.Warn().Err(err).Msg("taken batches not saved; one sent again after the restart is stored again")
			}
		}
	}

	srv := &server.Server{
		IngestHandler:     ingestHandler,
		EnricherReady:     enricher.Ready,
		OutputReady:       func() bool { return true },
		MetricsHandler:    metricsHandler,
		Logger:            log,
		CertFile:          cfg.Server.CertFile,
		KeyFile:           cfg.Server.KeyFile,
		ListenAddr:        cfg.Server.ListenAddress,
		ManagementAddr:    cfg.Server.ManagementListenAddress,
		IPRateLimit:       cfg.Limits.GlobalIPRPS,
		TrustProxyHeaders: cfg.Server.TrustProxyHeaders,
		MaxConnections:    cfg.Server.MaxConnections,
		ManagementRoutes: map[string]http.Handler{
			"/version": jsonHandler(func() any {
				return map[string]string{
					"service":    "loom",
					"commit":     buildinfo.Commit(),
					"started_at": buildinfo.Started().Format(time.RFC3339),
					"go_version": buildinfo.GoVersion(),
				}
			}),
			"/sensors": jsonHandler(func() any {
				list := sensorVersions.Snapshot()
				if list == nil {
					list = []ingest.SensorState{}
				}
				return map[string]any{"sensors": list}
			}),
		},
	}

	served := make(chan struct{})
	go func() {
		defer close(served)
		if err := srv.Run(ctx); err != nil && err != http.ErrServerClosed {
			log.Error().Err(err).Msg("server")
		}
	}()

	<-ctx.Done()
	log.Info().Msg("shutting down")
	// The requests in progress end first. The deferred Close writes the buffer
	// out for the last time, and an event accepted after that is lost.
	<-served
}

// jsonHandler serves the value body() returns as JSON, for the management
// listener's read-only routes.
func jsonHandler(body func() any) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(body())
	})
}
