package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/manuelgilm/mlflow-go"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// runFixture is a minimal runs/get payload: one metric, one param, one user tag
// and one system tag that Summarise must drop.
const runFixture = `{"run":{
	"info":{"run_id":"abc","run_name":"probe","experiment_id":"1",
	        "status":"FINISHED","start_time":1700000000000,"end_time":1700000004000},
	"data":{
		"metrics":[{"key":"auc","value":0.91,"timestamp":1700000003000,"step":4}],
		"params":[{"key":"lr","value":"0.01"}],
		"tags":[{"key":"mlflow.user","value":"u"},
		        {"key":"mlflow.source.git.commit","value":"deadbeef"},
		        {"key":"team","value":"ml"}]}}}`

// newSession wires a real server to a real client over an in-memory transport,
// backed by a fake MLflow. Tests then assert what a client actually receives on
// the wire, not what the handler returns in memory.
func newSession(t *testing.T, mlflowHandler http.HandlerFunc) *mcp.ClientSession {
	t.Helper()

	mlflowSrv := httptest.NewServer(mlflowHandler)
	t.Cleanup(mlflowSrv.Close)

	return newSessionForURL(t, mlflowSrv.URL)
}

// newSessionForURL is newSession for a tracking server the test has already
// built — notably one that is already closed, to exercise transport failures.
func newSessionForURL(t *testing.T, baseURL string) *mcp.ClientSession {
	t.Helper()

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	mlflowClient, err := mlflow.New(mlflow.WithTrackingURI(baseURL))
	if err != nil {
		t.Fatalf("new mlflow client: %v", err)
	}
	handlers := New(mlflowClient)
	handlers.RegisterTools(srv)
	handlers.RegisterResources(srv)
	handlers.RegisterPrompts(srv)

	cTransport, sTransport := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), sTransport, nil)
	if err != nil {
		t.Fatalf("connecting server: %v", err)
	}
	t.Cleanup(func() { ss.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), cTransport, nil)
	if err != nil {
		t.Fatalf("connecting client: %v", err)
	}
	t.Cleanup(func() { cs.Close() })

	return cs
}

func TestReadRun(t *testing.T) {
	var gotPath, gotRunID string
	cs := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotRunID = r.URL.Path, r.URL.Query().Get("run_id")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, runFixture)
	})

	const uri = "mlflow://runs/abc"
	res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}

	if gotPath != "/api/2.0/mlflow/runs/get" || gotRunID != "abc" {
		t.Errorf("upstream call = %s?run_id=%s, want runs/get with run_id=abc", gotPath, gotRunID)
	}
	if res.CacheScope != "private" {
		t.Errorf("CacheScope = %q, want %q (runs are per-server/per-user)", res.CacheScope, "private")
	}
	if len(res.Contents) != 1 {
		t.Fatalf("got %d contents, want 1", len(res.Contents))
	}

	c := res.Contents[0]
	if c.URI != uri {
		t.Errorf("content URI = %q, want %q", c.URI, uri)
	}
	if c.MIMEType != "application/json" {
		t.Errorf("content MIMEType = %q, want application/json", c.MIMEType)
	}

	// Assert the literal payload rather than json.Marshal(Summarise(...)):
	// comparing against Summarise would let a bug in Summarise pass its own test.
	const want = `{"run_id":"abc","run_name":"probe","experiment_id":"1",` +
		`"status":"FINISHED","started_at":"2023-11-14T22:13:20Z","duration_seconds":4,` +
		`"params":{"lr":"0.01"},"metrics":{"auc":{"value":0.91,"step":4}},` +
		`"tags":{"mlflow.user":"u","team":"ml"}}`
	if c.Text != want {
		t.Errorf("content text:\n got %s\nwant %s", c.Text, want)
	}
}

func TestReadExperiments(t *testing.T) {
	var gotMethod, gotPath string
	cs := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		io.WriteString(w, `{"experiments":[
			{"experiment_id":"0","name":"Default","lifecycle_stage":"active",
			 "workspace":"default"}],"next_page_token":""}`)
	})

	const uri = "mlflow://experiments"
	res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}

	if gotMethod != http.MethodGet || gotPath != "/api/2.0/mlflow/experiments/search" {
		t.Errorf("upstream = %s %s, want GET experiments/search", gotMethod, gotPath)
	}
	if res.CacheScope != "private" {
		t.Errorf("CacheScope = %q, want private", res.CacheScope)
	}
	c := res.Contents[0]
	if c.URI != uri || c.MIMEType != "application/json" {
		t.Errorf("content = uri %q mime %q", c.URI, c.MIMEType)
	}

	// "workspace" must not leak into the resource: §7.1 defines the contents as
	// id, name and lifecycle stage.
	const want = `{"experiments":[{"experiment_id":"0","name":"Default","lifecycle_stage":"active"}]}`
	if c.Text != want {
		t.Errorf("contents:\n got %s\nwant %s", c.Text, want)
	}
}

