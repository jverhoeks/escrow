package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jverhoeks/escrow/internal/accesslog"
	"github.com/jverhoeks/escrow/internal/metrics"
	"github.com/rs/zerolog"
)

func ecoFromPath(p string) string {
	switch {
	case strings.HasPrefix(p, "/pypi/"):
		return "pypi"
	case strings.HasPrefix(p, "/go/"):
		return "go"
	case strings.HasPrefix(p, "/cargo/"):
		return "cargo"
	case strings.HasPrefix(p, "/composer/"):
		return "composer"
	case strings.HasPrefix(p, "/nuget/"):
		return "nuget"
	case strings.HasPrefix(p, "/maven2/"):
		return "maven"
	case strings.HasPrefix(p, "/healthz"), strings.HasPrefix(p, "/metrics"), strings.HasPrefix(p, "/dashboard"):
		return ""
	default:
		return "npm"
	}
}

// Options configures the HTTP server.
type Options struct {
	Version                  string
	Host                     string
	Port                     int
	StorageBackend           string
	// CacheHealth probes the active cache backend for /healthz (nil error =
	// healthy). Set from the cache's Healthy method. nil is treated as
	// always-healthy by HealthHandler.
	CacheHealth              func(context.Context) error
	WriteTimeoutSeconds      int
	ReadHeaderTimeoutSeconds int
	IdleTimeoutSeconds       int
	TLSCertFile              string
	TLSKeyFile               string
	ProxyRateLimitPerMin     int
	MaxRequestBodyMB         int    // cap on request (upload) body size in MB; 0 = unlimited
	AccessLogPath            string // Apache combined format log file; empty = disabled
	AccessLogMaxDays         int    // rotated files older than this are deleted; 0 → 30
	// UpstreamURLs maps ecosystem name → base URL for upstream health probes.
	UpstreamURLs map[string]string
}

type Server struct {
	http       *http.Server
	router     *chi.Mux
	log        zerolog.Logger
	certFile   string
	keyFile    string
	rl         *ipRateLimiter // may be nil
	accessLog  *AccessLogger  // may be nil
	accessRing *accesslog.Log // always present
}

// responseClassMiddleware counts every response by HTTP status class
// (2xx/3xx/4xx/5xx) into escrow_responses_total, feeding the error-rate signal
// (#19). It wraps the ResponseWriter to capture the status; chi's wrapper
// reports 0 when WriteHeader is never called, which we map to 200 (the implicit
// default). Registered right after Recoverer so it sits outside the rate
// limiter and counts 429s too.
//
// Note: a panic that Recoverer turns into a 500 unwinds past this middleware, so
// such 500s are not counted here — explicit error responses (the common case)
// are. Saturation is covered separately by the default Go/process collectors.
func responseClassMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ww := middleware.NewWrapResponseWriter(w, req.ProtoMajor)
		metrics.InFlightRequests.Inc()
		defer metrics.InFlightRequests.Dec() // also fires if a panic unwinds
		next.ServeHTTP(ww, req)
		code := ww.Status()
		if code == 0 {
			code = http.StatusOK
		}
		metrics.ResponsesTotal.WithLabelValues(fmt.Sprintf("%dxx", code/100)).Inc()
	})
}

// CanonicalPath makes chi route on the percent-decoded request path, so every
// handler's URL params (and therefore its artifact dispatch, policy checks and
// upstream URLs) see the same name/version the upstream registry will resolve.
//
// By default chi routes on r.URL.RawPath when it is set, leaving params
// percent-encoded: ".zi%70" escaped the Go handler's ".zip" policy-gated branch
// and "1.0.%30" escaped a blocklist entry for "1.0.0", while the upstream
// decoded both to the real artifact (GHSA-x7hv-xhvg-53fq). A '%' left after this
// single decode (double encoding, e.g. "%2570") is rejected by pkgname.Safe.
//
// Only chi's RoutePath is set; r.URL is untouched so access logs keep the raw
// request as the client sent it.
func CanonicalPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawPath != "" {
			if rctx := chi.RouteContext(r.Context()); rctx != nil {
				rctx.RoutePath = r.URL.Path
			}
		}
		next.ServeHTTP(w, r)
	})
}

