package opa

import (
	"context"
	"slices"
	"time"

	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/governance"
	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/protocol"
	"github.com/open-policy-agent/opa/ast"
	"github.com/open-policy-agent/opa/rego"
	"github.com/open-policy-agent/opa/topdown"
)

// Rules lists the unique rule paths in each loaded module.
func (e *Engine) Rules() map[string][]string {
	modules := make(map[string][]string)
	for name, mod := range e.msgQuery.Modules() {
		paths := make([]string, 0, len(mod.Rules))
		for _, rule := range mod.Rules {
			paths = append(paths, rule.Ref().String())
		}
		slices.Sort(paths)
		modules[name] = slices.Compact(paths)
	}
	return modules
}

type Clause struct {
	Rule    string              `json:"rule"`
	Module  string              `json:"module"`
	Line    int                 `json:"line"`
	Result  governance.Decision `json:"result"`
	Reasons []string            `json:"reasons,omitempty"`
}

type DebugResult struct {
	Decision         governance.Decision `json:"decision"`
	DenyReasons      []string            `json:"deny_reasons"`
	Clauses          []Clause            `json:"clauses_evaluated"`
	EvaluationTimeMS float64             `json:"evaluation_time_ms"`
}

// Debug traces the active message policy without exposing the input or local bindings.
func (e *Engine) Debug(ctx context.Context, msg protocol.Message) (DebugResult, error) {
	trace := &clauseTrace{byQuery: make(map[uint64]int), clauses: []Clause{}}
	start := time.Now()
	rs, err := e.msgQuery.Eval(ctx, rego.EvalInput(messageToInput(msg)), rego.EvalQueryTracer(trace))
	if err != nil {
		return DebugResult{}, err
	}
	allow, reasons := parseResult(rs)
	decision := governance.DecisionDeny
	if allow {
		decision = governance.DecisionAllow
	}
	return DebugResult{
		Decision:         decision,
		DenyReasons:      append([]string{}, reasons...),
		Clauses:          trace.clauses,
		EvaluationTimeMS: float64(time.Since(start)) / float64(time.Millisecond),
	}, nil
}

type clauseTrace struct {
	byQuery map[uint64]int
	clauses []Clause
}

func (*clauseTrace) Enabled() bool               { return true }
func (*clauseTrace) Config() topdown.TraceConfig { return topdown.TraceConfig{} }

func (t *clauseTrace) TraceEvent(event topdown.Event) {
	rule, ok := event.Node.(*ast.Rule)
	if !ok || rule.Head.Name != "deny_reasons" || rule.Head.Key == nil {
		return
	}
	// Each entered clause can emit zero or more reasons as OPA backtracks.
	switch event.Op {
	case topdown.EnterOp:
		t.byQuery[event.QueryID] = len(t.clauses)
		t.clauses = append(t.clauses, Clause{
			Rule:   rule.Ref().String(),
			Module: rule.Location.File,
			Line:   rule.Location.Row,
			Result: governance.DecisionAllow,
		})
	case topdown.ExitOp:
		i, ok := t.byQuery[event.QueryID]
		if !ok {
			return
		}
		c := &t.clauses[i]
		c.Result = governance.DecisionDeny
		if reason, ok := event.Plug(rule.Head.Key).Value.(ast.String); ok {
			c.Reasons = append(c.Reasons, string(reason))
		}
	}
}
