package tools

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/samber/whatsapp-mcp/internal/obs"
)

// inFlightGauge reads the requests_in_flight gauge of reg.
func inFlightGauge(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	for _, f := range families {
		if f.GetName() != "whatsapp_mcp_"+name {
			continue
		}

		for _, m := range f.GetMetric() {
			if g := m.GetGauge(); g != nil {
				return g.GetValue()
			}

			return m.GetCounter().GetValue()
		}
	}

	t.Fatalf("metric %s not exposed", name)

	return 0
}

func TestLimitInFlight_RefusesOverCapAndFreesSlots(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := obs.NewMetrics(reg)
	entered, release := make(chan struct{}), make(chan struct{})

	h := limitInFlight(1, m, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}

		<-release
		w.WriteHeader(http.StatusOK)
	}))

	first := httptest.NewRecorder()
	done := make(chan struct{})

	go func() {
		defer close(done)

		h.ServeHTTP(first, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil))
	}()

	<-entered

	second := httptest.NewRecorder()
	h.ServeHTTP(second, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil))

	if second.Code != http.StatusServiceUnavailable || second.Header().Get("Retry-After") == "" {
		t.Fatalf("over cap: code %d, Retry-After %q", second.Code, second.Header().Get("Retry-After"))
	}

	if got := inFlightGauge(t, reg, "requests_in_flight"); got != 1 {
		t.Errorf("requests_in_flight while one runs = %v, want 1", got)
	}

	if got := inFlightGauge(t, reg, "requests_refused_total"); got != 1 {
		t.Errorf("requests_refused_total = %v, want 1", got)
	}

	close(release)
	<-done

	if got := inFlightGauge(t, reg, "requests_in_flight"); got != 0 {
		t.Errorf("requests_in_flight after the end = %v, want 0", got)
	}

	if first.Code != http.StatusOK {
		t.Errorf("first request code = %d, want 200", first.Code)
	}
}

func TestLimitInFlight_NoCapWhenZero(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	h := limitInFlight(0, obs.NewMetrics(reg), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil))

	if rec.Code != http.StatusOK {
		t.Errorf("code = %d, want 200 without a cap", rec.Code)
	}

	if got := testutil.CollectAndCount(reg); got == 0 {
		t.Error("no metric registered")
	}
}
