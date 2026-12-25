// Command scratchprobe leaves one stale session scratch directory in the temp
// base it inherits and one in the base its argument names, sweeps, and reports
// which of the two the sweep took.
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"primeradiant.com/evener/agent/sandbox"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func stale() string {
	tmp, err := sandbox.NewSessionTmp()
	must(err)
	must(tmp.Retain())
	container := filepath.Dir(tmp.Dir)
	old := time.Now().Add(-48 * time.Hour)
	must(os.Chtimes(container, old, old))
	return container
}

func main() {
	base := os.Getenv("EVENER_HOST_TEMP_BASES")
	abandoned := stale()
	must(os.Setenv("EVENER_HOST_TEMP_BASES", os.Args[1]))
	decoy := stale()
	must(os.Setenv("EVENER_HOST_TEMP_BASES", base))
	must(sandbox.SweepCrashedSessionScratch(""))
	_, removed := os.Stat(abandoned)
	_, survived := os.Stat(decoy)
	tmp, err := sandbox.NewSessionTmp()
	must(err)
	defer tmp.Remove()
	must(json.NewEncoder(os.Stdout).Encode(map[string]any{"allocated": tmp.Dir, "reclaimed": os.IsNotExist(removed), "decoy": survived == nil}))
}
