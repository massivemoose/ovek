package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/massivemoose/ovek/internal/brainapi"
)

func TestProjectTokenPermissionsAndAdmission(t *testing.T) {
	ctx := context.Background()
	enqueuer := &recordingWorkflowRunEnqueuer{}
	h, db, dataDir := newTestWorkflowRunHandler(t, enqueuer)
	for _, project := range []string{"demo-app", "other"} {
		for _, name := range []string{"allowed", "denied"} {
			seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: project, Name: name, SourceImageRef: "synthetic", Enabled: true})
		}
	}
	create := func(scopes ...string) brainapi.CreateProjectTokenResponse {
		t.Helper()
		token, err := createProjectToken(ctx, db, "demo-app", brainapi.CreateProjectTokenRequest{Label: "dashboard", Scopes: scopes}, "test")
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	read := create("workflow:read")
	run := create("workflow:run:allowed")
	i := 0
	request := func(method, path, token, body string, code int, extra map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		i++
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = fmt.Sprintf("192.0.2.%d:1000", i)
		if token != "" {
			r.Header.Set(headerProjectToken, token)
		}
		for k, v := range extra {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: %d want %d: %s", method, path, w.Code, code, w.Body.String())
		}
		return w
	}
	base := "/v1/projects/demo-app"
	request("GET", base+"/workflows", read.Token, "", 200, nil)
	request("GET", base+"/workflows/allowed", read.Token, "", 200, nil)
	request("GET", base+"/workflow-runs", run.Token, "", 401, nil)
	request("POST", base+"/workflows/allowed/runs", read.Token, `{}`, 401, nil)
	request("POST", base+"/workflows/denied/runs", run.Token, `{}`, 401, nil)
	request("POST", "/v1/projects/other/workflows/allowed/runs", run.Token, `{}`, 401, nil)
	request("GET", "/v1/projects/other/workflows", read.Token, "", 401, nil)
	request("POST", base+"/workflows/allowed/runs", run.Token, `{"triggerType":"manual"}`, 400, nil)
	w := request("POST", base+"/workflows/allowed/runs", run.Token, `{}`, 202, map[string]string{headerIdempotencyKey: "once"})
	var queued brainapi.WorkflowRun
	if err := json.Unmarshal(w.Body.Bytes(), &queued); err != nil {
		t.Fatal(err)
	}
	w = request("POST", base+"/workflows/allowed/runs", run.Token, `{}`, 202, map[string]string{headerIdempotencyKey: "once"})
	var retry brainapi.WorkflowRun
	json.Unmarshal(w.Body.Bytes(), &retry)
	if queued.ID != retry.ID || len(enqueuer.runIDs) != 1 {
		t.Fatal("idempotency or dispatch changed")
	}
	if _, err := db.Exec(`UPDATE workflow_runs SET status='succeeded' WHERE id=?`, queued.ID); err != nil {
		t.Fatal(err)
	}
	logPath := workflowLogPath(dataDir, queued.ID)
	if err := os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("harmless acceptance output\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "/logs", "/logs/stream"} {
		w := request("GET", base+"/workflow-runs/"+queued.ID+suffix, read.Token, "", 200, nil)
		if suffix != "" && !strings.Contains(w.Body.String(), "harmless acceptance") {
			t.Fatal("missing logs")
		}
	}
	foreign, err := createWorkflowRunRecord(ctx, db, workflowRun{ProjectName: "other", WorkflowName: "allowed", Status: workflowRunStatusSucceeded, TriggerType: workflowRunTriggerManual})
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "/logs", "/logs/stream"} {
		request("GET", base+"/workflow-runs/"+foreign.ID+suffix, read.Token, "", 404, nil)
	}
	for _, extra := range []map[string]string{{headerAPIKey: "test-key"}, {headerWorkflowTriggerToken: "synthetic"}, {headerReauthToken: "synthetic"}} {
		request("GET", base+"/workflows", read.Token, "", 401, extra)
	}
	request("GET", base+"/workflows", read.Token+"bad", "", 401, nil)
	request("GET", base+"/workflows", strings.Repeat("x", 513), "", 401, nil)
	request("GET", base+"/pocketbase/proxy", read.Token, "", 401, nil)
	request("POST", "/v1/auth/bootstrap", read.Token, `{}`, 403, nil)
	// Every method-specific administrative route stays outside the allowlist.
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	patterns := regexp.MustCompile(`apiMux.HandleFunc\("([A-Z]+) ([^"]+)"`).FindAllStringSubmatch(string(source), -1)
	allowed := map[string]bool{"GET /v1/projects/{projectName}/workflows": true, "GET /v1/projects/{projectName}/workflows/{workflowName}": true, "GET /v1/projects/{projectName}/workflow-runs": true, "GET /v1/projects/{projectName}/workflow-runs/{runID}": true, "GET /v1/projects/{projectName}/workflow-runs/{runID}/logs": true, "GET /v1/projects/{projectName}/workflow-runs/{runID}/logs/stream": true}
	if len(patterns) < 40 {
		t.Fatal("route inventory incomplete")
	}
	for _, p := range patterns {
		if allowed[p[1]+" "+p[2]] {
			continue
		}
		path := strings.NewReplacer("{projectName}", "demo-app", "{workflowName}", "allowed", "{runID}", queued.ID, "{tokenID}", read.ID, "{keyID}", "some-key", "{jobID}", "some-job", "{deploymentID}", "some-deployment", "{name}", "KEY", "{host}", "registry.example.com").Replace(p[2])
		request(p[1], path, read.Token, `{}`, 401, nil)
	}
	if err := revokeProjectToken(ctx, db, "demo-app", run.ID, "test"); err != nil {
		t.Fatal(err)
	}
	request("POST", base+"/workflows/allowed/runs", run.Token, `{}`, 401, map[string]string{headerIdempotencyKey: "once"})
	_, _, err = createQueuedWorkflowRunWithOptions(ctx, db, "demo-app", "allowed", createWorkflowRunOptions{ProjectTokenID: run.ID, IdempotencyKey: "once"})
	if !errors.Is(err, errInvalidProjectToken) {
		t.Fatal("admission did not recheck revoked token", err)
	}
	request("GET", base+"/workflows", "", "", 200, map[string]string{headerAPIKey: "test-key"})
	wft, err := createWorkflowTriggerToken(ctx, db, "demo-app", "allowed", "legacy", "test")
	if err != nil {
		t.Fatal(err)
	}
	request("POST", base+"/workflows/allowed/runs", "", `{}`, 202, map[string]string{headerWorkflowTriggerToken: wft.Token})
	request("POST", base+"/workflows/allowed/runs", read.Token, `{}`, 401, map[string]string{headerWorkflowTriggerToken: wft.Token})
}