func New(opts Options, log zerolog.Logger) *Server {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(CanonicalPath)
	r.Use(responseClassMiddleware)

	// Cap request (upload) body size on all proxy traffic. This limits inbound
	// uploads only — it does NOT affect large GET response downloads (Maven JARs,
	// wheels). The dashboard applies its own stricter 64KB limit on top.
	if opts.MaxRequestBodyMB > 0 {
		r.Use(maxRequestBodyMiddleware(opts.MaxRequestBodyMB))
	}

	ring := accesslog.New(2000)
	s := &Server{router: r, log: log, certFile: opts.TLSCertFile, keyFile: opts.TLSKeyFile, accessRing: ring}

	// In-memory access log ring — always on, independent of file logging, so
	// the dashboard's Access Logs view works with no config required.
	r.Use(accessRingMiddleware(ring))

	// Access log (Apache combined format) — optional, for persistence.
	if opts.AccessLogPath != "" {
		al, err := NewAccessLogger(opts.AccessLogPath, opts.AccessLogMaxDays)
		if err != nil {
			log.Warn().Err(err).Str("path", opts.AccessLogPath).Msg("access log disabled: cannot open file")
		} else {
			s.accessLog = al
			r.Use(al.Middleware())
			log.Info().Str("path", opts.AccessLogPath).Msg("access log enabled")
		}
	}
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'")
			if opts.TLSCertFile != "" {
				// HSTS: tell browsers to always use HTTPS. max-age=2 years.
				w.Header().Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			start := time.Now()
			ww := middleware.NewWrapResponseWriter(w, req.ProtoMajor)
			next.ServeHTTP(ww, req)
			ev := log.Debug().
				Str("method", req.Method).
				Str("path", req.URL.Path).
				Int("status", ww.Status()).
				Int("bytes", ww.BytesWritten()).
				Dur("ms", time.Since(start))
			if eco := ecoFromPath(req.URL.Path); eco != "" {
				ev = ev.Str("eco", eco)
			}
			ev.Msg("request")
		})
	})
	if opts.ProxyRateLimitPerMin > 0 {
		s.rl = newIPRateLimiter(opts.ProxyRateLimitPerMin)
		r.Use(s.rl.middleware())
		log.Info().Int("limit_per_min", opts.ProxyRateLimitPerMin).Msg("proxy rate limiting enabled")
	}
	r.Get("/healthz", metrics.HealthHandler(opts.Version, opts.StorageBackend, opts.UpstreamURLs, opts.CacheHealth))
	r.Handle("/metrics", metrics.MetricsHandler())
	// Serve a favicon directly. The npm proxy is mounted at root (/{package}),
	// so without this a browser's /favicon.ico request is treated as a package
	// fetch and proxied upstream (registry.npmjs.org/favicon.ico → 404),
	// polluting the access and upstream logs. A static route wins over /{package}.
	r.Get("/favicon.ico", faviconHandler)

	writeTimeout := time.Duration(opts.WriteTimeoutSeconds) * time.Second
	if writeTimeout == 0 {
		writeTimeout = 120 * time.Second
	}

	readHeaderTimeout := time.Duration(opts.ReadHeaderTimeoutSeconds) * time.Second
	if readHeaderTimeout == 0 {
		readHeaderTimeout = 10 * time.Second
	}
	idleTimeout := time.Duration(opts.IdleTimeoutSeconds) * time.Second
	if idleTimeout == 0 {
		idleTimeout = 120 * time.Second
	}

	s.http = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", opts.Host, opts.Port),
		Handler:           r,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
	return s
}

// faviconSVG is the dashboard's "E" mark, served at /favicon.ico so browsers
// (and the dashboard tab) get an icon without the request falling through to
// the npm proxy. SVG favicons are supported by all current browsers.
const faviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32">` +
	`<defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1">` +
	`<stop offset="0" stop-color="#2563eb"/><stop offset="1" stop-color="#16a34a"/>` +
	`</linearGradient></defs>` +
	`<rect width="32" height="32" rx="7" fill="url(#g)"/>` +
	`<text x="16" y="22" font-family="-apple-system,Segoe UI,sans-serif" font-size="20" ` +
	`font-weight="700" fill="#fff" text-anchor="middle">E</text></svg>`

// maxRequestBodyMiddleware caps the size of incoming request bodies (uploads)
// at limitMB megabytes using http.MaxBytesReader. When a handler reads past the
// limit, the read returns a *http.MaxBytesError; it's the handler's job to
// translate that into a 413. This does not constrain response (download) sizes.
func maxRequestBodyMiddleware(limitMB int) func(http.Handler) http.Handler {
	limit := int64(limitMB) * 1024 * 1024
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func faviconHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = io.WriteString(w, faviconSVG)
}

func (s *Server) Router() *chi.Mux { return s.router }

// AccessRing returns the in-memory access log ring, which records every request
// regardless of whether file logging is enabled.
func (s *Server) AccessRing() *accesslog.Log { return s.accessRing }

func (s *Server) Start() error {
	s.log.Info().Str("addr", s.http.Addr).Msg("escrow listening")
	if s.certFile != "" && s.keyFile != "" {
		s.log.Info().Str("cert", s.certFile).Msg("TLS enabled")
		return s.http.ListenAndServeTLS(s.certFile, s.keyFile)
	}
	return s.http.ListenAndServe()
}

func (s *Server) Shutdown(ctx context.Context) error {
	if s.rl != nil {
		s.rl.stop()
	}
	return s.http.Shutdown(ctx)
}
