package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
)

// GHSA-x7hv-xhvg-53fq: handlers must see the percent-decoded path so artifact
// dispatch and policy checks use the same name/version the upstream resolves.
func TestCanonicalPath_RoutesOnDecodedPath(t *testing.T) {
	r := chi.NewRouter()
	r.Use(CanonicalPath)
	r.Get("/{package}", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("pkg:" + chi.URLParam(r, "package")))
	})
	r.Get("/{scope}/{package}", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("scoped:" + chi.URLParam(r, "scope") + "/" + chi.URLParam(r, "package")))
	})
	r.Route("/maven2", func(r chi.Router) {
		r.Get("/*", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("maven:" + chi.URLParam(r, "*")))
		})
	})
	r.Get("/cargo/crates/{name}/{version}/download", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("crate:" + chi.URLParam(r, "name") + "@" + chi.URLParam(r, "version")))
	})

	for raw, want := range map[string]string{
		"/lodash":        "pkg:lodash",
		"/@types%2fnode": "scoped:@types/node", // npm client form
		"/@types/node":   "scoped:@types/node",
		"/maven2/org/ex/lib/1.0.%30/lib-1.0.0.ja%72": "maven:org/ex/lib/1.0.0/lib-1.0.0.jar",
		"/cargo/crates/serde/1.0.%30/download":       "crate:serde@1.0.0",
		"/maven2/a/b/1.0/x.zi%2570":                  "maven:a/b/1.0/x.zi%70", // decoded once only
	} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, raw, nil)
		r.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusOK, rr.Code, raw)
		assert.Equal(t, want, rr.Body.String(), raw)
		// The request URL itself is left as sent (for access logging).
		assert.Equal(t, raw, req.URL.EscapedPath(), raw)
	}
}
