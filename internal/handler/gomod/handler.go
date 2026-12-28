package gomod

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jverhoeks/escrow/internal/alerts"
	"github.com/jverhoeks/escrow/internal/cache"
	"github.com/jverhoeks/escrow/internal/eventlog"
	"github.com/jverhoeks/escrow/internal/gate"
	"github.com/jverhoeks/escrow/internal/metrics"
	"github.com/jverhoeks/escrow/internal/pkgname"
	"github.com/jverhoeks/escrow/internal/policy"
	"github.com/jverhoeks/escrow/internal/staleserve"
	"github.com/jverhoeks/escrow/internal/trust"
	"github.com/jverhoeks/escrow/internal/upstream"
	"golang.org/x/sync/singleflight"
)

const (
	modTTL  = 24 * time.Hour
	listTTL = 5 * time.Minute
)

type Handler struct {
	client        *http.Client
	metaClient    *http.Client // metadata fetches: shares transport, total timeout (#73)
	upstreamURL   string
	engine        *trust.Engine // full engine: age + OSV + publisher (download time)
	listingEngine *trust.Engine // age-only engine (info/latest listing)
	policy        *policy.Engine
	cache         cache.Cache
	evlog         *eventlog.Log
	webhook       *alerts.Webhook // may be nil
	sfInfo        singleflight.Group
}

func New(client *http.Client, upstreamURL string, engine *trust.Engine, pol *policy.Engine, c cache.Cache, evLog *eventlog.Log) *Handler {
	if upstreamURL == "" {
		upstreamURL = "https://proxy.golang.org"
	}
	return &Handler{client: client, metaClient: upstream.MetadataClient(client), upstreamURL: upstreamURL, engine: engine, policy: pol, cache: c, evlog: evLog}
}

func (h *Handler) WithWebhook(wh *alerts.Webhook) *Handler {
	h.webhook = wh
	return h
}

func (h *Handler) WithListingEngine(e *trust.Engine) *Handler {
	h.listingEngine = e
	return h
}

func (h *Handler) Mount(r chi.Router) {
	r.Route("/go", func(r chi.Router) {
		r.Get("/*", h.Serve)
	})
}

func (h *Handler) Serve(w http.ResponseWriter, r *http.Request) {
	urlPath := chi.URLParam(r, "*")
	if !pkgname.Safe(urlPath) {
		http.Error(w, "invalid package name", http.StatusBadRequest)
		return
	}

	if idx := strings.Index(urlPath, "/@v/"); idx >= 0 {
		h.serveVersioned(w, r, urlPath[:idx], urlPath[idx+4:])
		return
	}
	if module, ok := strings.CutSuffix(urlPath, "/@latest"); ok && validModule(module) {
		h.serveLatest(w, r, module)
		return
	}
	http.NotFound(w, r)
}

// validModule reports whether an escaped module path can be a real module: Go
// module paths never contain '@', so one here means a malformed or smuggled
// request (e.g. a second "/@v/" segment).
func validModule(escapedModule string) bool {
	return escapedModule != "" && !strings.Contains(escapedModule, "@")
}

// serveVersioned dispatches the GOPROXY "$module/@v/$request" endpoints. Only
// the protocol's exact request forms are accepted; anything else is a 404 and is
// never forwarded upstream. Forwarding unknown requests let an encoded zip
// request ("v1.0.0.zi%70") reach the upstream without the zip policy gate
// (GHSA-x7hv-xhvg-53fq). Requests arrive percent-decoded (server.CanonicalPath)
// and pkgname.Safe has already rejected any leftover '%'.
func (h *Handler) serveVersioned(w http.ResponseWriter, r *http.Request, escapedModule, request string) {
	if !validModule(escapedModule) || strings.Contains(request, "/") {
		http.NotFound(w, r)
		return
	}
	if request == "list" {
		h.serveList(w, r, escapedModule)
		return
	}
	ext, ok := versionedExt(request)
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch ext {
	case ".info":
		h.serveInfo(w, r, escapedModule, request)
	case ".mod":
		h.serveMod(w, r, escapedModule, request)
	case ".zip":
		h.serveZip(w, r, escapedModule, request)
	}
}

