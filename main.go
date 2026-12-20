// Command octopus_iog_exporter is a Prometheus exporter for Octopus Energy (GB)
// that reports the unit rates and standing charges currently in force on an
// account's electricity and gas meter points.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // so Europe/London works in minimal containers

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"octopus_iog_exporter/internal/version"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// secretFromEnv reads NAME, or the contents of the file named by NAME_FILE
// (handy for Docker/Kubernetes secrets).
func secretFromEnv(name string) (string, error) {
	if v := os.Getenv(name); v != "" {
		return v, nil
	}
	if path := os.Getenv(name + "_FILE"); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("reading %s_FILE: %w", name, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return "", nil
}

func main() {
	var (
		listen        = flag.String("listen", envOr("OCTOPUS_LISTEN_ADDRESS", ":9862"), "address to serve metrics on (env OCTOPUS_LISTEN_ADDRESS)")
		metricsPath   = flag.String("metrics-path", envOr("OCTOPUS_METRICS_PATH", "/metrics"), "path to serve metrics on (env OCTOPUS_METRICS_PATH)")
		intervalStr   = flag.String("interval", envOr("OCTOPUS_POLL_INTERVAL", "5m"), "how often to poll the Octopus API (env OCTOPUS_POLL_INTERVAL)")
		paymentMethod = flag.String("payment-method", envOr("OCTOPUS_PAYMENT_METHOD", "DIRECT_DEBIT"), "preferred payment method when a tariff lists several rates: DIRECT_DEBIT or NON_DIRECT_DEBIT (env OCTOPUS_PAYMENT_METHOD)")
		evDeviceID    = flag.String("ev-device-id", envOr("OCTOPUS_EV_DEVICE_ID", ""), "Intelligent Octopus device ID to read charging slots for; by default every EV device on the account is used (env OCTOPUS_EV_DEVICE_ID)")
		wholeHome     = flag.Bool("dispatch-whole-home", envOr("OCTOPUS_DISPATCH_WHOLE_HOME", "false") == "true", "apply the off-peak rate to the 'home' price too during smart-charging slots (env OCTOPUS_DISPATCH_WHOLE_HOME=true)")
		window        = flag.String("off-peak-window", envOr("OCTOPUS_OFF_PEAK_WINDOW", "23:30-05:30"), "off-peak window, local time, for Intelligent Octopus Go tariffs whose published rates carry no times (env OCTOPUS_OFF_PEAK_WINDOW)")
		tz            = flag.String("timezone", envOr("OCTOPUS_TIMEZONE", "Europe/London"), "timezone of the off-peak window and of 'today'/'yesterday' (env OCTOPUS_TIMEZONE)")
		usageStr      = flag.String("usage-interval", envOr("OCTOPUS_USAGE_INTERVAL", "30m"), "minimum time between fetches of smart meter consumption (env OCTOPUS_USAGE_INTERVAL)")
		showVersion   = flag.Bool("version", false, "print the version and exit")
		healthCheck   = flag.Bool("health", false, "check the health of the exporter already running on the listen address and exit 0 if healthy, 1 if not (for container health checks)")
	)
	flag.Parse()
	if *showVersion {
		fmt.Printf("octopus_iog_exporter %s\n", version.String())
		return
	}
	if *healthCheck {
		os.Exit(runHealthCheck(*listen, 5*time.Second))
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	offStart, offEnd, err := ParseWindow(*window)
	if err != nil {
		logger.Error("invalid off-peak window", "err", err)
		os.Exit(2)
	}
	loc, err := time.LoadLocation(*tz)
	if err != nil {
		logger.Error("invalid timezone", "timezone", *tz, "err", err)
		os.Exit(2)
	}
	usageInterval, err := time.ParseDuration(*usageStr)
	if err != nil || usageInterval < 0 {
		logger.Error("invalid usage interval", "usage-interval", *usageStr)
		os.Exit(2)
	}

	interval, err := time.ParseDuration(*intervalStr)
	if err != nil || interval < time.Minute {
		logger.Error("invalid poll interval (minimum 1m)", "interval", *intervalStr)
		os.Exit(2)
	}

	// Credentials come from the environment only, never flags, so they do
	// not appear in process listings.
	apiKey, err := secretFromEnv("OCTOPUS_API_KEY")
	if err != nil {
		logger.Error("reading API key", "err", err)
		os.Exit(2)
	}
	account, err := secretFromEnv("OCTOPUS_ACCOUNT_NUMBER")
	if err != nil {
		logger.Error("reading account number", "err", err)
		os.Exit(2)
	}
	if apiKey == "" || account == "" {
		logger.Error("OCTOPUS_API_KEY and OCTOPUS_ACCOUNT_NUMBER must be set (or their *_FILE variants)")
		os.Exit(2)
	}

	exp := NewExporter(NewClient(apiKey), Options{
		Account:           account,
		PaymentMethod:     *paymentMethod,
		EVDeviceID:        *evDeviceID,
		DispatchWholeHome: *wholeHome,
		OffPeakStart:      offStart,
		OffPeakEnd:        offEnd,
		Location:          loc,
		UsageInterval:     usageInterval,
	}, logger)

	reg := prometheus.NewRegistry()
	reg.MustRegister(exp,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go exp.Run(ctx, interval)

	mux := http.NewServeMux()
	mux.Handle(*metricsPath, promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.Handle(healthPath, exp.healthHandler(interval))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "<html><body><h1>Octopus Energy exporter</h1><p><a href=%q>Metrics</a> · <a href=%q>Health</a></p></body></html>", *metricsPath, healthPath)
	})

	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	logger.Info("starting octopus_iog_exporter", "version", version.String(), "listen", *listen, "interval", interval)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("http server", "err", err)
		os.Exit(1)
	}
}
