package agentic_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/agentic"
	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/agenttools"
	"github.com/PratikDhanave/multi-agent-reference-architecture-go/pkg/hitl"
)

// ─── helpers ──────────────────────────────────────────────────────────────

// streamServer answers LLM call n with bodies[n] verbatim and records requests.
type streamServer struct {
	*httptest.Server
	requests []map[string]any
}

func newStreamServer(t *testing.T, bodies ...string) *streamServer {
	t.Helper()
	s := &streamServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.requests = append(s.requests, req)
		if len(s.requests) > len(bodies) {
			http.Error(w, "unexpected LLM call", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, bodies[len(s.requests)-1])
	}))
	t.Cleanup(s.Close)
	return s
}

func streamRunner(url string) *agentic.Runner {
	return &agentic.Runner{Config: agentic.Config{BaseURL: url, Model: "test-model", MaxSteps: 5}}
}

func textChunk(text string) string {
	b, _ := json.Marshal(text)
	return fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":null}]}\n\n", b)
}

func finishChunk(reason string) string {
	return fmt.Sprintf("data: {\"choices\":[{\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", reason)
}

func toolChunk(deltas string) string {
	return fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":null,\"tool_calls\":[%s]},\"finish_reason\":null}]}\n\n", deltas)
}

// collect drains both channels, failing if either does not close.
func collect(t *testing.T, tokens <-chan string, errs <-chan error) ([]string, []error) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	var toks []string
	var errList []error
	for tokens != nil || errs != nil {
		select {
		case tok, ok := <-tokens:
			if !ok {
				tokens = nil
				continue
			}
			toks = append(toks, tok)
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			errList = append(errList, err)
		case <-timeout:
			t.Fatal("RunStream channels did not close")
		}
	}
	return toks, errList
}

func streamGoroutineAlive() bool {
	buf := make([]byte, 1<<20)
	return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "RunStream.func")
}

func waitNoStreamGoroutine(t *testing.T) {
	t.Helper()
	for range 500 {
		if !streamGoroutineAlive() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("RunStream goroutine leaked")
}

// recordingTool registers a tool that logs the "v" argument of each call.
func recordingTool(calls *[]string) *agenttools.Registry {
	reg := agenttools.NewRegistry()
	for _, name := range []string{"alpha", "beta"} {
		reg.Register(&agenttools.ToolDef{
			ToolName: name, ToolDescription: name,
			ToolSchema: map[string]any{"type": "object", "properties": map[string]any{}},
			Fn: func(_ context.Context, args map[string]any) (string, error) {
				*calls = append(*calls, fmt.Sprintf("%s:%v", name, args["v"]))
				return name + " result", nil
			},
		})
	}
	return reg
}

// ─── RunStream tests ──────────────────────────────────────────────────────

func TestRunner_Stream_DeliversTokensAsTheyArrive(t *testing.T) {
	gotFirst := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, textChunk("Hello"))
		w.(http.Flusher).Flush()
		select {
		case <-gotFirst:
		case <-time.After(5 * time.Second):
			return // truncated: the test then sees an error
		}
		_, _ = io.WriteString(w, textChunk(" world")+finishChunk("stop"))
	}))
	defer srv.Close()

	r := streamRunner(srv.URL)
	var onToken []string
	var complete string
	r.Callbacks.OnToken = func(tok string) { onToken = append(onToken, tok) }
	r.Callbacks.OnComplete = func(text string) { complete = text }

	tokens, errs := r.RunStream(context.Background(), "hi", nil)
	first := <-tokens
	close(gotFirst)
	rest, errList := collect(t, tokens, errs)

	if len(errList) != 0 {
		t.Fatalf("unexpected errors: %v", errList)
	}
	want := []string{"Hello", " world"}
	if got := append([]string{first}, rest...); !reflect.DeepEqual(got, want) {
		t.Errorf("tokens = %q, want %q", got, want)
	}
	if !reflect.DeepEqual(onToken, want) {
		t.Errorf("OnToken calls = %q, want %q", onToken, want)
	}
	if complete != "Hello world" {
		t.Errorf("OnComplete = %q", complete)
	}
	waitNoStreamGoroutine(t)
}

