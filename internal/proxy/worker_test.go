package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeGitHub emulates the minimal GitHub REST endpoints the worker uses.
type fakeGitHub struct {
	mu           sync.Mutex
	dispatched   []map[string]any
	cancelled    []string
	runStatus    string
	runConcl     string
	jobs         []map[string]any
	logs         map[int64]string
	sawAuth      string
	throughProxy string
}

func newFakeGitHub() *fakeGitHub {
	return &fakeGitHub{runStatus: "in_progress", jobs: []map[string]any{
		{"id": 777, "name": "build", "status": "completed", "conclusion": "success"},
	}, logs: map[int64]string{777: "hello from real github runner\n"}}
}

func (f *fakeGitHub) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/demo/actions/workflows/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.sawAuth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.dispatched = append(f.dispatched, body)
		w.WriteHeader(204)
	})
	mux.HandleFunc("/repos/acme/demo/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodGet {
			writeJSON(w, 200, map[string]any{"workflow_runs": []map[string]any{
				{"id": 9001, "path": ".github/workflows/ci.yml", "head_branch": "main"},
			}})
			return
		}
	})
	mux.HandleFunc("/repos/acme/demo/actions/runs/9001", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"status": f.runStatus, "conclusion": f.runConcl, "html_url": "https://github.com/acme/demo/actions/runs/9001",
			"run_started_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:01:00Z"})
	})
	mux.HandleFunc("/repos/acme/demo/actions/runs/9001/jobs", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"jobs": f.jobs})
	})
	mux.HandleFunc("/repos/acme/demo/actions/runs/9001/cancel", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.cancelled = append(f.cancelled, "9001")
		writeJSON(w, 202, map[string]any{})
	})
	mux.HandleFunc("/repos/acme/demo/actions/jobs/777/logs", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, f.logs[777])
	})
	return mux
}

func TestWorkerDispatchPollCache(t *testing.T) {
	gh := newFakeGitHub()
	ghSrv := httptest.NewServer(gh.handler())
	defer ghSrv.Close()

	// A tiny forward proxy to verify -github-proxy support: records CONNECT/absolute requests
	var proxyHits int
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
		// forward absolute-URI request
		outReq, _ := http.NewRequest(r.Method, r.URL.String(), r.Body)
		for k, v := range r.Header {
			outReq.Header[k] = v
		}
		resp, err := http.DefaultTransport.RoundTrip(outReq)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxySrv.Close()

	e := newTestEnv(t)
	maint := e.subaccount("acme", "alice", "maintainer")
	e.api(maint, "POST", "/orgs/acme/repos", map[string]any{"name": "demo", "default_branch": "main"})
	e.st.Seed("acme", "demo", "main", "", "main")
	// create workflow file so workflow listing works; create via commit
	_, err := e.st.PushCommitsAs("acme", "demo", "main", "add workflow", []FileChange{
		{Path: ".github/workflows/ci.yml", Content: "on: workflow_dispatch\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo hi\n"},
	}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	code, out := e.api(maint, "POST", "/repos/acme/demo/actions/workflows/ci.yml/dispatches", map[string]any{"ref": "main", "inputs": map[string]string{"env": "prod"}})
	if code != 201 {
		t.Fatalf("dispatch: %d %v", code, out)
	}
	w := NewWorker(e.st, WorkerOptions{Token: "ghp_test", APIBase: ghSrv.URL, Proxy: proxySrv.URL})
	w.drainOutbox(t.Context())
	if len(gh.dispatched) != 1 {
		t.Fatalf("dispatched = %v", gh.dispatched)
	}
	if gh.dispatched[0]["ref"] != "main" {
		t.Fatalf("dispatch body = %v", gh.dispatched[0])
	}
	if gh.sawAuth != "Bearer ghp_test" {
		t.Fatalf("auth header = %q", gh.sawAuth)
	}
	if proxyHits == 0 {
		t.Fatalf("expected requests to go through configured proxy")
	}
	// poll: first sees in_progress and links upstream run id
	w.syncRuns(t.Context())
	var upID int64
	var status string
	_ = e.st.DB.QueryRow(`SELECT upstream_run_id,status FROM action_runs WHERE id=1`).Scan(&upID, &status)
	if upID != 9001 {
		t.Fatalf("upstream_run_id = %d", upID)
	}
	// logs not yet available
	code, _ = e.api(maint, "GET", "/repos/acme/demo/actions/runs/1/logs", nil)
	if code != 404 {
		t.Fatalf("logs before completion = %d", code)
	}
	// complete the run on "GitHub"
	gh.runStatus, gh.runConcl = "completed", "success"
	w.syncRuns(t.Context())
	e.st.DB.QueryRow(`SELECT status, conclusion FROM action_runs WHERE id=1`).Scan(&status, &upID)
	var concl string
	_ = e.st.DB.QueryRow(`SELECT status, conclusion, url FROM action_runs WHERE id=1`).Scan(&status, &concl, &upID)
	_ = concl
	var url string
	_ = e.st.DB.QueryRow(`SELECT url FROM action_runs WHERE id=1`).Scan(&url)
	if !strings.Contains(url, "9001") {
		t.Fatalf("url = %q", url)
	}
	// logs now served from local cache
	req, _ := http.NewRequest("GET", e.http.URL+"/api/v3/repos/acme/demo/actions/runs/1/logs", nil)
	req.Header.Set("Authorization", "token "+maint)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "hello from real github runner") {
		t.Fatalf("logs = %d %s", resp.StatusCode, b)
	}
	if resp.Header.Get("X-Log-Source") != "local-cache" {
		t.Fatalf("log source = %q", resp.Header.Get("X-Log-Source"))
	}
	// jobs cached
	code, out = e.api(maint, "GET", "/repos/acme/demo/actions/runs/1", nil)
	if code != 200 {
		t.Fatalf("run view: %d", code)
	}
	// cancel: set a run in progress then cancel
	_, _ = e.st.DB.Exec(`UPDATE action_runs SET status='in_progress' WHERE id=1`)
	_, _ = e.st.DB.Exec(`INSERT INTO outbox(kind,payload_json) VALUES('cancel','{"run_id":1,"owner":"acme","name":"demo"}')`)
	w.drainOutbox(t.Context())
	if len(gh.cancelled) != 1 {
		t.Fatalf("cancelled = %v", gh.cancelled)
	}
}
