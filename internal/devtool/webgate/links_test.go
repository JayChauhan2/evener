package webgate

import (
	"os/exec"
	"strings"
	"testing"
)

// The web gate's binary, cmd/evener-dev/webbin, links this package alone, and
// the lane planner runs web-unit for every package it links. An agent package
// among them would run the web unit gate on every agent change. The check is
// here because the planner counts what the binary's own tests name too.
func TestWebGateLinksNoAgentPackage(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	const agentModule = "primeradiant.com/evener/agent"
	listed := false
	for pkg := range strings.FieldsSeq(string(out)) {
		listed = listed || pkg == "primeradiant.com/evener/internal/devtool/webgate"
		if pkg == agentModule || strings.HasPrefix(pkg, agentModule+"/") {
			t.Errorf("the web gate links %s", pkg)
		}
	}
	if !listed {
		t.Fatalf("go list -deps did not name this package:\n%s", out)
	}
}
