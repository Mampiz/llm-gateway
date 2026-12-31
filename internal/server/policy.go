package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/Mampiz/llm-gateway/internal/budget"
	"github.com/Mampiz/llm-gateway/internal/metrics"
	"github.com/Mampiz/llm-gateway/internal/policy"
	"github.com/Mampiz/llm-gateway/internal/provider"
)

// teamOf returns the team of the caller, or nil when there is no policy.
func (s *Server) teamOf(r *http.Request) *policy.Team {
	if s.policy == nil {
		return nil
	}
	team, ok := s.policy.TeamOf(CallerFrom(r.Context()))
	if !ok {
		// Loading the policy checks that every key has a team. If that ever
		// stops being true, the answer is no.
		return &policy.Team{Name: "none"}
	}
	return team
}

// refusal says why a team may not use a model, or "" when it may. A budget that
// does not know the price of a model could not stop anything, so a team that has
// one may only use models with a price.
func (s *Server) refusal(team *policy.Team, model string) string {
	if !team.Allows(model) {
		return "model"
	}
	if _, priced := s.policy.PriceOf(model); team.Budget != nil && !priced {
		return "price"
	}
	return ""
}

// permit answers a request that the policy does not allow, and reports whether
// it does.
func (s *Server) permit(w http.ResponseWriter, r *http.Request, team *policy.Team, model string) bool {
	reason := s.refusal(team, model)
	auditOf(r).Refused = reason
	switch reason {
	case "":
	case "price":
		s.metrics.Refused(team.Name, reason)
		writeError(w, http.StatusForbidden, "permission_error",
			fmt.Sprintf("team %q has a budget, and the model %q has no price", team.Name, model))
		return false
	default:
		s.metrics.Refused(team.Name, reason)
		writeError(w, http.StatusForbidden, "permission_error",
			fmt.Sprintf("team %q may not use the model %q", team.Name, model))
		return false
	}

	if team.Budget == nil {
		return true
	}
	spent := s.addToBudget(r, team, 0)
	if spent < team.Budget.Limit() {
		return true
	}
	auditOf(r).Refused = "budget"
	s.metrics.Refused(team.Name, "budget")
	// The status and the type that OpenAI uses for an account without credit.
	// Its clients retry a 429 unless this header says that it is of no use.
	w.Header().Set("X-Should-Retry", "false")
	writeError(w, http.StatusTooManyRequests, "insufficient_quota",
		fmt.Sprintf("team %q has spent its budget of %s for this %s, which starts again on %s",
			team.Name, team.Budget.Limit(), team.Budget.Per,
			team.Budget.Per.Ends(time.Now()).Format("2006-01-02 15:04 MST")))
	return false
}

// charge records what a request cost, in the metrics and in the budget of the
// team. A model without a price costs nothing that anybody can count.
func (s *Server) charge(r *http.Request, model string, usage provider.Usage) {
	record := auditOf(r)
	record.PromptTokens, record.CompletionTokens = usage.PromptTokens, usage.CompletionTokens
	team := s.teamOf(r)
	if team == nil {
		return
	}
	price, ok := s.policy.PriceOf(model)
	if !ok {
		return
	}
	cost := price.Cost(usage.PromptTokens, usage.CompletionTokens)
	usd := cost.Dollars()
	record.CostUSD = &usd
	s.metrics.Cost(team.Name, model, usd)
	if team.Budget != nil {
		s.addToBudget(r, team, cost)
	}
}

// addToBudget adds a cost to the budget of a team and returns what it has spent.
func (s *Server) addToBudget(r *http.Request, team *policy.Team, cost budget.Amount) budget.Amount {
	// What was spent is spent, whether or not the client is still there.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
	defer cancel()

	spent, err := s.ledger.Add(ctx, team.Name, team.Budget.Per, cost)
	if err != nil {
		s.logger.Error("the shared budget is out of reach, counting in this process",
			"error", err, "team", team.Name, "request_id", RequestIDFrom(r.Context()))
	}
	return spent
}

// Budgets reports the state of every budget, for the metrics.
func (s *Server) Budgets() []metrics.Budget {
	var out []metrics.Budget
	for name, team := range s.policy.Teams {
		if b := team.Budget; b != nil {
			out = append(out, metrics.Budget{
				Team:  name,
				Limit: b.USD,
				Spent: s.ledger.Known(name, b.Per).Dollars(),
			})
		}
	}
	return out
}

// estimate guesses the usage of an answer that ended before the vendor reported
// it. It counts a token for every three bytes, more than there are in most text,
// because leaving early must not be a way to pay less.
func estimate(req provider.ChatRequest, answered int) provider.Usage {
	const bytesPerToken = 3
	question, _ := json.Marshal(req)
	prompt, completion := len(question)/bytesPerToken, answered/bytesPerToken
	return provider.Usage{PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion}
}
