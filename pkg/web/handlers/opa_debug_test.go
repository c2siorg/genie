package handlers_test

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/auth"
	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/opa"
	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/web"
	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/web/handlers"
)

func TestOPADebug(t *testing.T) {
	engine, err := opa.New(t.Context(), opa.DefaultPolicyConfig(), map[string]string{
		"test.rego": `package genie.authz
default allow := false
allow if count(deny_reasons) == 0
deny_reasons contains reason if {
	count(input.message.content) > 5
	reason := sprintf("too long: %s", [input.message.type])
}
deny_reasons contains "missing sender" if count(input.message.from) == 0`,
	})
	if err != nil {
		t.Fatal(err)
	}
	d := web.Deps{Health: &handlers.Health{}, Logger: slog.New(slog.DiscardHandler)}
	d.Issuer = auth.NewIssuer([]byte("01234567890123456789012345678901"), "test", []string{"test"}, time.Hour)
	d.OPAHandler = &handlers.OPAHandler{Engine: engine}
	router := web.NewRouter(d)
	request := func(method, path, body string, role auth.Role, status int, dst any) {
		t.Helper()
		req := httptest.NewRequest(method, "/v1/governance/opa/"+path, strings.NewReader(body))
		if role != "" {
			token, _, err := d.Issuer.Issue("test", "test@example.org", []auth.Role{role})
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s: got %d, want %d: %s", path, w.Code, status, w.Body)
		}
		if dst != nil {
			if err := json.NewDecoder(w.Body).Decode(dst); err != nil {
				t.Fatal(err)
			}
		}
	}

	for path, method := range map[string]string{"debug": "POST", "rules": "GET"} {
		request(method, path, "", "", 401, nil)
		request(method, path, "", auth.RoleUser, 403, nil)
	}
	request("POST", "debug", "{", auth.RoleAdmin, 400, nil)
	var rules map[string][]string
	request("GET", "rules", "", auth.RoleAdmin, 200, &rules)
	if !slices.Equal(rules["test.rego"], []string{"data.genie.authz.allow", "data.genie.authz.deny_reasons"}) {
		t.Fatalf("unexpected rules: %v", rules)
	}

	const sample = `{"message":{"id":"sample","from":"agent","type":"loan","content":"long text"}}`
	var denied, allowed, evaluated opa.DebugResult
	request("POST", "evaluate", sample, auth.RoleAdmin, 200, &evaluated)
	request("POST", "debug", sample, auth.RoleAdmin, 200, &denied)
	if evaluated.Decision != denied.Decision || !slices.Equal(evaluated.DenyReasons, denied.DenyReasons) {
		t.Fatalf("debug disagrees with evaluate: %+v vs %+v", denied, evaluated)
	}
	if denied.Decision != "deny" || !slices.Equal(denied.DenyReasons, []string{"too long: loan"}) || len(denied.Clauses) != 2 {
		t.Fatalf("unexpected denial: %+v", denied)
	}
	want := []opa.Clause{
		{Rule: "data.genie.authz.deny_reasons", Module: "test.rego", Line: 4, Result: "deny", Reasons: denied.DenyReasons},
		{Rule: "data.genie.authz.deny_reasons", Module: "test.rego", Line: 8, Result: "allow"},
	}
	slices.SortFunc(denied.Clauses, func(a, b opa.Clause) int { return a.Line - b.Line })
	if !reflect.DeepEqual(denied.Clauses, want) {
		t.Fatalf("unexpected clauses: %+v", denied.Clauses)
	}

	request("POST", "debug", `{"message":{"from":"agent"}}`, auth.RoleAdmin, 200, &allowed)
	if allowed.Decision != "allow" || len(allowed.DenyReasons) != 0 {
		t.Fatalf("unexpected approval: %+v", allowed)
	}
}
