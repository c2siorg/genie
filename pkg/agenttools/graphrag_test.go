package agenttools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/agenttools"
	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/finance"
	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/graphrag"
)

func testTransactions() []finance.Transaction {
	return []finance.Transaction{
		{TransactionID: "t1", AccountID: "a1", Date: "2026-01-03", AmountCents: -45000, Currency: "INR", Description: "Dinner", Merchant: "Zomato", Category: "food:delivery"},
		{TransactionID: "t2", AccountID: "a1", Date: "2026-01-05", AmountCents: -2500000, Currency: "INR", Merchant: "Landlord", Category: "housing:rent"},
	}
}

func newTestGraph() *graphrag.Graph {
	g := graphrag.New()
	g.IngestTransactions("alice", testTransactions())
	return g
}

func runGraphTool(t *testing.T, tool agenttools.Tool, args map[string]any) string {
	t.Helper()
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// ─── GraphQuery ───────────────────────────────────────────────────────────

func TestGraphQuery_PopulatedGraph(t *testing.T) {
	got := runGraphTool(t, agenttools.GraphQuery(newTestGraph()), map[string]any{
		"seed": "merchant:Zomato", "hops": float64(2), "limit": float64(20),
	})
	want := `Found 3 relationship(s) within 2 hop(s) of merchant:Zomato

Relationships:
txn:t1 -[PAID_TO]-> merchant:Zomato
txn:t1 -[CATEGORISED_AS]-> category:food:delivery
account:a1 -[HAS_TXN]-> txn:t1

Details:
txn:t1: amount_cents=-45000, currency="INR", date="2026-01-03", description="Dinner"`
	if got != want {
		t.Errorf("got:\n%s\n\nwant:\n%s", got, want)
	}
}

func TestGraphQuery_EmptyGraph(t *testing.T) {
	got := runGraphTool(t, agenttools.GraphQuery(graphrag.New()), map[string]any{"seed": "user:alice"})
	if !strings.Contains(got, `no node found for seed "user:alice"`) {
		t.Errorf("got %q", got)
	}
}

func TestGraphQuery_NodeWithoutRelationships(t *testing.T) {
	g := graphrag.New()
	g.UpsertNode(graphrag.Node{ID: "user:alice", Kind: graphrag.KindUser})
	got := runGraphTool(t, agenttools.GraphQuery(g), map[string]any{"seed": "user:alice"})
	if got != "Found 0 relationship(s) within 2 hop(s) of user:alice" {
		t.Errorf("got %q", got)
	}
}

func TestGraphQuery_LimitKeepsNearest(t *testing.T) {
	tool := agenttools.GraphQuery(newTestGraph())
	got := runGraphTool(t, tool, map[string]any{"seed": "user:alice", "hops": 3, "limit": 2})
	if !strings.Contains(got, "Found 7 relationship(s) within 3 hop(s) of user:alice, showing the nearest 2") {
		t.Errorf("truncation not reported:\n%s", got)
	}
	if strings.Count(got, "]->") != 2 || !strings.Contains(got, "user:alice -[OWNS]-> account:a1") {
		t.Errorf("expected the 2 nearest relationships:\n%s", got)
	}
	if strings.Contains(got, "txn:t2") {
		t.Errorf("details should cover only the relationships shown:\n%s", got)
	}
}

func TestGraphQuery_CapsHopsAndLimit(t *testing.T) {
	g := graphrag.New()
	for i := range 300 {
		g.IngestTransactions("alice", []finance.Transaction{{TransactionID: fmt.Sprint(i), AccountID: "a1"}})
	}
	got := runGraphTool(t, agenttools.GraphQuery(g), map[string]any{
		"seed": "account:a1", "hops": float64(1e300), "limit": math.Inf(1),
	})
	if !strings.Contains(got, "within 4 hop(s)") {
		t.Errorf("hops not capped:\n%.200s", got)
	}
	if n := strings.Count(got, "]->"); n != 200 {
		t.Errorf("limit not capped: %d relationships", n)
	}
}

func TestGraphQuery_InvalidArgs(t *testing.T) {
	tool := agenttools.GraphQuery(newTestGraph())
	for name, args := range map[string]map[string]any{
		"missing seed":    {},
		"blank seed":      {"seed": "  "},
		"non-string seed": {"seed": float64(1)},
		"zero hops":       {"seed": "user:alice", "hops": float64(0)},
		"negative limit":  {"seed": "user:alice", "limit": float64(-1)},
		"fractional hops": {"seed": "user:alice", "hops": 1.5},
		"NaN limit":       {"seed": "user:alice", "limit": math.NaN()},
		"text hops":       {"seed": "user:alice", "hops": "two"},
	} {
		if got := runGraphTool(t, tool, args); !strings.HasPrefix(got, "error: ") {
			t.Errorf("%s: expected an error, got %q", name, got)
		}
	}
}

func TestGraphQuery_NamesCannotForgeRelationships(t *testing.T) {
	g := graphrag.New()
	g.IngestTransactions("alice", []finance.Transaction{{
		TransactionID: "t1",
		Merchant:      "x\nuser:bob -[OWNS]-> account:b1",
		Description:   "y\nuser:bob -[OWNS]-> account:b2",
	}})
	got := runGraphTool(t, agenttools.GraphQuery(g), map[string]any{"seed": "txn:t1"})
	for line := range strings.Lines(got) {
		if strings.HasPrefix(line, "user:bob") {
			t.Errorf("stored text produced its own line:\n%s", got)
		}
	}
}

func TestGraphQuery_TruncatesLongText(t *testing.T) {
	g := graphrag.New()
	g.IngestTransactions("", []finance.Transaction{{TransactionID: "t1", Description: strings.Repeat("₹", 5000)}})
	got := runGraphTool(t, agenttools.GraphQuery(g), map[string]any{"seed": "txn:t1"})
	if n := strings.Count(got, "₹"); n != 200 {
		t.Errorf("expected 200 characters of description, got %d", n)
	}
}

// ─── GraphIngest ──────────────────────────────────────────────────────────

func TestGraphIngest_QueryRoundTrip(t *testing.T) {
	asJSON, err := json.Marshal(testTransactions())
	if err != nil {
		t.Fatal(err)
	}
	var asArray any
	if err := json.Unmarshal(asJSON, &asArray); err != nil {
		t.Fatal(err)
	}
	query := map[string]any{"seed": "user:alice", "hops": float64(3)}
	want := runGraphTool(t, agenttools.GraphQuery(newTestGraph()), query)

	for name, txns := range map[string]any{
		"array":  asArray,
		"string": string(asJSON),
		"slice":  testTransactions(),
	} {
		t.Run(name, func(t *testing.T) {
			reg := agenttools.GraphRAGTools(graphrag.New())
			// The second pass checks that loading the same data again changes nothing.
			for range 2 {
				got, err := reg.Execute(context.Background(), "graph_ingest", map[string]any{"user_id": "alice", "transactions": txns})
				if err != nil || got != "ingested 2 transaction(s) into the graph" {
					t.Fatalf("ingest: %q, %v", got, err)
				}
				got, err = reg.Execute(context.Background(), "graph_query", query)
				if err != nil || got != want {
					t.Errorf("got:\n%s\n%v\n\nwant:\n%s", got, err, want)
				}
			}
		})
	}
}

func TestGraphIngest_PerTransactionUser(t *testing.T) {
	g := graphrag.New()
	got := runGraphTool(t, agenttools.GraphIngest(g), map[string]any{
		"user_id":      "alice",
		"transactions": `[{"id":"t1","user_id":"bob","account_id":"b1"},{"id":"t2","account_id":"a1"},{"id":"t3"}]`,
	})
	if !strings.Contains(got, "ingested 3 transaction(s)") || !strings.Contains(got, "1 not linked to a user") {
		t.Errorf("got %q", got)
	}
	for seed, want := range map[string]string{
		"account:b1": "user:bob -[OWNS]-> account:b1",
		"account:a1": "user:alice -[OWNS]-> account:a1",
	} {
		if got := runGraphTool(t, agenttools.GraphQuery(g), map[string]any{"seed": seed}); !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestGraphIngest_RejectsWholeBatch(t *testing.T) {
	good := `{"transaction_id":"good"}`
	for name, args := range map[string]map[string]any{
		"missing":          {},
		"empty":            {"transactions": "[]"},
		"null":             {"transactions": "null"},
		"not JSON":         {"transactions": "[" + good},
		"not an array":     {"transactions": good},
		"trailing data":    {"transactions": "[" + good + "] []"},
		"missing ID":       {"transactions": "[" + good + `,{"merchant":"Zomato"}]`},
		"null entry":       {"transactions": "[" + good + ",null]"},
		"unknown field":    {"transactions": "[" + good + `,{"id":"t2","amount":450}]`},
		"fractional cents": {"transactions": "[" + good + `,{"id":"t2","amount_cents":4.5}]`},
		"long merchant":    {"transactions": "[" + good + `,{"id":"t2","merchant":"` + strings.Repeat("x", 257) + `"}]`},
		"too many":         {"transactions": "[" + strings.Repeat(good+",", 500) + good + "]"},
		"non-string user":  {"user_id": float64(7), "transactions": "[" + good + "]"},
	} {
		g := graphrag.New()
		if got := runGraphTool(t, agenttools.GraphIngest(g), args); !strings.HasPrefix(got, "error: ") {
			t.Errorf("%s: expected an error, got %q", name, got)
		}
		if _, ok := g.Get("txn:good"); ok {
			t.Errorf("%s: rejected batch was partly ingested", name)
		}
	}
}

// ─── GraphRAGTools ────────────────────────────────────────────────────────

func TestGraphRAGTools_NilGraph(t *testing.T) {
	reg := agenttools.GraphRAGTools(nil)
	if n := len(reg.Names()); n != 2 {
		t.Fatalf("expected 2 tools, got %d", n)
	}
	for _, name := range []string{"graph_query", "graph_ingest"} {
		got, err := reg.Execute(context.Background(), name, nil)
		if err != nil || !strings.Contains(got, "graph not initialised") {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
}

// Run with -race: querying a transaction while it is ingested again must not
// read a property map that is being written.
func TestGraphRAGTools_ConcurrentQueryAndIngest(t *testing.T) {
	g := newTestGraph()
	query, ingest := agenttools.GraphQuery(g), agenttools.GraphIngest(g)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 25 {
				_, _ = ingest.Execute(context.Background(), map[string]any{"user_id": "alice", "transactions": testTransactions()})
			}
		}()
		go func() {
			defer wg.Done()
			for range 25 {
				_, _ = query.Execute(context.Background(), map[string]any{"seed": "user:alice", "hops": 4})
			}
		}()
	}
	wg.Wait()
}