func TestReadExperimentsEmpty(t *testing.T) {
	cs := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{}`)
	})

	res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "mlflow://experiments"})
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}
	// An absent list must read as [] — a null in a resource JSON payload is a
	// shape every consumer has to special-case.
	if got := res.Contents[0].Text; got != `{"experiments":[]}` {
		t.Errorf(`contents = %s, want {"experiments":[]}`, got)
	}
}

func TestListExperiments(t *testing.T) {
	var gotMethod, gotPath string
	cs := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		io.WriteString(w, `{"experiments":[
			{"experiment_id":"0","name":"Default","lifecycle_stage":"active"},
			{"experiment_id":"7","name":"ablation","lifecycle_stage":"active"}]}`)
	})

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_experiments"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool error: %s", res.Content)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/2.0/mlflow/experiments/search" {
		t.Errorf("upstream = %s %s, want GET experiments/search", gotMethod, gotPath)
	}

	// StructuredContent arrives decoded as any on the client side.
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("re-encoding structuredContent: %v", err)
	}
	var got ExperimentList
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decoding structuredContent %s: %v", raw, err)
	}
	if len(got.Experiments) != 2 || got.Experiments[1].Name != "ablation" {
		t.Errorf("experiments = %+v", got.Experiments)
	}
}

func TestSearchRunsTool(t *testing.T) {
	var gotBody map[string]any
	cs := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/2.0/mlflow/runs/search" {
			t.Errorf("upstream path = %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decoding body: %v", err)
		}
		io.WriteString(w, `{"runs":[
			{"info":{"run_id":"a","run_name":"tuned","status":"FINISHED",
			         "start_time":1700000000000,"end_time":1700000004000},
			 "data":{"params":[{"key":"lr","value":"0.1"}],
			         "metrics":[{"key":"auc","value":0.93,"step":4}],
			         "tags":[{"key":"mlflow.user","value":"u"}]}}]}`)
	})

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "search_runs",
		Arguments: map[string]any{
			"experiment_id": "1",
			"filter":        "metrics.auc > 0.5",
			"order_by":      []any{"metrics.auc DESC"},
			"max_results":   5,
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool error: %s", textOf(res))
	}

	// experiment_ids is a list in the MLflow API; the tool takes one id.
	if got, _ := gotBody["experiment_ids"].([]any); len(got) != 1 || got[0] != "1" {
		t.Errorf("experiment_ids = %v", gotBody["experiment_ids"])
	}
	if gotBody["filter"] != "metrics.auc > 0.5" || gotBody["max_results"] != float64(5) {
		t.Errorf("body = %v", gotBody)
	}

	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("re-encoding structuredContent: %v", err)
	}
	var got SearchRunsOutput
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
	if len(got.Runs) != 1 {
		t.Fatalf("got %d rows, want 1", len(got.Runs))
	}
	row := got.Runs[0]
	if row.RunID != "a" || row.Status != "FINISHED" || row.DurationSec != 4 {
		t.Errorf("row = %+v", row)
	}
	if m, ok := row.Metrics["auc"]; !ok || m.Value == nil || *m.Value != 0.93 {
		t.Errorf("metrics = %+v", row.Metrics)
	}
	// A row must not carry params or tags: that is get_run's job.
	if strings.Contains(string(raw), `"params"`) || strings.Contains(string(raw), `"tags"`) {
		t.Errorf("search rows leaked detail: %s", raw)
	}
}

func TestSearchRunsRejectsOutOfRangeLimit(t *testing.T) {
	cs := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream called despite an invalid max_results")
	})

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search_runs",
		Arguments: map[string]any{"experiment_id": "1", "max_results": 5000},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !res.IsError {
		t.Fatal("IsError = false for max_results above the cap")
	}
	if msg := textOf(res); !strings.Contains(msg, "max_results") {
		t.Errorf("error text = %q, want it to name the offending argument", msg)
	}
}

// TestListExperimentsFollowsPages exercises the library's pagination: the
// second request must carry the page token from the first response.
func TestListExperimentsFollowsPages(t *testing.T) {
	var calls int
	var gotTokens []string
	cs := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotTokens = append(gotTokens, r.URL.Query().Get("page_token"))
		if calls == 1 {
			io.WriteString(w, `{"experiments":[
				{"experiment_id":"0","name":"Default","lifecycle_stage":"active"}],
				"next_page_token":"p2"}`)
			return
		}
		io.WriteString(w, `{"experiments":[
			{"experiment_id":"7","name":"ablation","lifecycle_stage":"active"}],
			"next_page_token":""}`)
	})

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_experiments"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool error: %s", res.Content)
	}
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls)
	}
	if len(gotTokens) != 2 || gotTokens[0] != "" || gotTokens[1] != "p2" {
		t.Errorf("page_token values = %q, want [\"\" \"p2\"]", gotTokens)
	}

	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("re-encoding structuredContent: %v", err)
	}
	var got ExperimentList
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decoding structuredContent %s: %v", raw, err)
	}
	if len(got.Experiments) != 2 || got.Experiments[1].Name != "ablation" {
		t.Errorf("experiments = %+v", got.Experiments)
	}
}

// TestToolList guards registration: a tool that fails to register disappears
// from the client's catalog with no error anywhere (§12).
func TestToolList(t *testing.T) {
	cs := newSession(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{}`) })

	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	names := map[string]bool{}
	for _, tool := range res.Tools {
		names[tool.Name] = true
		if tool.Description == "" {
			t.Errorf("tool %q has no description; it earns its place by stating a question (§7)", tool.Name)
		}
		if tool.InputSchema == nil {
			t.Errorf("tool %q has no input schema", tool.Name)
		}
	}
	for _, want := range []string{"list_experiments", "get_run"} {
		if !names[want] {
			t.Errorf("tool %q is not registered (got %v)", want, names)
		}
	}
}

