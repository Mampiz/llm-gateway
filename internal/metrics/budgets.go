package metrics

import "github.com/prometheus/client_golang/prometheus"

// Budget is what a team may spend in its current period and what it has spent.
type Budget struct {
	Team         string
	Limit, Spent float64
}

// Budgets publishes the state of every budget. It asks at each scrape and does
// not wait for a request, or a new month would still show the spending of the
// last one until the team came back.
func Budgets(read func() []Budget) prometheus.Collector { return budgets(read) }

type budgets func() []Budget

var (
	limitDesc = prometheus.NewDesc("llmgw_budget_limit_usd",
		"What a team may spend in its period, in dollars.", []string{labelTeam}, nil)
	spentDesc = prometheus.NewDesc("llmgw_budget_spent_usd",
		"What a team has spent in its current period, in dollars, as far as this instance knows.", []string{labelTeam}, nil)
)

func (budgets) Describe(ch chan<- *prometheus.Desc) {
	ch <- limitDesc
	ch <- spentDesc
}

func (read budgets) Collect(ch chan<- prometheus.Metric) {
	for _, b := range read() {
		ch <- prometheus.MustNewConstMetric(limitDesc, prometheus.GaugeValue, b.Limit, b.Team)
		ch <- prometheus.MustNewConstMetric(spentDesc, prometheus.GaugeValue, b.Spent, b.Team)
	}
}