func TestProjectTokenLifecycleReauthStorageAndRecreation(t *testing.T) {
	ctx := context.Background()
	h, db := newProdTestHandler(t)
	key, err := bootstrapAdminUser(db, "admin", "synthetic-secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo", Name: "allowed", SourceImageRef: "synthetic", Enabled: true})
	call := func(method, path, body, reauth string, code int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set(headerAPIKey, key)
		if reauth != "" {
			r.Header.Set(headerReauthToken, reauth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %d %s", path, w.Code, w.Body.String())
		}
		return w
	}
	path := "/v1/projects/demo/tokens"
	body := `{"label":"dashboard","scopes":["workflow:run:allowed","workflow:read"]}`
	call("POST", path, body, "", 401)
	reauth, _, err := issueReauthToken(ctx, db, mustValidateAPIKey(t, db, key), "synthetic-secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	w := call("POST", path, body, reauth, 201)
	var token brainapi.CreateProjectTokenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &token); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token.Token, "pat_") {
		t.Fatal("incorrect prefix")
	}
	var hash string
	if err := db.QueryRow("SELECT token_hash FROM project_tokens WHERE id=?", token.ID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if hash != hashOpaqueCredential(token.Token) || hash == token.Token {
		t.Fatal("incorrect hashed storage")
	}
	w = call("GET", path, "", "", 200)
	if strings.Contains(w.Body.String(), token.Token) || strings.Contains(w.Body.String(), hash) || strings.Contains(w.Body.String(), `"token":`) {
		t.Fatal("list exposed credential")
	}
	if _, err := validateProjectToken(ctx, db, "demo", "workflow:read", token.Token); err != nil {
		t.Fatal(err)
	}
	if err := deleteWorkflowDefinition(ctx, db, "demo", "allowed"); err != nil {
		t.Fatal(err)
	}
	if _, err := upsertWorkflowDefinition(ctx, db, workflowDefinition{ProjectName: "demo", Name: "allowed", SourceImageRef: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	if _, err := validateProjectToken(ctx, db, "demo", "workflow:run:allowed", token.Token); err != nil {
		t.Fatal("name permission did not survive recreation", err)
	}
	call("DELETE", path+"/"+token.ID, "", "", 401)
	call("DELETE", path+"/"+token.ID, "", reauth, 204)
	if _, err := validateProjectToken(ctx, db, "demo", "workflow:read", token.Token); !errors.Is(err, errInvalidProjectToken) {
		t.Fatal("revoked token accepted", err)
	}
	call("DELETE", path+"/"+token.ID, "", reauth, 404)
	for _, scopes := range [][]string{nil, {"workflow:run:*"}, {"admin"}, {"workflow:run:bad-"}, {"workflow:run:"}, {"workflow:read", "env:read"}} {
		_, err := createProjectToken(ctx, db, "demo", brainapi.CreateProjectTokenRequest{Label: "test", Scopes: scopes}, "test")
		if !errors.Is(err, errInvalidProjectTokenRequest) {
			t.Fatal("accepted invalid scopes", scopes, err)
		}
	}
	if queryCount(t, db, "SELECT COUNT(*) FROM audit_logs WHERE event_type IN ('project.token.created','project.token.revoked')") != 2 {
		t.Fatal("missing lifecycle audit")
	}
	if err := clearProjectWorkflowState(db, "demo"); err != nil {
		t.Fatal(err)
	}
	if queryCount(t, db, "SELECT COUNT(*) FROM project_tokens") != 0 {
		t.Fatal("tokens survived project removal")
	}
}

func TestProjectTokenRateLimitsAndRedaction(t *testing.T) {
	h, db, _ := newTestWorkflowRunHandler(t, nil)
	for i := 0; i < 7; i++ {
		r := httptest.NewRequest("GET", "/v1/projects/demo/workflows", nil)
		r.Header.Set(headerProjectToken, "pat_invalid_secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		want := 401
		if i >= 5 {
			want = 429
		}
		if w.Code != want {
			t.Fatalf("%d %d", i, w.Code)
		}
		if strings.Contains(w.Body.String(), "secret") {
			t.Fatal("leaked token")
		}
	}
	if queryCount(t, db, "SELECT COUNT(*) FROM audit_logs WHERE event_type='auth.project_token_rejected'") != 5 {
		t.Fatal("rejection audit unbounded or absent")
	}
	token, _, _, err := newOpaqueCredential("pat")
	if err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	writer := newSecretScrubber(nil).Writer(&output)
	for _, part := range []string{"prefix " + token[:20], token[20:70], token[70:] + " suffix"} {
		if _, err := writer.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	if output.String() != "prefix [redacted] suffix" || boundedDiagnostic(token, 512) != "[redacted]" {
		t.Fatal("token redaction failed", output.String())
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Add(headerProjectToken, token)
	r.Header.Add(headerProjectToken, token)
	w := httptest.NewRecorder()
	withCredentialHeaderBounds(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("duplicate token accepted") })).ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
}