func TestReadRunNotFound(t *testing.T) {
	cs := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error_code":"RESOURCE_DOES_NOT_EXIST","message":"Run with id=nope not found"}`)
	})

	_, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "mlflow://runs/nope"})

	var wireErr *jsonrpc.Error
	if !errors.As(err, &wireErr) {
		t.Fatalf("want *jsonrpc.Error, got %T: %v", err, err)
	}
	// An MLflow 404 must surface as "not found", not as an internal error:
	// resources have no IsError equivalent, so an unmapped error reads as a
	// server fault to the client.
	if wireErr.Code != mcp.CodeResourceNotFound {
		t.Errorf("code = %d, want %d (%s)", wireErr.Code, mcp.CodeResourceNotFound, "resource not found")
	}
}

// TestReadRunRawReturnsRawNotSummary pins the disjointness of the two run
// templates: mlflow://runs/{run_id}/raw must return the unshaped payload, not
// be swallowed by the summary template. The unmodelled "outputs" field is the
// tell — it would never survive Summarise.
func TestReadRunRawReturnsRawNotSummary(t *testing.T) {
	const rawBody = `{"run":{"info":{"run_id":"abc","status":"FINISHED"},"data":{},"outputs":{"model":"x"}}}`
	cs := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, rawBody)
	})

	res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "mlflow://runs/abc/raw"})
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}

	c := res.Contents[0]
	if c.MIMEType != "application/json" || res.CacheScope != "private" {
		t.Errorf("mime=%q scope=%q, want application/json and private", c.MIMEType, res.CacheScope)
	}
	if c.Text != rawBody {
		t.Errorf("raw was not passed through untouched:\n got %s\nwant %s", c.Text, rawBody)
	}
}

func TestSummarise(t *testing.T) {
	t.Run("empty run omits everything", func(t *testing.T) {
		s := Summarise(&mlflow.Run{Info: mlflow.RunInfo{RunID: "abc", ExperimentID: "1", Status: "FINISHED"}})

		if s.Params != nil || s.Metrics != nil || s.Tags != nil {
			t.Errorf("want nil maps, got params=%v metrics=%v tags=%v", s.Params, s.Metrics, s.Tags)
		}
		if s.StartedAt != "" || s.DurationSec != 0 {
			t.Errorf("want no timing, got started_at=%q duration=%v", s.StartedAt, s.DurationSec)
		}

		body, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		const want = `{"run_id":"abc","experiment_id":"1","status":"FINISHED"}`
		if string(body) != want {
			t.Errorf("got %s, want %s", body, want)
		}
	})

	t.Run("NaN metric serialises as null", func(t *testing.T) {
		s := Summarise(&mlflow.Run{Data: mlflow.RunData{
			Metrics: []mlflow.Metric{{Key: "f1", Value: math.NaN(), Step: 7}},
		}})

		m, ok := s.Metrics["f1"]
		if !ok || m.Value != nil || m.Step != 7 {
			t.Fatalf("got %+v, want nil value with step 7", m)
		}
		// json.Marshal fails outright on a raw NaN; the pointer is what makes
		// this line possible.
		if _, err := json.Marshal(s); err != nil {
			t.Fatalf("marshal of NaN metric: %v", err)
		}
	})

	t.Run("long param is clipped with a marker", func(t *testing.T) {
		long := strings.Repeat("x", 2000)
		s := Summarise(&mlflow.Run{Data: mlflow.RunData{
			Params: []mlflow.Param{{Key: "note", Value: long}},
		}})

		got := s.Params["note"]
		if !strings.HasPrefix(got, strings.Repeat("x", 120)) {
			t.Errorf("value was not clipped to 120 runes: %q", got[:130])
		}
		if !strings.HasSuffix(got, "… (1880 more chars)") {
			t.Errorf("missing truncation marker, got suffix %q", got[len(got)-30:])
		}
	})

	t.Run("system tags are filtered", func(t *testing.T) {
		s := Summarise(&mlflow.Run{Data: mlflow.RunData{Tags: []mlflow.Tag{
			{Key: "mlflow.user", Value: "u"},
			{Key: "mlflow.log-model.history", Value: "{}"},
			{Key: "team", Value: "ml"},
		}}})

		if len(s.Tags) != 2 {
			t.Fatalf("got %v, want mlflow.user + team only", s.Tags)
		}
		if _, ok := s.Tags["mlflow.log-model.history"]; ok {
			t.Error("mlflow.log-model.history was not filtered out")
		}
	})
}
