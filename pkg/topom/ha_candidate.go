package topom

import (
	"strings"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// 只比较同一复制历史的偏移量。仍有副本连着旧主时禁止自动切换。
func PromotionCandidate(servers []string, health map[string]*ServerHealth, maxDown int) string {
	if len(servers) < 2 {
		return ""
	}
	master := servers[0]
	if h := health[master]; h == nil || h.Missing || h.CommandError || (!h.Timeout && h.Error == "") {
		return ""
	}
	best := ""
	for _, addr := range servers[1:] {
		h := health[addr]
		if h == nil || h.Missing || h.Timeout || h.Error != "" || h.MasterAddr != master {
			continue
		}
		if h.MasterLinkStatus == "up" {
			return ""
		}
		if (h.Role != "slave" && h.Role != "replica") || h.Loading || h.Syncing || h.MasterLinkStatus != "down" ||
			h.MasterLinkDownSinceSeconds < 0 || h.MasterLinkDownSinceSeconds > int64(maxDown) ||
			h.RunID == "" || strings.Trim(h.ReplID, "0") == "" || h.Offset < 0 {
			continue
		}
		if best != "" {
			prev := health[best]
			if h.ReplID != prev.ReplID {
				return ""
			}
			if h.Offset < prev.Offset || h.Offset == prev.Offset && h.MasterLinkDownSinceSeconds >= prev.MasterLinkDownSinceSeconds {
				continue
			}
		}
		best = addr
	}
	return best
}

type promotionGuard struct {
	master, runID, replID string
	maxDown               int
}

// 在组写入锁下复核 HA 的决策，防止排队期间旧主恢复或地址被另一实例接管。
func (s *Topom) verifyPromotion(g *models.Group, addr string, allowPromoted bool) error {
	servers := make([]string, 0, len(g.Servers))
	for _, x := range g.Servers {
		servers = append(servers, x.Addr)
	}
	h := make(map[string]*ServerHealth, len(servers))
	for a, st := range s.collectProbeStats(servers) {
		h[a] = newServerHealth(st)
	}
	candidate := h[addr]
	if candidate == nil || candidate.RunID != g.Promoting.RunID {
		return errors.New("HA candidate identity changed")
	}
	if allowPromoted && candidate.Role == "master" && !candidate.Loading {
		return nil
	}
	if candidate.ReplID != g.Promoting.ReplID || PromotionCandidate(servers, h, g.Promoting.MaxDown) != addr {
		return errors.New("HA promotion no longer confirmed")
	}
	return nil
}
