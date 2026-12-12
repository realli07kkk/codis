package client

import "testing"

func TestReplicaOffsetOrdering(t *testing.T) {
	info := "role:master\r\nslave0:ip=127.0.0.1,port=7000,state=online,offset=99,lag=0\r\n" +
		"slave1:ip=127.0.0.1,port=7001,state=wait_bgsave,offset=9999,lag=0\r\n" +
		"slave2:ip=::1,port=7002,state=online,offset=100,lag=0\r\n"
	if got := getReplicaAddr(info, "master:6379").BestReplica; got != "[::1]:7002" {
		t.Fatalf("selected %s", got)
	}
}
