package server

import (
	"context"
	"net/http"
	"time"

	"github.com/Mampiz/llm-gateway/internal/audit"
	"github.com/Mampiz/llm-gateway/internal/provider"
)

const auditKey ctxKey = "audit"

// auditOf returns the record of a request, for whoever knows something about it.
// Without an audit log it is one that nobody reads.
func auditOf(r *http.Request) *audit.Record {
	if rec, ok := r.Context().Value(auditKey).(*audit.Record); ok {
		return rec
	}
	return &audit.Record{}
}

// audited writes a record of every request, the ones without a valid key too.
func (s *Server) audited(next http.Handler) http.Handler {
	if s.audit == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		rec := &audit.Record{Time: started.UTC(), RequestID: RequestIDFrom(r.Context()), Remote: clientIP(r)}
		status := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		finished := false
		defer func() {
			rec.Status = status.status
			if !finished && !status.committed {
				rec.Status = http.StatusInternalServerError // what the recoverer will answer
			}
			rec.DurationMS = time.Since(started).Milliseconds()
			if err := s.audit.Write(rec); err != nil {
				s.metrics.AuditFailed()
				s.logger.Error("a request is missing from the audit log", "error", err, "request_id", rec.RequestID)
			}
		}()
		next.ServeHTTP(status, r.WithContext(context.WithValue(r.Context(), auditKey, rec)))
		finished = true
	})
}

// finished records how a request that reached the providers ended.
func (s *Server) finished(r *http.Request, served provider.Served, model, outcome string, streaming bool, started time.Time) {
	s.metrics.RequestFinished(served.Provider, model, outcome, streaming, time.Since(started).Seconds())
	rec := auditOf(r)
	rec.Outcome, rec.Provider, rec.ServedModel = outcome, served.Provider, served.Model
}
