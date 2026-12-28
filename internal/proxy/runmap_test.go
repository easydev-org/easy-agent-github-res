package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestRunIDMapping verifies local<->upstream run id mapping, lookup by upstream
// id, rerun history and dispatch time-window matching.
func TestRunIDMapping(t *testing.T) {
	e := newTestEnv(t)
	maint := e.subaccount("acme", "alice", "maintainer")
	e.st.Seed("acme", "demo", "main", "")
	e.st.PushCommitsAs("acme", "demo", "main", "wf", []FileChange{
		{Path: ".github/workflows/ci.yml", Content: "on: workflow_dispatch\n"},
	}, "alice")

	// fake GitHub: two runs exist; only the newer one was created after dispatch
	created := time.Now().UTC().Add(10 * time.Second).Format(time.RFC3339)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/demo/actions/runs":
			writeJSON(w, 200, map[string]any{"workflow_runs": []map[string]any{
				{"id": 800, "path": ".github/workflows/ci.yml", "head_branch": "main", "head_sha": "oldsha", "html_url": "https://github.com/acme/demo/actions/runs/800", "created_at": "2026-01-01T00:00:00Z"},
				{"id": 900, "path": ".github/workflows/ci.yml", "head_branch": "main", "head_sha": "newsha", "html_url": "https://github.com/acme/demo/actions/runs/900", "created_at": created},
			}})
		case "/repos/acme/demo/actions/runs/900":
			writeJSON(w, 200, map[string]any{"status": "completed", "conclusion": "success", "html_url": "https://github.com/acme/demo/actions/runs/900",
				"run_started_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:01:00Z"})
		case "/repos/acme/demo/actions/runs/900/jobs":
			writeJSON(w, 200, map[string]any{"jobs": []any{}})
		default:
			writeJSON(w, 200, map[string]any{})
		}
	}))
	defer gh.Close()

	code, out := e.api(maint, "POST", "/repos/acme/demo/actions/workflows/ci.yml/dispatches", map[string]any{"ref": "main"})
	if code != 201 {
		t.Fatalf("dispatch: %d %v", code, out)
	}
	localID := int64(out["run_id"].(float64))
	w := NewWorker(e.st, WorkerOptions{Token: "ghp", APIBase: gh.URL})
	w.drainOutbox(t.Context())
	w.syncRuns(t.Context())

	// mapping table populated; old run 800 not selected because created before dispatch window
	var upID int64
	if err := e.st.DB.QueryRow(`SELECT upstream_run_id FROM action_runs WHERE id=?`, localID).Scan(&upID); err != nil {
		t.Fatal(err)
	}
	if upID != 900 {
		t.Fatalf("upstream_run_id = %d, want 900", upID)
	}
	var matchedBy string
	_ = e.st.DB.QueryRow(`SELECT matched_by FROM run_id_map WHERE local_run_id=? AND upstream_run_id=900`, localID).Scan(&matchedBy)
	if matchedBy == "" {
		t.Fatal("run_id_map row missing")
	}

	// GitHub run ids are NOT accepted by the API: only local proxy ids work.
	if code, _ := e.api(maint, "GET", "/repos/acme/demo/actions/runs/900", nil); code != 404 {
		t.Fatalf("view by upstream id = %d, want 404 (local ids only)", code)
	}
	code, out = e.api(maint, "GET", "/repos/acme/demo/actions/runs/"+itoa(localID), nil)
	if code != 200 {
		t.Fatalf("view by local id: %d %v", code, out)
	}
	if int64(out["upstream_run_id"].(float64)) != 900 {
		t.Fatalf("upstream_run_id in view = %v", out["upstream_run_id"])
	}
	// listing includes upstream id
	code, out = e.api(maint, "GET", "/repos/acme/demo/actions/runs", nil)
	if code != 200 {
		t.Fatalf("list: %d", code)
	}
	runs := out["workflow_runs"].([]any)
	if len(runs) != 1 || runs[0].(map[string]any)["upstream_run_id"].(float64) != 900 {
		t.Fatalf("list runs = %v", runs)
	}
	// unknown id still 404
	if code, _ := e.api(maint, "GET", "/repos/acme/demo/actions/runs/12345", nil); code != 404 {
		t.Fatalf("unknown run = %d, want 404", code)
	}
	// can't hijack an upstream run already mapped to a different local run
	var otherLocal int64
	otherLocal = 99
	w.st.DB.Exec(`INSERT INTO action_runs(id,owner,name,workflow,ref,status,sync_state,dispatch_started_at,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		otherLocal, "acme", "demo", "ci.yml", "main", "queued", "dispatched", "2026-01-01T00:00:00Z", nowRFC())
	up, _, _ := w.findRun(t.Context(), "ghp", "acme", "demo", "ci.yml", "main", time.Time{}, otherLocal)
	if up == 900 {
		t.Fatalf("findRun must not reuse upstream run 900 already mapped to local %d", localID)
	}
	// create a second workers dispatch for another local run -> should claim 800? 800 is old but no mapping and no since filter in this call
	_ = otherLocal
	// rerun keeps the old mapping in history and maps the new upstream run
	e.st.MapRun(localID, 901, "https://github.com/acme/demo/actions/runs/901", "sha", 2)
	maps := e.st.RunMappings(localID)
	if len(maps) != 2 {
		t.Fatalf("expected 2 historical mappings, got %v", maps)
	}
	// internal mapping helper still resolves upstream -> local for worker use
	if lid, up2, ok := e.st.ResolveRun("acme", "demo", 901); !ok || lid != localID || !up2 {
		t.Fatalf("ResolveRun(901) = %d %v %v", lid, up2, ok)
	}
}

// TestDiscoverUpstreamRuns verifies that runs triggered directly on GitHub
// (push/PR/schedule) are discovered and ingested into the local cache.
func TestDiscoverUpstreamRuns(t *testing.T) {
	e := newTestEnv(t)
	maint := e.subaccount("acme", "alice", "maintainer")
	e.api(maint, "POST", "/orgs/acme/repos", map[string]any{"name": "demo", "default_branch": "main"})
	e.adminReq("POST", "/upstream", map[string]any{"owner": "acme", "name": "demo", "url": "https://github.com/acme/demo"})
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/demo/actions/runs":
			writeJSON(w, 200, map[string]any{"workflow_runs": []map[string]any{
				{"id": 501, "name": "CI", "path": ".github/workflows/ci.yml", "head_branch": "main", "head_sha": "abc", "event": "push",
					"status": "completed", "conclusion": "success", "html_url": "https://github.com/acme/demo/actions/runs/501",
					"created_at": "2026-01-02T00:00:00Z", "run_attempt": 1},
				{"id": 502, "name": "CI", "path": ".github/workflows/ci.yml", "head_branch": "main", "head_sha": "def", "event": "push",
					"status": "in_progress", "conclusion": "", "html_url": "https://github.com/acme/demo/actions/runs/502",
					"created_at": "2026-01-02T00:01:00Z", "run_attempt": 1},
			}})
		case "/repos/acme/demo/actions/runs/501":
			writeJSON(w, 200, map[string]any{"status": "completed", "conclusion": "success", "html_url": "https://github.com/acme/demo/actions/runs/501",
				"run_started_at": "2026-01-02T00:00:00Z", "updated_at": "2026-01-02T00:01:00Z"})
		case "/repos/acme/demo/actions/runs/502":
			writeJSON(w, 200, map[string]any{"status": "in_progress", "conclusion": "", "html_url": "https://github.com/acme/demo/actions/runs/502",
				"run_started_at": "2026-01-02T00:01:00Z", "updated_at": "2026-01-02T00:02:00Z"})
		default:
			writeJSON(w, 200, map[string]any{"jobs": []any{}})
		}
	}))
	defer gh.Close()
	w := NewWorker(e.st, WorkerOptions{Token: "ghp", APIBase: gh.URL})
	w.discoverUpstreamRuns(t.Context())
	// both runs ingested with local ids, mapped to upstream ids
	code, out := e.api(maint, "GET", "/repos/acme/demo/actions/runs", nil)
	if code != 200 {
		t.Fatalf("list: %d", code)
	}
	runs := out["workflow_runs"].([]any)
	if len(runs) != 2 {
		t.Fatalf("discovered runs = %v", runs)
	}
	// local ids are 1 and 2, upstream 501/502; API by upstream id must 404
	if code, _ := e.api(maint, "GET", "/repos/acme/demo/actions/runs/501", nil); code != 404 {
		t.Fatalf("upstream id accepted by API: %d", code)
	}
	// discovery is incremental: second call with same payload does not duplicate
	w.discoverUpstreamRuns(t.Context())
	_, out = e.api(maint, "GET", "/repos/acme/demo/actions/runs", nil)
	if n := len(out["workflow_runs"].([]any)); n != 2 {
		t.Fatalf("after second discovery: %d runs, want 2", n)
	}
}
