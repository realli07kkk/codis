package utils

import "testing"

func TestClusterNodeAddress(t *testing.T) {
	for _, tc := range []struct{ raw, flags, want string }{
		{":7000@17000", "myself,master", "192.0.2.10:7000"},
		{":7000@17000", "master", ""},
		{"2001:db8::2:7001@17001", "master", "[2001:db8::2]:7001"},
		{"[2001:db8::2]:7001@17001,", "master", "[2001:db8::2]:7001"},
		{"192.0.2.11:7002@17002,db.example", "master", "db.example:7002"},
	} {
		if got := clusterNodeAddress(tc.raw, tc.flags, "192.0.2.10:7000"); got != tc.want {
			t.Fatalf("address %q, flags %q: got %q, want %q", tc.raw, tc.flags, got, tc.want)
		}
	}
}
