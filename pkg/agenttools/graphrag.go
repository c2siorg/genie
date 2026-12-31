// graphrag.go — GraphRAG Tools
//
// Wraps pkg/graphrag as agenttools so the agent can answer relational
// questions ("which merchants did this account pay?") by walking the entity
// graph, and load transactions into it at runtime.
//
// Usage:
//
//	graph := graphrag.New()
//	graph.IngestTransactions("alice", txns)
//	runner := &agentic.Runner{Registry: agenttools.GraphRAGTools(graph)}
package agenttools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/finance"
	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/graphrag"
)

const (
	graphNotInitialised = "error: graph not initialised"

	graphDefaultHops  = 2
	graphMaxHops      = 4
	graphDefaultLimit = 20
	graphMaxLimit     = 200

	graphMaxIngest   = 500 // transactions per graph_ingest call
	graphMaxIDLen    = 256 // bytes in a value that becomes part of a node ID
	graphMaxPropText = 200 // runes of a text property shown by graph_query
)

// GraphQuery returns a tool that walks the entity graph outwards from a seed
// node and lists the relationships it finds, nearest first.
//
// Any node in graph can be read; see GraphRAGTools before sharing one graph
// between users.
func GraphQuery(graph *graphrag.Graph) Tool {
	return &ToolDef{
		ToolName:        "graph_query",
		ToolDescription: "Explore how users, accounts, transactions, merchants and categories are connected. Use this for relational questions such as which merchants an account paid or which transactions belong to a category. Returns (node, relationship, neighbour) triples around a seed node, nearest first, plus the details of the transactions involved.",
		ToolSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"seed": map[string]any{
					"type":        "string",
					"description": "Node to start from, as kind:id. Kinds: user, account, txn, merchant, category. Case-sensitive, e.g. merchant:Zomato or category:food:delivery",
				},
				"hops": map[string]any{
					"type":        "integer",
					"description": fmt.Sprintf("How many relationships away from the seed to look (default %d, max %d)", graphDefaultHops, graphMaxHops),
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": fmt.Sprintf("Maximum number of relationships to return (default %d, max %d)", graphDefaultLimit, graphMaxLimit),
				},
			},
			"required": []string{"seed"},
		},
		Fn: func(ctx context.Context, args map[string]any) (string, error) {
			if graph == nil {
				return graphNotInitialised, nil
			}
			seed, _ := args["seed"].(string)
			if strings.TrimSpace(seed) == "" {
				return "error: seed is required", nil
			}
			hops, err := boundedInt(args, "hops", graphDefaultHops, graphMaxHops)
			if err != nil {
				return fmt.Sprintf("error: %v", err), nil
			}
			limit, err := boundedInt(args, "limit", graphDefaultLimit, graphMaxLimit)
			if err != nil {
				return fmt.Sprintf("error: %v", err), nil
			}
			if _, ok := graph.Get(seed); !ok {
				return fmt.Sprintf("no node found for seed %q (expected kind:id, e.g. user:alice, merchant:Zomato)", seed), nil
			}
			return formatSubgraph(seed, hops, limit, graph.Neighborhood(seed, hops)), nil
		},
	}
}

// formatSubgraph renders sub as one triple per line, then the properties of
// the nodes those triples mention.
func formatSubgraph(seed string, hops, limit int, sub graphrag.Subgraph) string {
	// Neighborhood reports an edge once from each end, and ingesting the same
	// account again adds its edges again.
	seen := make(map[graphrag.Edge]bool, len(sub.Edges))
	var edges []graphrag.Edge
	for _, e := range sub.Edges {
		if !seen[e] {
			seen[e] = true
			edges = append(edges, e)
		}
	}
	total := len(edges)
	edges = edges[:min(total, limit)]

	var sb strings.Builder
	fmt.Fprintf(&sb, "Found %d relationship(s) within %d hop(s) of %s", total, hops, graphID(seed))
	if len(edges) < total {
		fmt.Fprintf(&sb, ", showing the nearest %d", len(edges))
	}
	sb.WriteString("\n")

	ids := []string{seed}
	if total > 0 {
		sb.WriteString("\nRelationships:\n")
	}
	for _, e := range edges {
		fmt.Fprintf(&sb, "%s -[%s]-> %s\n", graphID(e.From), e.Kind, graphID(e.To))
		ids = append(ids, e.From, e.To)
	}

	props := make(map[string]map[string]any, len(sub.Nodes))
	for _, n := range sub.Nodes {
		props[n.ID] = n.Props
	}
	header := "\nDetails:\n"
	for _, id := range ids {
		if text := formatProps(props[id]); text != "" {
			fmt.Fprintf(&sb, "%s%s: %s\n", header, graphID(id), text)
			header = ""
		}
		delete(props, id)
	}
	return strings.TrimSpace(sb.String())
}

// graphID quotes IDs that could be mistaken for the surrounding output, such
// as a merchant name containing a newline or an arrow.
func graphID(id string) string {
	if q := strconv.Quote(id); q != `"`+id+`"` || strings.Contains(id, "]->") {
		return q
	}
	return id
}

func formatProps(props map[string]any) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(props)) {
		v := props[k]
		if s, ok := v.(string); ok {
			if s == "" {
				continue
			}
			if r := []rune(s); len(r) > graphMaxPropText {
				s = string(r[:graphMaxPropText]) + "…"
			}
			v = strconv.Quote(s)
		}
		parts = append(parts, fmt.Sprintf("%s=%v", k, v))
	}
	return strings.Join(parts, ", ")
}

