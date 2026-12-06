// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// dashboard_topology_error_test.go pins the error text of --list-group /
// --list-proxy. They read the topology endpoint, so a failure must name the
// topology call, not the overview call it no longer makes.
//
// main() reports every failure through log.PanicErrorf -> os.Exit(1); the test
// seam for that is a helper process, so the test re-executes this test binary
// as the real codis-admin and inspects its output and exit code.
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const (
	adminTopologyErrorHelperEnv = "CODIS_ADMIN_TOPOLOGY_ERROR_HELPER"
	adminTopologyErrorDashboard = "CODIS_ADMIN_TOPOLOGY_ERROR_DASHBOARD"
	adminTopologyErrorHelperRun = "^TestCodisAdminTopologyErrorHelperProcess$"
)

// TestCodisAdminTopologyErrorHelperProcess is not a normal test: with the
// helper environment variable set it rewrites os.Args and runs the real main(),
// exactly like the codis-admin binary.
func TestCodisAdminTopologyErrorHelperProcess(t *testing.T) {
	if os.Getenv(adminTopologyErrorHelperEnv) != "1" {
		t.Skip("codis-admin topology error helper process")
	}
	os.Args = []string{
		"codis-admin",
		"--dashboard=" + os.Getenv(adminTopologyErrorDashboard),
		"--list-group",
	}
	main()
}

// TestAdminListGroupTopologyErrorNamesTheCall requires the failing call to be
// reported as the topology call while keeping the panic/exit semantics: the
// helper exits 1 with the log.PanicErrorf message on stderr.
func TestAdminListGroupTopologyErrorNamesTheCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/topom/model":
			if err := json.NewEncoder(w).Encode(map[string]any{"product_name": "test-product"}); err != nil {
				t.Errorf("encode model: %v", err)
			}
		case strings.HasPrefix(r.URL.Path, "/api/topom/topology/"):
			http.Error(w, "topology unavailable", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	cmd := exec.Command(os.Args[0], "-test.run="+adminTopologyErrorHelperRun, "-test.count=1")
	cmd.Env = append(os.Environ(),
		adminTopologyErrorHelperEnv+"=1",
		adminTopologyErrorDashboard+"="+addr,
	)
	out, err := cmd.CombinedOutput()

	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("helper result = %v, want a panic exit (output:\n%s)", err, out)
	}
	if code := exitErr.ExitCode(); code != 1 {
		t.Fatalf("helper exit code = %d, want 1 (output:\n%s)", code, out)
	}

	text := string(out)
	want := "call rpc topology to dashboard " + addr + " failed"
	if !strings.Contains(text, want) {
		t.Fatalf("error text does not name the topology call %q:\n%s", want, out)
	}
	if strings.Contains(text, "call rpc overview to dashboard") {
		t.Fatalf("error text still reports the removed overview call:\n%s", out)
	}
}
