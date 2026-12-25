// Command webbin is `evener-dev dev web-checks` alone. `make test-web` builds
// it, and CI's lane planner runs the web gate for every package it links.
package main

import (
	"os"

	"primeradiant.com/evener/internal/devtool/webgate"
)

func main() {
	os.Exit(webgate.Run(os.Args[1:]))
}
