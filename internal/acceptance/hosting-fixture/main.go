// Harmless Linux acceptance capsule. It has no trading or external-service code.
package main

import (
	"bytes"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "registry-proxy" {
		registryProxy()
		return
	}
	if os.Getenv("POCKETBASE_URL") != "" {
		log.Fatal("none project received database environment")
	}
	dir := os.Getenv("OVEK_PROJECT_DATA_DIR")
	if dir == "" || os.Getuid() != 65532 || os.Getgid() != 65532 {
		log.Fatal("missing data directory or wrong UID/GID")
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "state.db"))
	must(err)
	defer db.Close()
	_, err = db.Exec(`PRAGMA busy_timeout=5000; CREATE TABLE IF NOT EXISTS state(id INTEGER PRIMARY KEY, counter INTEGER NOT NULL); INSERT OR IGNORE INTO state VALUES(1,1);`)
	must(err)
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "sleep":
			time.Sleep(time.Minute)
			return
		case "probe":
			if len(os.Args) != 4 || os.Args[2] != "literal ; $(never-run)" || os.Args[3] != "" {
				log.Fatal("argument snapshot mismatch")
			}
			payload := os.Getenv("OVEK_WORKFLOW_PAYLOAD_FILE")
			data, err := os.ReadFile(payload)
			must(err)
			var value map[string]string
			must(json.Unmarshal(data, &value))
			if value["marker"] != "hosting" {
				log.Fatal("payload mismatch")
			}
			if err := os.WriteFile(payload, []byte("forbidden"), 0600); err == nil {
				log.Fatal("payload writable")
			}
			response, err := (&http.Client{Timeout: 5 * time.Second}).Get(os.Getenv("FIXTURE_APP_URL") + "/health")
			must(err)
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			if response.StatusCode != 200 {
				log.Fatal("app network probe failed")
			}
			_, err = db.Exec("UPDATE state SET counter=counter+1 WHERE id=1")
			must(err)
			must(os.WriteFile(filepath.Join(dir, "workflow.txt"), []byte("workflow shared data"), 0600))
			fmt.Println("workflow argv, read-only payload, UID, SQLite and project network passed")
			return
		default:
			log.Fatal("unknown fixture mode")
		}
	}
	must(os.WriteFile(filepath.Join(dir, "app.txt"), []byte("app shared data"), 0600))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		var counter int
		if err := db.QueryRow("SELECT counter FROM state WHERE id=1").Scan(&counter); err != nil {
			http.Error(w, "state read failed", 500)
			return
		}
		data, _ := os.ReadFile(filepath.Join(dir, "workflow.txt"))
		json.NewEncoder(w).Encode(map[string]any{"version": os.Getenv("FIXTURE_VERSION"), "uid": os.Getuid(), "gid": os.Getgid(), "counter": counter, "workflowFile": string(data)})
	})
	mux.HandleFunc("POST /trigger", func(w http.ResponseWriter, r *http.Request) {
		endpoint := os.Getenv("OVEK_BRAIN_URL") + "/v1/projects/hosting-check/workflows/probe/runs"
		req, err := http.NewRequestWithContext(r.Context(), "POST", endpoint, bytes.NewBufferString(`{"payload":{"marker":"hosting"}}`))
		if err != nil {
			http.Error(w, "request failed", 500)
			return
		}
		req.Header.Set("X-Ovek-Project-Token", os.Getenv("DASHBOARD_TOKEN"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "hosting-once")
		response, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			http.Error(w, "private Brain request failed", 502)
			return
		}
		defer response.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(response.StatusCode)
		io.Copy(w, response.Body)
	})
	log.Println("hosting fixture ready")
	log.Fatal(http.ListenAndServe(":"+os.Getenv("PORT"), mux))
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func registryProxy() {
	var credentials struct{ Username, Password string }
	data, err := os.ReadFile("/fixture-credentials.json")
	must(err)
	must(json.Unmarshal(data, &credentials))
	upstream, err := url.Parse("http://hosting-registry:5000")
	must(err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	log.Fatal(http.ListenAndServe(":8080", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(user), []byte(credentials.Username)) != 1 || subtle.ConstantTimeCompare([]byte(password), []byte(credentials.Password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="hosting acceptance"`)
			http.Error(w, "private registry authentication required", 401)
			return
		}
		proxy.ServeHTTP(w, r)
	})))
}