func TestRunner_Stream_WireFormat(t *testing.T) {
	long := strings.Repeat("x", 300*1024)
	normal := textChunk("a") + textChunk("b") + finishChunk("stop")
	cases := map[string]struct {
		body string
		want []string
	}{
		"plain":                     {normal, []string{"a", "b"}},
		"crlf":                      {strings.ReplaceAll(normal, "\n", "\r\n"), []string{"a", "b"}},
		"no blank lines":            {strings.ReplaceAll(normal, "\n\n", "\n"), []string{"a", "b"}},
		"no space after colon":      {strings.ReplaceAll(normal, "data: ", "data:"), []string{"a", "b"}},
		"comments and other fields": {": ping\n\nevent: message\nid: 1\nretry: 5\n" + normal, []string{"a", "b"}},
		"missing [DONE]":            {strings.Replace(normal, "data: [DONE]\n\n", "", 1), []string{"a", "b"}},
		"no newline at the end":     {strings.TrimSuffix(strings.Replace(normal, "data: [DONE]\n\n", "", 1), "\n\n"), []string{"a", "b"}},
		"[DONE], no finish_reason":  {textChunk("a") + "data: [DONE]\n\n", []string{"a"}},
		"finish_reason with text":   {`data: {"choices":[{"delta":{"content":"a"},"finish_reason":"stop"}]}` + "\n\n", []string{"a"}},
		"usage-only chunk":          {textChunk("a") + "data: {\"choices\":[],\"usage\":{}}\n\n" + finishChunk("stop"), []string{"a"}},
		"text after finish_reason":  {textChunk("a") + finishChunk("stop") + textChunk("late"), []string{"a"}},
		"multi-byte text":           {textChunk("₹१") + finishChunk("stop"), []string{"₹१"}},
		"300 KiB line":              {textChunk(long) + finishChunk("stop"), []string{long}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newStreamServer(t, tc.body)
			toks, errList := runStream(t, streamRunner(srv.URL))
			if len(errList) != 0 {
				t.Fatalf("unexpected errors: %v", errList)
			}
			if !reflect.DeepEqual(toks, tc.want) {
				t.Errorf("got %d tokens %.80q, want %.80q", len(toks), toks, tc.want)
			}
		})
	}
}

func runStream(t *testing.T, r *agentic.Runner) ([]string, []error) {
	t.Helper()
	tokens, errs := r.RunStream(context.Background(), "hi", nil)
	return collect(t, tokens, errs)
}

func TestRunner_Stream_EventsSplitAcrossReads(t *testing.T) {
	body := strings.ReplaceAll(textChunk("₹")+textChunk("b")+finishChunk("stop"), "\n", "\r\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for i := range len(body) {
			_, _ = io.WriteString(w, body[i:i+1])
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()

	toks, errList := runStream(t, streamRunner(srv.URL))
	if len(errList) != 0 || !reflect.DeepEqual(toks, []string{"₹", "b"}) {
		t.Errorf("tokens = %q, errors = %v", toks, errList)
	}
}

func TestRunner_Stream_UpstreamFailures(t *testing.T) {
	call := toolChunk(`{"index":0,"id":"c1","function":{"name":"alpha","arguments":"{\"v\":1}"}}`)
	var many strings.Builder
	for i := range 200 {
		many.WriteString(toolChunk(fmt.Sprintf(`{"index":%d,"id":"c%d","function":{"name":"alpha"}}`, i, i)))
	}
	cases := map[string]struct {
		body string
		toks int
		want string
	}{
		"error object mid-stream":      {textChunk("a") + `data: {"error":{"message":"model crashed"}}` + "\n\n", 1, "model crashed"},
		"connection ends early":        {textChunk("a"), 1, "unexpected EOF"},
		"tool call cut off":            {call, 0, "unexpected EOF"},
		"malformed JSON":               {textChunk("a") + "data: {oops\n\n", 1, "decode"},
		"no choices":                   {"data: [DONE]\n\n", 0, "no choices"},
		"not a stream":                 {`{"choices":[]}`, 0, "unexpected EOF"},
		"line over the limit":          {textChunk(strings.Repeat("x", 1<<20)), 0, "line longer than"},
		"endless line without newline": {strings.Repeat("x", 3<<20), 0, "line longer than"},
		"too many tool calls":          {many.String() + finishChunk("tool_calls"), 0, "too large"},
		"too much tool-call argument":  {strings.Repeat(toolChunk(fmt.Sprintf(`{"index":0,"function":{"arguments":%q}}`, strings.Repeat("x", 900<<10))), 5), 0, "too large"},
		"too much text, every line ok": {strings.Repeat(textChunk(strings.Repeat("x", 900<<10)), 5), 4, "too large"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newStreamServer(t, tc.body)
			r := streamRunner(srv.URL)
			var calls []string
			r.Registry = recordingTool(&calls)
			r.Callbacks.OnComplete = func(string) { t.Error("OnComplete called for a failed stream") }

			toks, errList := runStream(t, r)
			if len(errList) != 1 || !strings.Contains(errList[0].Error(), tc.want) {
				t.Fatalf("errors = %.200v, want one containing %q", errList, tc.want)
			}
			if len(toks) != tc.toks {
				t.Errorf("got %d tokens, want %d", len(toks), tc.toks)
			}
			if len(calls) != 0 {
				t.Errorf("tools ran on a broken stream: %v", calls)
			}
		})
	}
	waitNoStreamGoroutine(t)
}

