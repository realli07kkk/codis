package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
	"github.com/CodisLabs/codis/pkg/proxy"
	"github.com/CodisLabs/codis/pkg/topom"
)

func TestCommunicationProxyFirstSample(t *testing.T) {
	dc := topom.NewDefaultConfig()
	dc.AdminAddr = "127.0.0.1:0"
	dc.ProductName = "review"
	dc.ProductAuth = "review_local_only"
	dc.DataMigrationEnabled = false
	tm, err := topom.New(modelstest.NewState().NewClient(), dc)
	if err != nil {
		t.Fatal(err)
	}
	defer tm.Close()
	if err = tm.Start(false); err != nil {
		t.Fatal(err)
	}
	pc := proxy.NewDefaultConfig()
	pc.ProductName = dc.ProductName
	pc.ProductAuth = dc.ProductAuth
	pc.AdminAddr = "127.0.0.1:0"
	pc.ProxyAddr = "127.0.0.1:0"
	pc.ProxyHeapPlaceholder = 0
	pc.ProxyMaxOffheapBytes = 0
	p, err := proxy.New(pc)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err = tm.OnlineProxy(p.Model().AdminAddr); err != nil {
		t.Fatal(err)
	}
	client := topom.NewApiClient(tm.Model().AdminAddr)
	client.SetXAuth(dc.ProductName)
	h, err := client.Health(nil, false)
	if err != nil || len(h.Proxies) != 1 {
		t.Fatalf("health before %v %v", h, err)
	}
	ov, err := client.Overview()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("before first sample: proxy online=%t dashboard status=%s overview ProductAuth empty=%t", p.IsOnline(), h.Proxies[0].Status, ov.Config.ProductAuth == "")
	newHealthyChecker(client).Maintains(client, 50)
	h, err = client.Health(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after one HA pass: proxy closed=%t dashboard proxies=%d", p.IsClosed(), len(h.Proxies))
	if p.IsClosed() || len(h.Proxies) != 1 || ov.Config.ProductAuth != "" {
		t.Fatal("unsafe HA change")
	}
}

func TestCommunicationCandidate(t *testing.T) {
	master := "127.0.0.1:7000"
	replica := "127.0.0.1:7001"
	for _, tc := range []struct {
		name string
		st   *topom.RedisStats
	}{{"unrelated master", haMasterStats()}, {"wrong upstream", haSlaveStats("127.0.0.1:9999", "up", "0")}, {"down 1 hour", haSlaveStats(master, "down", "3600")}} {
		t.Run(tc.name, func(t *testing.T) {
			stats := &topom.Stats{}
			stats.Group.Models = []*models.Group{haGroup(1, master, replica)}
			stats.Group.Stats = map[string]*topom.RedisStats{master: haTimeoutStats, replica: tc.st}
			d := newFakeDashboard(t, stats)
			c := d.client(t)
			newHealthyChecker(c).Maintains(c, 50)
			_, _, promoted, _ := d.summary()
			t.Logf("maxdown=50 promotion requests=%v", promoted)
			if len(promoted) != 0 {
				t.Fatal("unsafe HA change")
			}
		})
	}
}
func TestCommunicationOtherReplicas(t *testing.T) {
	old := "127.0.0.1:7000"
	primary := "127.0.0.1:7001"
	other := "127.0.0.1:7002"
	fresh := "127.0.0.1:7003"
	stats := &topom.Stats{}
	stats.Group.Models = []*models.Group{haGroup(1, primary, other, old, fresh)}
	stats.Group.Stats = map[string]*topom.RedisStats{primary: haMasterStats(), other: haSlaveStats(old, "down", "2"), old: haTimeoutStats}
	d := newFakeDashboard(t, stats)
	c := d.client(t)
	newHealthyChecker(c).Maintains(c, 50)
	_, deleted, _, _ := d.summary()
	t.Logf("pending-repoint + old primary + unsampled: deletion requests=%v", deleted)
	if len(deleted) != 0 {
		t.Fatal("unsafe HA change")
	}
}

func TestCommunicationProbeFailureSkipsPromotion(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("acted on unconfirmed failure")
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer h.Close()
	c := topom.NewApiClient(strings.TrimPrefix(h.URL, "http://"))
	c.SetXAuth("demo")
	if newHealthyChecker(c) != nil {
		t.Fatal("poll failure produced healthy state")
	}
	hc := newHealthyCheckerFromHealth(&topom.Health{
		Groups:  []*topom.GroupHealth{{Id: 1, Servers: []string{"a", "b"}}},
		Servers: map[string]*topom.ServerHealth{"a": {Timeout: true}, "b": {Role: "slave", MasterAddr: "a", MasterLinkStatus: "down", MasterLinkDownSinceSeconds: 2, RunID: "b", ReplID: "history", Offset: 20}},
	})
	hc.Maintains(c, 50)
}
