// Prints literal argv for isolated workflow acceptance; performs no external actions.
package main

import (
	"encoding/json"
	"os"
)

func main() {
	if os.Getuid() != 65532 {
		panic("expected non-root workflow")
	}
	if err := json.NewEncoder(os.Stdout).Encode(os.Args); err != nil {
		panic(err)
	}
}
