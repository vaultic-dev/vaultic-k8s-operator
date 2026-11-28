package auth

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	tokenExchanges = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "vaultic_operator_token_exchanges_total",
		Help: "Workload identity token exchanges with Vaultic, by result (success or error).",
	}, []string{"result"})

	tokenCacheHits = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "vaultic_operator_token_cache_hits_total",
		Help: "Workload identity token requests served from the in-memory cache.",
	})
)

func init() {
	metrics.Registry.MustRegister(tokenExchanges, tokenCacheHits)
}
