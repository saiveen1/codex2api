package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestDiagnosticUnmatchedRouteShapeAndFingerprint(t *testing.T) {
	read := installDiagnosticTestSink(t)
	r := gin.New()
	r.Use(RequestDiagnosticMiddleware(nil))
	// A catalog-looking path may still be unmatched, e.g. a wrong HTTP method.
	r.POST("/v1/models", func(c *gin.Context) { c.Status(http.StatusOK) })
	cases := []struct {
		target, shape string
		fingerprint   bool
	}{
		{"/v1/usage?token=PRIVATE_SENTINEL", "/v1/usage", false},
		{"/v1/.env", "/v1/.env", false},
		{"/v1/usage/PRIVATE_SENTINEL", "/v1/:segment/:segment", true},
		{"/v1/.env/PRIVATE_SENTINEL", "/v1/:segment/:segment", true},
		{"/v1/PRIVATE_SENTINEL/billing?token=first", "/v1/:segment/billing", true},
		{"/v1/%50RIVATE_SENTINEL/billing?token=second", "/v1/:segment/billing", true},
		{"/v1/PRIVATE_SENTINEL2/billing?token=first", "/v1/:segment/billing", true},
		{"/v1/PRIVATE_SENTINEL/billing/PRIVATE_SENTINEL", "/v1/:segment/:segment/:segment", true},
		{"/v1beta", "/v1beta", false},
		{"/backend-api/codex/PRIVATE_SENTINEL", "/backend-api/codex/:segment", true},
		{"/responses", "/responses", false},
		{"/v1/models", "/v1/models", false},
		{"/v1/" + strings.Repeat("PRIVATE_SENTINEL/", 40) + "billing", "/v1" + strings.Repeat("/:segment", 6) + "/*/billing", true},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.target, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s: unexpected status %d", tc.target, w.Code)
		}
	}
	events := read()
	if len(events) != len(cases) {
		t.Fatalf("got %d diagnostics, want %d", len(events), len(cases))
	}
	for i, tc := range cases {
		e := events[i]
		if e.Stage != "route_not_found" || e.RouteMatch != diagnosticRouteUnmatched || e.Method != http.MethodGet || e.Endpoint != tc.shape || e.RouteShape != tc.shape || (e.RouteFingerprint != "") != tc.fingerprint {
			t.Fatalf("%s: wrong route diagnostic: %+v", tc.target, e)
		}
	}
	if events[4].RouteFingerprint != events[5].RouteFingerprint || events[4].RouteFingerprint == events[6].RouteFingerprint {
		t.Fatal("fingerprint must group the same routed path independent of query/escaping, but distinguish different redacted paths")
	}
}
