// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package main

import "testing"

// TestAdminFillSlotsRejectsForce pins the D4 decision that the online
// --force route-change entry point is gone: a force-bypassed online fillslots
// would be able to undercut the proxy watermark, so it must not parse. Other
// --force uses (remove-proxy, reinit-proxy, sentinel-del) stay available.
func TestAdminFillSlotsRejectsForce(t *testing.T) {
	argv := []string{"--proxy=127.0.0.1:11080", "--fillslots=/tmp/slots.json", "--force"}
	if err := parseAdminUsageError(t, argv...); err == nil {
		t.Fatalf("argv %v parsed, want a parse error", argv)
	}

	// The documented non-force form still parses.
	parseAdminUsage(t, "--proxy=127.0.0.1:11080", "--fillslots=/tmp/slots.json", "--locked")
}
