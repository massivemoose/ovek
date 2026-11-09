// Harmless non-root app/workflow acceptance image; no broker or external network calls.
package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

func main() {
	if os.Getuid() != 65532 || os.Getgid() != 65532 {
		panic("wrong runtime UID/GID")
	}
	root := os.Getenv("OVEK_PROJECT_DATA_DIR")
	if root != "/var/lib/ovek/project" {
		panic("wrong data directory")
	}
	if _, ok := os.LookupEnv("POCKETBASE_URL"); ok {
		panic("unexpected PocketBase")
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "state.db"))
	must(err)
	defer db.Close()
	if len(os.Args) > 1 && os.Args[1] == "workflow" {
		value, err := os.ReadFile(filepath.Join(root, "from-app"))
		must(err)
		if string(value) != "app-wrote" {
			panic("app file missing")
		}
		payloadPath := os.Getenv("OVEK_WORKFLOW_PAYLOAD_FILE")
		payload, err := os.ReadFile(payloadPath)
		must(err)
		if string(payload) != `{"synthetic":true}` {
			panic("wrong payload")
		}
		if err := os.WriteFile(payloadPath, []byte("modified"), 0600); err == nil {
			panic("payload was writable")
		}
		if _, err := os.Stat("/var/lib/ovek/projects/h03-other/data/from-app"); !os.IsNotExist(err) {
			panic("another project's host tree exposed")
		}
		_, err = db.Exec("UPDATE state SET value=2 WHERE name='counter'")
		must(err)
		must(os.WriteFile(filepath.Join(root, "from-workflow"), []byte("workflow-wrote"), 0640))
		fmt.Println("shared-data workflow passed; payload read-only; uid=65532")
		return
	}
	_, err = db.Exec("CREATE TABLE IF NOT EXISTS state(name TEXT PRIMARY KEY,value INTEGER NOT NULL); INSERT OR IGNORE INTO state VALUES('counter',1)")
	must(err)
	must(os.WriteFile(filepath.Join(root, "from-app"), []byte("app-wrote"), 0640))
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		var counter int
		if err := db.QueryRow("SELECT value FROM state WHERE name='counter'").Scan(&counter); err != nil {
			http.Error(w, "database unavailable", 500)
			return
		}
		_, err := os.Stat(filepath.Join(root, "from-workflow"))
		json.NewEncoder(w).Encode(map[string]any{"uid": os.Getuid(), "gid": os.Getgid(), "counter": counter, "workflowFile": err == nil, "version": os.Getenv("PROBE_VERSION")})
	})
	must(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
func must(err error) {
	if err != nil {
		panic(err)
	}
}
