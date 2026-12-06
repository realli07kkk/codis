// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package migration

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestWriterParallelValidation pins the K5 console contract: 0 keeps the writer
// default, 1..16 are accepted, anything else is rejected before a worker starts.
func TestWriterParallelValidation(t *testing.T) {
	for _, n := range []int{0, 1, 4, 16} {
		spec := validSpec()
		spec.Advanced.WriterParallel = n
		if err := spec.Validate(); err != nil {
			t.Fatalf("writer_parallel=%d rejected: %v", n, err)
		}
	}
	for _, n := range []int{-1, 17, 1000} {
		spec := validSpec()
		spec.Advanced.WriterParallel = n
		if err := spec.Validate(); err == nil {
			t.Fatalf("writer_parallel=%d accepted", n)
		} else if !strings.Contains(err.Error(), "writer_parallel") {
			t.Fatalf("writer_parallel=%d error = %v, want it to mention the field", n, err)
		}
	}
}

// TestWriterParallelJSONRoundTrip keeps the field out of the wire format when
// it is not set, so existing dashboards and stored specs stay byte-compatible.
func TestWriterParallelJSONRoundTrip(t *testing.T) {
	spec := validSpec()
	b, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "writer_parallel") {
		t.Fatalf("unset writer_parallel must be omitted: %s", b)
	}

	spec.Advanced.WriterParallel = 8
	b, err = json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var back Spec
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Advanced.WriterParallel != 8 {
		t.Fatalf("writer_parallel round trip = %d, want 8", back.Advanced.WriterParallel)
	}
	if !strings.Contains(string(b), `"writer_parallel":8`) {
		t.Fatalf("writer_parallel missing from the encoded spec: %s", b)
	}
}
