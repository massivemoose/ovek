// An isolated Podman acceptance capsule for projects with databaseMode=none.
package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	if _, present := os.LookupEnv("POCKETBASE_URL"); present {
		panic("unexpected POCKETBASE_URL")
	}
	if len(os.Args) > 1 && os.Args[1] == "workflow" {
		if os.Getenv("OVEK_PROJECT") == "" || os.Getenv("OVEK_WORKFLOW_RUN_ID") == "" {
			panic("missing workflow metadata")
		}
		if _, err := os.ReadFile(os.Getenv("OVEK_WORKFLOW_PAYLOAD_FILE")); err != nil {
			panic(err)
		}
		fmt.Println("no-database workflow passed")
		return
	}
	if os.Getenv("OVEK_BRAIN_URL") == "" {
		panic("missing internal Brain URL")
	}
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "no-database app passed") })
	if err := http.ListenAndServe(":"+os.Getenv("PORT"), nil); err != nil {
		panic(err)
	}
}
