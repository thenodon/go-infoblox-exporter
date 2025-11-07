package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"flag"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/segmentio/ksuid"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	"github.com/urfave/negroni"

	"go-infoblox-exporter/probes"
)

var version = "undefined"

// ---- Multi-grid support types (viper-based) ----
type MasterConfig struct {
	Host               string `mapstructure:"host"`
	Username           string `mapstructure:"username"`
	Password           string `mapstructure:"password"`
	Token              string `mapstructure:"token"`
	InsecureSkipVerify bool   `mapstructure:"insecure_skip_verify"`
}
type Masters map[string]MasterConfig

func loadMasters() (Masters, error) {
	var m Masters
	if !viper.IsSet("exporter.masters") {
		return nil, fmt.Errorf("config exporter.masters is not set")
	}
	if err := viper.UnmarshalKey("exporter.masters", &m); err != nil {
		return nil, fmt.Errorf("cannot unmarshal exporter.masters: %w", err)
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("exporter.masters is empty")
	}
	return m, nil
}

// ----------------------------------

func main() {
	flag.Usage = func() {
		fmt.Printf("Usage of %s:\n", ExporterName)
		fmt.Printf("Version %s\n", version)
		flag.PrintDefaults()
	}

	SetDefaultValues()

	flag.Int("p", viper.GetInt("exporter.port"), "The port to start on")

	logFile := flag.String("logfile", viper.GetString("exporter.logfile"), "Set log file, default stdout")
	logFormat := flag.String("logformat", viper.GetString("exporter.logformat"), "Set log format to text or json, default json")

	// Support both -config and -config.file
	configFile := flag.String("config", viper.GetString("exporter.config"), "Set configuration file, default config.yaml")
	configFileAlias := flag.String("config.file", "", "Alias for -config (Prometheus-style), overrides -config if set")

	usage := flag.Bool("u", false, "Show usage")
	versionFlag := flag.Bool("v", false, "Show version")
	// writeConfig := flag.Bool("default", false, "Write default config (disabled)")

	flag.Parse()

	log.SetFormatter(&log.JSONFormatter{})
	if *logFormat == "text" {
		log.SetFormatter(&log.TextFormatter{})
	}

	// Set the log output to a file if specified, otherwise log on stdout
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			log.WithFields(log.Fields{"error": err}).Error("Can not open logfile")
			os.Exit(1)
		}
		log.SetOutput(f)
	}

	if *usage {
		flag.Usage()
		os.Exit(0)
	}

	if *versionFlag {
		fmt.Println(version)
		os.Exit(0)
	}

	// if *writeConfig {
	// 	// WriteDefaultConfig(*configFile) // disabled: function not available
	// }

	// Pick config path from alias if provided
	cpath := *configFile
	if *configFileAlias != "" {
		cpath = *configFileAlias
	}

	// Set the file settings on the viper instance
	viper.SetConfigFile(cpath)

	// Find and read the config file
	err := viper.ReadInConfig()
	if err != nil {
		log.WithFields(log.Fields{"error": err}).Error("Configuration file not valid")
		os.Exit(1)
	}

	// --- MULTI-GRID: load masters map for target-based selection ---
	masters, err := loadMasters()
	if err != nil {
		log.WithFields(log.Fields{"error": err}).Fatal("Masters config not valid")
	}

	// Create a Prometheus histogram for response time of the exporter
	responseTime := promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    MetricsPrefix + "request_duration_seconds",
		Help:    "Histogram of the time (in seconds) each request took to complete.",
		Buckets: []float64{0.001, 0.005, 0.010, 0.020, 0.100, 0.200, 0.500, 1.000, 2.000},
	},
		[]string{"url", "status"},
	)
	http.Handle("/alive",
		logCall(promMonitor(http.HandlerFunc(alive), responseTime, "/alive")))

	// Wrap /probe with basic auth + multi-grid target selection
	http.Handle("/probe",
		logCall(promMonitor(basicAuth(withTarget(masters, http.HandlerFunc(ProbeHandler))), responseTime, "/probe")))

	http.Handle("/metrics", promhttp.Handler())

	log.Info(fmt.Sprintf("%s starting on port %d", ExporterName, viper.GetInt("exporter."+
		"port")))
	s := &http.Server{
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		Addr:         ":" + strconv.Itoa(viper.GetInt("exporter.port")),
	}
	log.Fatal(s.ListenAndServe())
}