func TestRunner_Stream_HTTPErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "model not found", http.StatusNotFound)
	}))
	defer srv.Close()

	toks, errList := runStream(t, streamRunner(srv.URL))
	if len(toks) != 0 || len(errList) != 1 || !strings.Contains(errList[0].Error(), "LLM http 404: model not found") {
		t.Errorf("tokens = %q, errors = %v", toks, errList)
	}
}

func TestRunner_Stream_ToolCallDeltas(t *testing.T) {
	cases := map[string]string{
		"interleaved indexes": toolChunk(`{"index":0,"id":"c1","type":"function","function":{"name":"alpha","arguments":""}}`) +
			toolChunk(`{"index":1,"id":"c2","type":"function","function":{"name":"beta","arguments":""}}`) +
			toolChunk(`{"index":1,"function":{"arguments":"{\"v\""}}`) +
			toolChunk(`{"index":0,"function":{"arguments":"{\"v\":"}}`) +
			toolChunk(`{"index":0,"function":{"arguments":"1}"}},{"index":1,"function":{"arguments":":2}"}}`),
		"id and name repeated in every delta": toolChunk(`{"index":0,"id":"c1","function":{"name":"alpha","arguments":"{\"v\":"}}`) +
			toolChunk(`{"index":0,"id":"c1","function":{"name":"alpha","arguments":"1}"}}`) +
			toolChunk(`{"index":1,"id":"c2","function":{"name":"beta","arguments":"{\"v\":2}"}}`),
		"index 0 for every call": toolChunk(`{"index":0,"id":"c1","function":{"name":"alpha","arguments":"{\"v\":1}"}}`) +
			toolChunk(`{"index":0,"id":"c2","function":{"name":"beta","arguments":"{\"v\":2}"}}`),
		"no index": toolChunk(`{"id":"c1","function":{"name":"alpha","arguments":"{\"v\":"}}`) +
			toolChunk(`{"function":{"arguments":"1}"}}`) +
			toolChunk(`{"id":"c2","function":{"name":"beta","arguments":"{\"v\":2}"}}`),
	}
	for name, deltas := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newStreamServer(t,
				textChunk("Checking. ")+deltas+finishChunk("tool_calls"),
				textChunk("Done")+finishChunk("stop"))
			r := streamRunner(srv.URL)
			var calls []string
			var complete string
			r.Registry = recordingTool(&calls)
			r.Callbacks.OnComplete = func(text string) { complete = text }

			toks, errList := runStream(t, r)
			if len(errList) != 0 {
				t.Fatalf("unexpected errors: %v", errList)
			}
			if want := []string{"alpha:1", "beta:2"}; !reflect.DeepEqual(calls, want) {
				t.Errorf("tool calls = %v, want %v", calls, want)
			}
			if want := []string{"Checking. ", "Done"}; !reflect.DeepEqual(toks, want) {
				t.Errorf("tokens = %q, want %q", toks, want)
			}
			if complete != "Done" {
				t.Errorf("OnComplete = %q, want the final answer only", complete)
			}

			// The second request replays the reassembled calls with their results.
			msgs := srv.requests[1]["messages"].([]any)
			var got []string
			for _, m := range msgs[len(msgs)-3:] {
				msg := m.(map[string]any)
				if tcs, ok := msg["tool_calls"].([]any); ok {
					for _, tc := range tcs {
						fn := tc.(map[string]any)["function"].(map[string]any)
						got = append(got, fmt.Sprint(tc.(map[string]any)["id"], fn["name"], fn["arguments"]))
					}
					continue
				}
				got = append(got, fmt.Sprint(msg["tool_call_id"], msg["content"]))
			}
			want := []string{`c1alpha{"v":1}`, `c2beta{"v":2}`, "c1alpha result", "c2beta result"}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("replayed messages = %q, want %q", got, want)
			}
		})
	}
}

type denyAll struct{}

