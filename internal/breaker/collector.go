package breaker

import "github.com/prometheus/client_golang/prometheus"

var (
	stateDesc = prometheus.NewDesc("circuit_breaker_state",
		"State of the circuit breaker: 0 closed, 1 half-open, 2 open.", []string{"name"}, nil)
	transitionsDesc = prometheus.NewDesc("circuit_breaker_transitions_total",
		"Circuit breaker state changes by the state entered.", []string{"name", "to"}, nil)
)

type collector []*Breaker

// NewCollector exposes the state and the state changes of the breakers, reading the state at scrape time.
func NewCollector(bs ...*Breaker) prometheus.Collector {
	return collector(bs)
}

func (c collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- stateDesc
	ch <- transitionsDesc
}

func (c collector) Collect(ch chan<- prometheus.Metric) {
	for _, b := range c {
		ch <- prometheus.MustNewConstMetric(stateDesc, prometheus.GaugeValue, float64(metricValue(b.State())), b.name)
		for _, s := range states {
			ch <- prometheus.MustNewConstMetric(transitionsDesc, prometheus.CounterValue,
				float64(b.transitions[metricValue(s)].Load()), b.name, s.String())
		}
	}
}