// Middleware that checks password if set in exporter.basic_auth
func basicAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check if basic auth should be used
		if !viper.IsSet("exporter.basic_auth") {
			next.ServeHTTP(w, r)
			return
		}

		// Validate the username and password
		username := viper.GetString("exporter.basic_auth.username")
		password := viper.GetString("exporter.basic_auth.password")
		if username == "" || password == "" {
			log.WithFields(log.Fields{"endpoint": "probe"}).Error("No username/password found in config")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		// Get the Basic Authentication credentials
		u, p, ok := r.BasicAuth()

		// Check if password is empty
		if !ok {
			// Request Basic Authentication otherwise
			w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		// Use ConstantTimeCompare to prevent timing attacks
		usernameSha := sha256.Sum256([]byte(username))
		passwordSha := sha256.Sum256([]byte(password))
		uSha := sha256.Sum256([]byte(u))
		pSha := sha256.Sum256([]byte(p))

		usernameOk := (subtle.ConstantTimeCompare(usernameSha[:], uSha[:]) == 1)
		passwordOk := (subtle.ConstantTimeCompare(passwordSha[:], pSha[:]) == 1)

		// Log and return if username and password not provided or incorrect
		if !usernameOk || !passwordOk {
			log.WithFields(log.Fields{"endpoint": "probe"}).Error("Invalid username/password")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		// Add the user name to the request context
		ctx := context.WithValue(r.Context(), "user", u)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// withTarget reads ?target, selects appropriate master from config, creates
// a per-request Infoblox API client, and injects it into probes via SetInfobloxApi.
func withTarget(masters Masters, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("target")
		if target == "" {
			http.Error(w, "missing required query param: target", http.StatusBadRequest)
			return
		}
		mc, ok := masters[target]
		if !ok {
			http.Error(w, "unknown target in exporter.masters: "+target, http.StatusBadRequest)
			return
		}

		// Build a per-target client.
		// NOTE: Adjust this constructor to your actual probes API.
		// For full multi-grid support, add a constructor like:
		//   probes.NewInfobloxApiFor(host, user, pass, token string, insecure bool)
		// and call it here. As a backwards-compatible default, we keep NewInfobloxApi().
		_ = mc // mc is currently unused until probes adds parameterized constructor
		api := probes.NewInfobloxApi()
		probes.SetInfobloxApi(api)

		// Pass target info into context (useful for logging inside handlers)
		ctx := context.WithValue(r.Context(), "target", target)
		ctx = context.WithValue(ctx, "target_host", mc.Host)

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Monitors an endpoint's response time and status returns for Prometheus
func promMonitor(next http.Handler, metric *prometheus.HistogramVec, name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		lrw := loggingResponseWriter{ResponseWriter: w}
		next.ServeHTTP(&lrw, r)
		metric.With(prometheus.Labels{"url": name, "status": strconv.Itoa(lrw.statusCode)}).Observe(time.Since(start).Seconds())
	})
}

func logCall(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := ksuid.New()
		start := time.Now()
		n := negroni.NewResponseWriter(w)
		next.ServeHTTP(n, r)
		log.WithFields(log.Fields{
			"request_id":   id,
			"method":       r.Method,
			"path":         r.URL.Path,
			"status":       n.Status(),
			"text_status":  http.StatusText(n.Status()),
			"duration":     time.Since(start).String(),
			"remote_addr":  r.RemoteAddr,
			"ip":           r.Header.Get("X-Forwarded-For"),
			"proto":        r.Proto,
			"referer":      r.Referer(),
			"user_agent":   r.UserAgent(),
			"bytes_in":     r.Header.Get("Content-Length"),
			"bytes_out":    n.Header().Get("Content-Length"),
			"content_type": n.Header().Get("Content-Type"),
		}).Info("request complete")
	})
}

type loggingResponseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (lrw *loggingResponseWriter) WriteHeader(code int) {
	lrw.statusCode = code
	lrw.ResponseWriter.WriteHeader(code)
}

func alive(w http.ResponseWriter, r *http.Request) {

	var alive = fmt.Sprintf("infoblox-exporter version %s alive\n", version)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(alive)))
	lrw := loggingResponseWriter{ResponseWriter: w}
	lrw.WriteHeader(200)

	_, err := w.Write([]byte(alive))
	if err != nil {
		log.WithFields(log.Fields{"error": err, "endpoint": "alive"}).Error("write api response failed")
	}
}