// boundedInt reads an optional whole number of at least 1, capped at upper.
func boundedInt(args map[string]any, key string, def, upper int) (int, error) {
	var f float64
	switch n := args[key].(type) {
	case nil:
		return def, nil
	case float64:
		f = n
	case int:
		f = float64(n)
	default:
		return 0, fmt.Errorf("%s must be a whole number", key)
	}
	if f != math.Trunc(f) || f < 1 { // NaN fails the first test
		return 0, fmt.Errorf("%s must be a whole number of at least 1", key)
	}
	// Cap before converting: a float beyond the int range has no defined int value.
	return int(min(f, float64(upper))), nil
}

// graphTransaction is a finance.Transaction plus the fields a caller may use
// to say who owns it. ID is accepted as a short form of transaction_id.
type graphTransaction struct {
	finance.Transaction
	ID     string `json:"id"`
	UserID string `json:"user_id"`
}

// GraphIngest returns a tool that loads transactions into the entity graph.
// The batch is validated first, so a rejected call leaves the graph unchanged.
func GraphIngest(graph *graphrag.Graph) Tool {
	return &ToolDef{
		ToolName:        "graph_ingest",
		ToolDescription: "Load financial transactions into the entity graph so graph_query can find them. Use this when the user provides transaction data. Loading the same transaction again updates it.",
		ToolSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"user_id": map[string]any{
					"type":        "string",
					"description": "Owner of the transactions that do not carry their own user_id",
				},
				"transactions": map[string]any{
					"type":        "array",
					"description": fmt.Sprintf("Transactions to load (max %d per call)", graphMaxIngest),
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"transaction_id": map[string]any{"type": "string", "description": "Unique transaction ID"},
							"user_id":        map[string]any{"type": "string", "description": "Owner of the account"},
							"account_id":     map[string]any{"type": "string", "description": "Account the transaction belongs to; needed to link it to its user"},
							"date":           map[string]any{"type": "string", "description": "YYYY-MM-DD"},
							"amount_cents":   map[string]any{"type": "integer", "description": "Amount in minor units; negative for money out"},
							"currency":       map[string]any{"type": "string", "description": "e.g. INR"},
							"description":    map[string]any{"type": "string"},
							"merchant":       map[string]any{"type": "string"},
							"category":       map[string]any{"type": "string"},
							"direction":      map[string]any{"type": "string", "enum": []string{"credit", "debit"}},
						},
						"required": []string{"transaction_id"},
					},
				},
			},
			"required": []string{"transactions"},
		},
		Fn: func(ctx context.Context, args map[string]any) (string, error) {
			if graph == nil {
				return graphNotInitialised, nil
			}
			txns, err := parseGraphTransactions(args)
			if err != nil {
				return fmt.Sprintf("error: %v", err), nil
			}

			unlinked := 0
			for _, t := range txns {
				if t.UserID == "" || t.AccountID == "" {
					unlinked++
				}
				graph.IngestTransactions(t.UserID, []finance.Transaction{t.Transaction})
			}
			result := fmt.Sprintf("ingested %d transaction(s) into the graph", len(txns))
			if unlinked > 0 {
				result += fmt.Sprintf("; %d not linked to a user because user_id or account_id is missing", unlinked)
			}
			return result, nil
		},
	}
}

// parseGraphTransactions decodes and validates the graph_ingest arguments.
// transactions may be a JSON array or a string holding one.
func parseGraphTransactions(args map[string]any) ([]graphTransaction, error) {
	defaultUser := ""
	if v := args["user_id"]; v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("user_id must be a string")
		}
		defaultUser = s
	}

	var raw []byte
	switch v := args["transactions"].(type) {
	case nil:
		return nil, errors.New("transactions is required")
	case string:
		raw = []byte(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("transactions: %w", err)
		}
		raw = b
	}

	var txns []graphTransaction
	dec := json.NewDecoder(bytes.NewReader(raw))
	// A misspelt field such as "amount" would otherwise be stored as zero.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&txns); err != nil {
		return nil, fmt.Errorf("transactions must be a JSON array of transactions: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("transactions has unexpected data after the JSON array")
	}
	if len(txns) == 0 {
		return nil, errors.New("transactions is empty")
	}
	if len(txns) > graphMaxIngest {
		return nil, fmt.Errorf("too many transactions: %d (max %d per call)", len(txns), graphMaxIngest)
	}

	for i := range txns {
		t := &txns[i]
		if t.TransactionID == "" {
			t.TransactionID = t.ID
		}
		if t.UserID == "" {
			t.UserID = defaultUser
		}
		if strings.TrimSpace(t.TransactionID) == "" {
			return nil, fmt.Errorf("transactions[%d]: transaction_id is required", i)
		}
		for _, f := range []struct{ name, value string }{
			{"transaction_id", t.TransactionID},
			{"user_id", t.UserID},
			{"account_id", t.AccountID},
			{"merchant", t.Merchant},
			{"category", t.Category},
		} {
			if len(f.value) > graphMaxIDLen {
				return nil, fmt.Errorf("transactions[%d]: %s is longer than %d bytes", i, f.name, graphMaxIDLen)
			}
		}
	}
	return txns, nil
}

// GraphRAGTools returns a Registry pre-loaded with graph_query and
// graph_ingest, both backed by the given graph.
//
// The graph has no notion of tenancy: the model picks the seed and the
// user_id, and users who paid the same merchant are connected through it.
// Give each user their own Graph unless every caller may read all of it.
func GraphRAGTools(graph *graphrag.Graph) *Registry {
	r := NewRegistry()
	r.Register(GraphQuery(graph))
	r.Register(GraphIngest(graph))
	return r
}