// versionedExt returns the extension of a "$version.info|.mod|.zip" request.
// The version must be non-empty and start with 'v' like every Go module version.
func versionedExt(request string) (ext string, ok bool) {
	for _, ext := range []string{".info", ".mod", ".zip"} {
		if v, found := strings.CutSuffix(request, ext); found {
			return ext, len(v) >= 2 && v[0] == 'v'
		}
	}
	return "", false
}

func (h *Handler) serveInfo(w http.ResponseWriter, r *http.Request, escapedModule, request string) {
	cacheKey := "go/info/" + escapedModule + "/@v/" + request
	if cached, _ := h.cache.GetMeta(r.Context(), cacheKey); cached != nil {
		metrics.CacheHitsTotal.WithLabelValues("go", "info").Inc()
		w.Header().Set("Content-Type", "application/json")
		w.Write(cached)
		return
	}

	sfKey := escapedModule + "/@v/" + request
	raw, err, _ := h.sfInfo.Do(sfKey, func() (any, error) {
		upURL := fmt.Sprintf("%s/%s/@v/%s", h.upstreamURL, escapedModule, request)
		t0 := time.Now()
		resp, err := h.metaClient.Get(upURL)
		metrics.ProxyRequestDuration.WithLabelValues("go").Observe(time.Since(t0).Seconds())
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return &proxyResult{status: resp.StatusCode}, nil
		}
		bodyBytes, err := upstream.ReadBody(resp.Body)
		if err != nil {
			return nil, err
		}
		var info struct {
			Version string    `json:"Version"`
			Time    time.Time `json:"Time"`
		}
		if err := json.Unmarshal(bodyBytes, &info); err != nil {
			return nil, err
		}
		pkg := trust.Package{
			Ecosystem:   trust.EcosystemGo,
			Name:        unescape(escapedModule),
			Version:     info.Version,
			PublishedAt: info.Time,
		}
		eng := h.engine
		if h.listingEngine != nil {
			eng = h.listingEngine
		}
		result, _ := eng.Check(context.Background(), pkg)
		d := h.policy.Evaluate(result)
		metrics.RequestsTotal.WithLabelValues(string(pkg.Ecosystem), string(d.Action)).Inc()
		if d.Action == policy.ActionBlock {
			metrics.BlocksTotal.WithLabelValues(string(pkg.Ecosystem), d.Signal).Inc()
		}
		if h.evlog != nil {
			h.evlog.Record(eventlog.PackageEvent{
				Ecosystem: string(pkg.Ecosystem),
				Package:   pkg.Name + "@" + info.Version,
				Action:    string(d.Action),
				Signal:    d.Signal,
				Reason:    d.Reason,
				Kind:      eventlog.KindScanned,
				Vulns:     d.Vulns,
			})
		}
		if d.Action == policy.ActionBlock && h.webhook != nil {
			_ = h.webhook.Send(pkg, d)
		}
		if d.Action == policy.ActionBlock {
			blocked := fmt.Sprintf(`{"blocked":true,"signal":%q,"reason":%q}`, d.Signal, d.Reason)
			return &proxyResult{status: http.StatusForbidden, body: []byte(blocked)}, nil
		}
		// Cache the allowed .info response so subsequent requests don't hit upstream.
		h.cache.SetMeta(context.Background(), cacheKey, bodyBytes, modTTL)
		return &proxyResult{status: http.StatusOK, body: bodyBytes}, nil
	})
	if err != nil {
		if staleserve.Serve(w, r, h.cache, cacheKey, "application/json", "go", "info") {
			return
		}
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	res := raw.(*proxyResult)
	if res.status != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(res.status)
		w.Write(res.body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(res.body)
}

type proxyResult struct {
	status int
	body   []byte
}

// serveMod proxies .mod files and caches them (they are immutable once published).
func (h *Handler) serveMod(w http.ResponseWriter, r *http.Request, escapedModule, request string) {
	cacheKey := "go/mod/" + escapedModule + "/@v/" + request
	if cached, _ := h.cache.GetMeta(r.Context(), cacheKey); cached != nil {
		metrics.CacheHitsTotal.WithLabelValues("go", "mod").Inc()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(cached)
		return
	}
	upURL := fmt.Sprintf("%s/%s/@v/%s", h.upstreamURL, escapedModule, request)
	resp, err := h.metaClient.Get(upURL)
	if err != nil {
		if staleserve.Serve(w, r, h.cache, cacheKey, "text/plain; charset=utf-8", "go", "mod") {
			return
		}
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
		return
	}
	body, err := upstream.ReadBody(resp.Body)
	if err != nil {
		http.Error(w, "upstream read error", http.StatusBadGateway)
		return
	}
	h.cache.SetMeta(r.Context(), cacheKey, body, modTTL)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(body)
}

// serveZip proxies .zip source archives and caches them as blobs.
func (h *Handler) serveZip(w http.ResponseWriter, r *http.Request, escapedModule, request string) {
	// The module name and version are unescaped from the bang-encoded request
	// path to match the clean values listing events use.
	module := unescape(escapedModule)
	version := unescape(strings.TrimSuffix(request, ".zip"))

	// Enforce policy on the artifact path before serving any bytes (blocklist +
	// OSV): a blocked or known-vulnerable version must not be downloadable even
	// via a pinned URL or a warm cache. See internal/gate.
	//
	// Fail closed: a zip whose module/version can't be parsed can't be
	// policy-checked, so it must not be served.
	if module == "" || version == "" {
		http.Error(w, "cannot verify package policy for this artifact", http.StatusForbidden)
		return
	}
	if gate.Check(r.Context(), h.engine, h.policy, h.evlog,
		trust.Package{Ecosystem: trust.EcosystemGo, Name: module, Version: version}).Action == policy.ActionBlock {
		http.Error(w, "blocked by policy", http.StatusForbidden)
		return
	}

	// Record a successful download event once per served zip, on both cache-hit
	// and cache-miss serve paths.
	recordDownload := func() {
		if h.evlog == nil || version == "" {
			return
		}
		h.evlog.Record(eventlog.PackageEvent{
			Ecosystem: string(trust.EcosystemGo),
			Package:   module + "@" + version,
			Action:    "allow",
			Kind:      eventlog.KindDownloaded,
			Reason:    "artifact downloaded",
		})
	}

	cacheKey := "go/zip/" + escapedModule + "/@v/" + request
	if blob, _ := h.cache.GetBlob(r.Context(), cacheKey); blob != nil {
		defer blob.Close()
		metrics.CacheHitsTotal.WithLabelValues("go", "zip").Inc()
		io.Copy(w, blob)
		recordDownload()
		return
	}
	upURL := fmt.Sprintf("%s/%s/@v/%s", h.upstreamURL, escapedModule, request)
	resp, err := h.client.Get(upURL)
	if err != nil {
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
		return
	}
	pr, pw := io.Pipe()
	cacheDone := make(chan struct{})
	go func() {
		defer close(cacheDone)
		if err := h.cache.SetBlob(context.Background(), cacheKey, pr); err != nil {
			// Unblock the TeeReader writer immediately on a cache-write failure
			// (e.g. disk-full / S3 error): otherwise the pipe write blocks until
			// WriteTimeout, holding the client and upstream connections. See #45.
			pr.CloseWithError(err)
		}
	}()
	_, copyErr := io.Copy(w, io.TeeReader(resp.Body, pw))
	pw.CloseWithError(copyErr)
	<-cacheDone
	recordDownload()
}

// serveList proxies the "$module/@v/list" version listing with a short meta
// cache. It is the only versioned endpoint served without a policy check, so it
// must only ever be reached for the exact "list" request.
func (h *Handler) serveList(w http.ResponseWriter, r *http.Request, escapedModule string) {
	const request = "list"
	const ttl = listTTL
	cacheKey := "go/pass/" + escapedModule + "/@v/" + request
	if cached, _ := h.cache.GetMeta(r.Context(), cacheKey); cached != nil {
		metrics.CacheHitsTotal.WithLabelValues("go", "pass").Inc()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(cached)
		return
	}
	upURL := fmt.Sprintf("%s/%s/@v/%s", h.upstreamURL, escapedModule, request)
	resp, err := h.metaClient.Get(upURL)
	if err != nil {
		if staleserve.Serve(w, r, h.cache, cacheKey, "text/plain; charset=utf-8", "go", "pass") {
			return
		}
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
		return
	}
	body, err := upstream.ReadBody(resp.Body)
	if err != nil {
		http.Error(w, "upstream read error", http.StatusBadGateway)
		return
	}
	h.cache.SetMeta(r.Context(), cacheKey, body, ttl)
	h.proxyHeaders(w, resp)
	w.Write(body)
}

func (h *Handler) serveLatest(w http.ResponseWriter, r *http.Request, escapedModule string) {
	sfKey := escapedModule + "/@latest"
	if cached, _ := h.cache.GetMeta(r.Context(), "go/latest/"+sfKey); cached != nil {
		metrics.CacheHitsTotal.WithLabelValues("go", "latest").Inc()
		w.Header().Set("Content-Type", "application/json")
		w.Write(cached)
		return
	}
	raw, err, _ := h.sfInfo.Do(sfKey, func() (any, error) {
		upURL := fmt.Sprintf("%s/%s/@latest", h.upstreamURL, escapedModule)
		resp, err := h.metaClient.Get(upURL)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return &proxyResult{status: resp.StatusCode}, nil
		}
		bodyBytes, err := upstream.ReadBody(resp.Body)
		if err != nil {
			return nil, err
		}
		var info struct {
			Version string    `json:"Version"`
			Time    time.Time `json:"Time"`
		}
		if err := json.Unmarshal(bodyBytes, &info); err != nil {
			return nil, err
		}
		pkg := trust.Package{
			Ecosystem:   trust.EcosystemGo,
			Name:        unescape(escapedModule),
			Version:     info.Version,
			PublishedAt: info.Time,
		}
		eng := h.engine
		if h.listingEngine != nil {
			eng = h.listingEngine
		}
		result, _ := eng.Check(context.Background(), pkg)
		d := h.policy.Evaluate(result)
		metrics.RequestsTotal.WithLabelValues(string(pkg.Ecosystem), string(d.Action)).Inc()
		if d.Action == policy.ActionBlock {
			metrics.BlocksTotal.WithLabelValues(string(pkg.Ecosystem), d.Signal).Inc()
			if h.evlog != nil {
				h.evlog.Record(eventlog.PackageEvent{
					Ecosystem: string(pkg.Ecosystem),
					Package:   pkg.Name + "@" + info.Version,
					Action:    string(d.Action),
					Signal:    d.Signal,
					Reason:    d.Reason,
					Kind:      eventlog.KindScanned,
					Vulns:     d.Vulns,
				})
			}
			if h.webhook != nil {
				_ = h.webhook.Send(pkg, d)
			}
			blocked := fmt.Sprintf(`{"blocked":true,"signal":%q,"reason":%q}`, d.Signal, d.Reason)
			return &proxyResult{status: http.StatusForbidden, body: []byte(blocked)}, nil
		}
		if h.evlog != nil {
			h.evlog.Record(eventlog.PackageEvent{
				Ecosystem: string(pkg.Ecosystem),
				Package:   pkg.Name + "@" + info.Version,
				Action:    string(d.Action),
				Signal:    d.Signal,
				Reason:    d.Reason,
				Kind:      eventlog.KindScanned,
				Vulns:     d.Vulns,
			})
		}
		// Cache the allowed @latest response with a short TTL.
		h.cache.SetMeta(context.Background(), "go/latest/"+sfKey, bodyBytes, listTTL)
		return &proxyResult{status: http.StatusOK, body: bodyBytes}, nil
	})
	if err != nil {
		if staleserve.Serve(w, r, h.cache, "go/latest/"+sfKey, "application/json", "go", "latest") {
			return
		}
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	res := raw.(*proxyResult)
	if res.status != http.StatusOK {
		// Use explicit JSON Content-Type for blocked/error JSON bodies, not http.Error's text/plain.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(res.status)
		w.Write(res.body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(res.body)
}

func (h *Handler) proxyHeaders(w http.ResponseWriter, resp *http.Response) {
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
}

// unescape converts GOPROXY-escaped module path to real form: !x → X (uppercase).
func unescape(s string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == '!' && i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z' {
			b.WriteByte(s[i+1] - 32)
			i += 2
		} else {
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}
