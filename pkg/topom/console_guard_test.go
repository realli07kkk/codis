package topom

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/rpc"
)

func TestConsoleACLRevision(t *testing.T) {
	s := openACLTopom(t)
	defer s.Close()
	c := newApiClient(s)
	url := c.encodeURL("/api/topom/acl/%s", c.xauth)
	var view ACLView
	put := func(revision int) error {
		return rpc.ApiPutJson(url, map[string]any{"expected_revision": revision, "enabled": false, "users": []any{}}, &view)
	}
	if err := put(0); err != nil || view.Revision != 1 || view.UpdatedAt == "" {
		t.Fatalf("first save: %+v %v", view, err)
	}
	if err := put(0); err == nil || !strings.Contains(err.Error(), "revision") {
		t.Fatalf("stale edit accepted: %v", err)
	}
	if err := put(1); err != nil || view.Revision != 2 {
		t.Fatalf("retry: %+v %v", view, err)
	}
	if _, err := s.UpdateACL(&ACLUpdateRequest{}); err != nil {
		t.Fatal(err)
	}
}

func TestConsoleRebalancePlan(t *testing.T) {
	s := openTopom(t)
	defer s.Close()
	for _, id := range []int{1, 2} {
		contextCreateGroup(t, s, &models.Group{Id: id, Servers: []*models.GroupServer{{Addr: fmt.Sprint("server", id)}}})
	}
	c := newApiClient(s)
	plans, err := c.SlotsRebalance(false)
	if err != nil || len(plans) != MaxSlotNum {
		t.Fatalf("preview: %d %v", len(plans), err)
	}
	h := sha256.New()
	for i := 0; i < MaxSlotNum; i++ {
		fmt.Fprintf(h, "%d=%d\n", i, plans[i])
	}
	url := c.encodeURL("/api/topom/slots/rebalance/%s/1", c.xauth) + "?expected_plan="
	var applied map[string]int
	if err := rpc.ApiPutJson(url+slotPlanDigest(map[int]int{}), nil, &applied); err == nil {
		t.Fatal("stale plan accepted")
	}
	if m := getSlotMapping(t, s, 0); m.Action.State != models.ActionNothing {
		t.Fatal("stale plan changed a slot")
	}
	if err := rpc.ApiPutJson(url+fmt.Sprintf("%x", h.Sum(nil)), nil, &applied); err != nil || len(applied) != MaxSlotNum {
		t.Fatalf("confirmed: %d %v", len(applied), err)
	}
}