func (denyAll) RequestApproval(context.Context, hitl.ApprovalRequest) (bool, error) {
	return false, nil
}

func TestRunner_Stream_HITLDenialBlocksTool(t *testing.T) {
	srv := newStreamServer(t, toolChunk(`{"index":0,"id":"c1","function":{"name":"alpha","arguments":"{}"}}`)+finishChunk("tool_calls"))
	r := streamRunner(srv.URL)
	var calls []string
	r.Registry = recordingTool(&calls)
	r.Approver = denyAll{}

	toks, errList := runStream(t, r)
	if len(errList) != 0 || len(calls) != 0 {
		t.Errorf("errors = %v, tool calls = %v; want none", errList, calls)
	}
	if want := []string{"action denied by HITL approval"}; !reflect.DeepEqual(toks, want) {
		t.Errorf("tokens = %q, want %q", toks, want)
	}
}

func TestRunner_Stream_ReflexionDeliversRefinedAnswer(t *testing.T) {
	plain := func(text string) string {
		return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, text)
	}
	srv := newStreamServer(t, textChunk("draft")+finishChunk("stop"), plain("too short"), plain("better"))
	r := streamRunner(srv.URL)
	r.Reflexion = &agentic.ReflexionConfig{MaxRetries: 1}

	toks, errList := runStream(t, r)
	if len(errList) != 0 {
		t.Fatalf("unexpected errors: %v", errList)
	}
	if got, want := strings.Join(toks, ""), "draft\n[reflexion refined answer]\nbetter"; got != want {
		t.Errorf("streamed %q, want %q", got, want)
	}
}

// An endless upstream: only cancellation can end the stream.
func endlessServer(t *testing.T) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	gone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(gone)
		for r.Context().Err() == nil {
			if _, err := io.WriteString(w, textChunk("x")); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv, gone
}

func TestRunner_Stream_CancelMidStream(t *testing.T) {
	srv, gone := endlessServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r := streamRunner(srv.URL)
	r.Callbacks.OnComplete = func(string) { t.Error("OnComplete called for a cancelled stream") }
	tokens, errs := r.RunStream(ctx, "hi", nil)
	<-tokens
	cancel()

	_, errList := collect(t, tokens, errs)
	if len(errList) != 1 || !errors.Is(errList[0], context.Canceled) {
		t.Errorf("errors = %v, want one context.Canceled", errList)
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("upstream request still open after cancel")
	}
	waitNoStreamGoroutine(t)
}

func TestRunner_Stream_CancelWhileUpstreamIsSilent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, textChunk("a"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	tokens, errs := streamRunner(srv.URL).RunStream(ctx, "hi", nil)
	_, errList := collect(t, tokens, errs)
	if len(errList) != 1 || !errors.Is(errList[0], context.DeadlineExceeded) {
		t.Errorf("errors = %v, want one context.DeadlineExceeded", errList)
	}
}

func TestRunner_Stream_AbandonedConsumerDoesNotLeak(t *testing.T) {
	srv, gone := endlessServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tokens, _ := streamRunner(srv.URL).RunStream(ctx, "hi", nil)
	<-tokens
	if !streamGoroutineAlive() {
		t.Fatal("goroutine not found while blocked, so the leak check proves nothing")
	}
	// Neither channel is read again; cancelling alone must free the goroutine.
	cancel()
	waitNoStreamGoroutine(t)
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("upstream request still open after cancel")
	}
}

func TestRunner_Stream_RunStaysBuffered(t *testing.T) {
	reply := `{"choices":[{"message":{"role":"assistant","content":"hello there"},"finish_reason":"stop"}]}`
	srv := newStreamServer(t, reply, textChunk("a")+finishChunk("stop"), reply)
	r := streamRunner(srv.URL)
	var onToken []string
	r.Callbacks.OnToken = func(tok string) { onToken = append(onToken, tok) }

	run := func() {
		if text, _, err := r.Run(context.Background(), "hi", nil); err != nil || text != "hello there" {
			t.Fatalf("Run = %q, %v", text, err)
		}
	}
	run()
	runStream(t, r)
	run() // RunStream must not leave the Runner in streaming mode

	if want := []string{"hello there", "a", "hello there"}; !reflect.DeepEqual(onToken, want) {
		t.Errorf("OnToken calls = %q, want %q", onToken, want)
	}
	for i, want := range []any{nil, true, nil} {
		if got := srv.requests[i]["stream"]; got != want {
			t.Errorf("request %d: stream = %v, want %v", i, got, want)
		}
	}
}
