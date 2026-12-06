// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/topom"
	"github.com/CodisLabs/codis/pkg/utils"
	"github.com/CodisLabs/codis/pkg/utils/log"
	"github.com/CodisLabs/codis/pkg/utils/redis"
)

// haUsage documents the codis-ha command-line contract. It is kept as the
// single source of truth for --help output and for the flag names pinned by
// the parser tests.
const haUsage = `
Usage:
	codis-ha [--log=FILE] [--log-level=LEVEL] [--interval=SECONDS] --dashboard=ADDR [--no-maintains]
	codis-ha  --version

Options:
	-l FILE, --log=FILE         set path/name of daliy rotated log file.
	--log-level=LEVEL           set the log-level, should be INFO,WARN,DEBUG or ERROR, default is INFO.
	--interval=SECONDS          set the health check interval: bare seconds (5) or a
	                            duration (250ms, 1s) for sub-second failover.
`

func main() {
	cfg, help, err := parseHAArgs(os.Args[1:])
	if err != nil {
		log.PanicError(err, "parse arguments failed")
	}
	if help {
		fmt.Print(haUsage)
		return
	}

	if cfg.Version.Value {
		fmt.Println("version:", utils.Version)
		fmt.Println("compile:", utils.Compile)
		return
	}

	if cfg.Log.Provided {
		w, err := log.NewRollingFile(cfg.Log.Value, log.DailyRolling)
		if err != nil {
			log.PanicErrorf(err, "open log file %s failed", cfg.Log.Value)
		} else {
			log.SetStdLog(log.New(w, ""))
		}
	}
	log.SetLevel(log.LevelInfo)

	if cfg.LogLevel.Provided {
		if !log.SetLevelString(cfg.LogLevel.Value) {
			log.Panicf("option --log-level = %s", cfg.LogLevel.Value)
		}
	}

	var interval = 5 * time.Second
	if cfg.Interval.Provided {
		d, err := parseHAInterval(cfg.Interval.Value)
		if err != nil {
			log.PanicErrorf(err, "option --interval isn't a valid interval")
		}
		interval = d
	}

	dashboard := cfg.Dashboard.Value
	log.Warnf("set dashboard = %s", dashboard)
	log.Warnf("set interval = %s", interval)

	var maintains = true
	if cfg.NoMaintains.Value {
		maintains = false
	}

	client := topom.NewApiClient(dashboard)

	t, err := client.Model()
	if err != nil {
		log.PanicErrorf(err, "rpc fetch model failed")
	}
	log.Warnf("topom =\n%s", t.Encode())

	client.SetXAuth(t.ProductName)

	overview, err := client.Overview()
	if err != nil {
		log.PanicErrorf(err, "rpc fetch overview failed")
	}
	prodcutAuth := overview.Config.ProductAuth

	for {
		hc := newHealthyChecker(client)
		hc.LogProxyStats()
		hc.LogGroupStats()
		if maintains {
			hc.Maintains(client, maxdownSeconds(interval), prodcutAuth)
		}

		time.Sleep(interval)
	}
}

// parseHAInterval accepts the historical bare-seconds form ("5") as well as a
// Go duration ("500ms", "1s"), so a deployment can tighten the poll cadence for
// sub-second failover without changing the existing flag.
func parseHAInterval(s string) (time.Duration, error) {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		if n <= 0 {
			return 0, fmt.Errorf("option --interval = %d", n)
		}
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("option --interval = %s", s)
	}
	return d, nil
}

// maxdownSeconds keeps the historical "ten poll cycles" freshness window of
// the slave selection, derived from the (possibly sub-second) cadence.
func maxdownSeconds(interval time.Duration) int {
	return max(int(interval*10/time.Second), 1)
}

const (
	CodeAlive = iota + 100
	CodeError
	CodeMissing
	CodeTimeout
)

const (
	CodeSyncReady = iota + 200
	CodeSyncError
	CodeSyncBroken
)

// shutdownServerTimeout bounds the best-effort SHUTDOWN of an offlined slave.
// A black-holed address must never stall the HA loop, so the attempt runs in
// its own goroutine (see shutdownServerAsync) with this short timeout.
const shutdownServerTimeout = 2 * time.Second

// shutdownServerFunc performs the SHUTDOWN itself. It is a variable so tests
// can observe the call without a live codis-server.
var shutdownServerFunc = shutdownServer

func shutdownServer(addr, auth string) {
	c, err := redis.NewClient(addr, auth, shutdownServerTimeout)
	if err != nil {
		log.WarnErrorf(err, "connect to codis-server(slave) %s failed", addr)
		return
	}
	defer c.Close()
	if err := c.Shutdown(); err != nil {
		log.WarnErrorf(err, "try to shutdown codis-server %s failed", addr)
	}
}

// shutdownServerAsync runs the SHUTDOWN of an offlined slave in its own
// goroutine so the HA main loop keeps cycling even when the address is a
// black hole. The hook is read before the goroutine starts so a test can swap
// it safely.
func shutdownServerAsync(addr, auth string) {
	fn := shutdownServerFunc
	go func(addr, auth string) {
		defer utils.Recover("shutdown codis-server")
		fn(addr, auth)
	}(addr, auth)
}

// HealthyChecker is one poll cycle of the failover decision, built from the
// compact /api/topom/health view so the steady-state poll never pulls the full
// stats payload. It keeps the group/proxy topology plus the derived per-server
// and per-proxy status codes.
type HealthyChecker struct {
	groups  []*topom.GroupHealth
	proxies []*topom.ProxyHealth
	pstatus map[string]int
	sstatus map[string]int
	// serverHealth is the steady-state per-server view of this cycle; health
	// holds the servers re-probed in this cycle, which take precedence over the
	// (up to one refresh period old) sample of the same address.
	serverHealth map[string]*topom.ServerHealth
	health       map[string]*topom.ServerHealth
}

func newHealthyChecker(client *topom.ApiClient) *HealthyChecker {
	h, err := client.Health(nil, false)
	if err != nil {
		log.PanicErrorf(err, "rpc health failed")
	}
	return newHealthyCheckerFromHealth(h)
}

// newHealthyCheckerFromHealth classifies one health payload. A server or proxy
// without a collected sample maps to CodeMissing, never to a "healthy" code.
func newHealthyCheckerFromHealth(h *topom.Health) *HealthyChecker {
	if h == nil {
		h = &topom.Health{}
	}
	hc := &HealthyChecker{
		groups:       h.Groups,
		proxies:      h.Proxies,
		serverHealth: h.Servers,
		pstatus:      make(map[string]int),
		sstatus:      make(map[string]int),
	}
	for _, p := range h.Proxies {
		hc.pstatus[p.Token] = proxyHealthCode(p.Status)
	}
	for _, g := range h.Groups {
		if len(g.Servers) == 0 {
			continue
		}
		for i, addr := range g.Servers {
			hc.sstatus[addr] = healthServerStatus(h.Servers[addr], i, g.Servers[0])
		}
	}
	return hc
}

// proxyHealthCode maps the dashboard's proxy liveness class to the HA code.
// Anything unexpected is treated as missing, i.e. not healthy.
func proxyHealthCode(status string) int {
	switch status {
	case topom.HealthStatusAlive:
		return CodeAlive
	case topom.HealthStatusError:
		return CodeError
	case topom.HealthStatusTimeout:
		return CodeTimeout
	default:
		return CodeMissing
	}
}

func (hc *HealthyChecker) LogProxyStats() {
	var format string
	var wpid int
	for _, p := range hc.proxies {
		wpid = max(wpid, len(strconv.Itoa(p.Id)))
	}
	format += fmt.Sprintf("proxy-%%0%dd [T] %%s", wpid)

	var waddr1, waddr2 int
	for _, p := range hc.proxies {
		waddr1 = max(waddr1, len(p.AdminAddr))
		waddr2 = max(waddr2, len(p.ProxyAddr))
	}
	format += fmt.Sprintf(" [A] %%-%ds", waddr1)
	format += fmt.Sprintf(" [P] %%-%ds", waddr2)

	for _, p := range hc.proxies {
		switch hc.pstatus[p.Token] {
		case CodeMissing:
			log.Warnf("[?] "+format, p.Id, p.Token, p.AdminAddr, p.ProxyAddr)
		case CodeError:
			log.Warnf("[E] "+format, p.Id, p.Token, p.AdminAddr, p.ProxyAddr)
		case CodeTimeout:
			log.Warnf("[T] "+format, p.Id, p.Token, p.AdminAddr, p.ProxyAddr)
		default:
			log.Infof("[ ] "+format, p.Id, p.Token, p.AdminAddr, p.ProxyAddr)
		}
	}
}

func (hc *HealthyChecker) LogGroupStats() {
	var format string
	var wgid, widx int
	for _, g := range hc.groups {
		wgid = max(wgid, len(strconv.Itoa(g.Id)))
		for i := range g.Servers {
			widx = max(widx, len(strconv.Itoa(i)))
		}
	}
	format += fmt.Sprintf("group-%%0%dd [%%0%dd]", wgid, widx)

	var waddr int
	for _, g := range hc.groups {
		for _, addr := range g.Servers {
			waddr = max(waddr, len(addr))
		}
	}
	format += fmt.Sprintf(" %%-%ds", waddr)

	for _, g := range hc.groups {
		for i, addr := range g.Servers {
			switch hc.sstatus[addr] {
			case CodeMissing:
				log.Warnf("[?] "+format, g.Id, i, addr)
			case CodeError:
				log.Warnf("[E] "+format, g.Id, i, addr)
			case CodeTimeout:
				log.Warnf("[T] "+format, g.Id, i, addr)
			case CodeSyncReady:
				log.Infof("[ ] "+format, g.Id, i, addr)
			case CodeSyncError, CodeSyncBroken:
				log.Warnf("[X] "+format, g.Id, i, addr)
			}
		}
	}
}

// probeSuspectedGroups asks the dashboard to re-check, right now, the groups
// whose master already looks unavailable. The targeted 200ms probe confirms a
// failure without waiting for the next stats refresh; an old dashboard without
// the endpoint simply keeps the cached view.
func (hc *HealthyChecker) probeSuspectedGroups(client *topom.ApiClient) {
	var gids []int
	for _, g := range hc.groups {
		if len(g.Servers) == 0 {
			continue
		}
		switch hc.sstatus[g.Servers[0]] {
		case CodeMissing, CodeError, CodeTimeout, CodeSyncError:
			gids = append(gids, g.Id)
		}
	}
	if len(gids) == 0 {
		return
	}
	h, err := client.Health(gids, true)
	if err != nil {
		log.DebugErrorf(err, "rpc targeted health probe failed, keep the cached stats")
		return
	}
	if h == nil || h.Servers == nil {
		return
	}
	hc.health = h.Servers
	probed := make(map[int]bool, len(gids))
	for _, gid := range gids {
		probed[gid] = true
	}
	for _, g := range hc.groups {
		if !probed[g.Id] || len(g.Servers) == 0 {
			continue
		}
		for i, addr := range g.Servers {
			hc.sstatus[addr] = healthServerStatus(h.Servers[addr], i, g.Servers[0])
		}
	}
}

// healthServerStatus mirrors the per-server classification on a ServerHealth.
// A nil or Missing sample maps to CodeMissing: absent data must never be
// mistaken for a healthy (or synced, promotable) node.
func healthServerStatus(h *topom.ServerHealth, i int, master string) int {
	switch {
	case h == nil || h.Missing:
		return CodeMissing
	case h.Timeout:
		return CodeTimeout
	case h.Error != "":
		return CodeError
	}
	if i == 0 {
		if h.MasterAddr != "" {
			return CodeSyncError
		}
		return CodeSyncReady
	}
	if h.MasterAddr != master {
		return CodeSyncError
	}
	switch h.MasterLinkStatus {
	case "up":
		return CodeSyncReady
	case "down":
		return CodeSyncBroken
	default:
		return CodeSyncError
	}
}

// masterLinkDownSince prefers the value re-probed in this cycle and falls back
// to the steady-state sample of this cycle.
func (hc *HealthyChecker) masterLinkDownSince(addr string) (int, error) {
	if h := hc.health[addr]; h != nil && !h.Missing {
		return int(h.MasterLinkDownSinceSeconds), nil
	}
	h := hc.serverHealth[addr]
	if h == nil || h.Missing || h.Timeout || h.Error != "" {
		return 0, fmt.Errorf("no stats for %s", addr)
	}
	return int(h.MasterLinkDownSinceSeconds), nil
}

// masterFaulty reports whether a group's master needs attention. Such a group
// is repaired by promoting a slave, never by deleting its slaves in the same
// cycle, so the two repairs of one group cannot race.
func (hc *HealthyChecker) masterFaulty(g *topom.GroupHealth) bool {
	if len(g.Servers) == 0 {
		return false
	}
	switch hc.sstatus[g.Servers[0]] {
	case CodeError, CodeMissing, CodeTimeout, CodeSyncError:
		return true
	default:
		return false
	}
}

// Maintains repairs every independent fault it finds in one pass: faulty
// proxies and faulty slaves of healthy-master groups are removed concurrently,
// and groups whose master is down are promoted concurrently. It only returns
// after the repairs of this cycle completed; neither a black-holed slave nor
// one slow repair stalls the others.
func (hc *HealthyChecker) Maintains(client *topom.ApiClient, maxdown int, auth string) {
	hc.probeSuspectedGroups(client)

	var wg sync.WaitGroup

	// remove proxy at state error from codis
	for _, p := range hc.proxies {
		switch hc.pstatus[p.Token] {
		case CodeError, CodeTimeout, CodeMissing:
		default:
			continue
		}
		log.Warnf("try to remove proxy-[%s]", p.AdminAddr)
		wg.Add(1)
		go func(p *topom.ProxyHealth) {
			defer wg.Done()
			defer utils.Recover("remove proxy")
			if err := client.RemoveProxy(p.Token, true); err != nil {
				log.ErrorErrorf(err, "call rpc remove-proxy to dashboard %s failed", p.AdminAddr)
				return
			}
			log.Warnf("try to remove proxy done.")
		}(p)
	}

	// remove server at state error from codis
	for _, g := range hc.groups {
		if hc.masterFaulty(g) {
			continue
		}
		for i, addr := range g.Servers {
			if i == 0 {
				continue
			}
			switch hc.sstatus[addr] {
			case CodeError, CodeMissing, CodeTimeout, CodeSyncError:
			case CodeSyncBroken:
				log.Warnf("slave %s master link down", addr)
				continue
			default:
				continue
			}
			log.Warnf("try to group-del-server to dashboard %s", addr)
			wg.Add(1)
			go func(gid int, addr string) {
				defer wg.Done()
				defer utils.Recover("group-del-server")
				if err := client.GroupDelServer(gid, addr); err != nil {
					log.ErrorErrorf(err, "call rpc group-del-server to dashboard %s failed", addr)
					return
				}
				log.Debugf("call rpc group-del-server OK")
				// try to shutdown codis-server as slave in error state
				log.Warnf("try to shutdown codis-server(slave) %s", addr)
				shutdownServerAsync(addr, auth)
			}(g.Id, addr)
		}
	}

	// promote group server
	for _, g := range hc.groups {
		if !hc.masterFaulty(g) {
			continue
		}
		wg.Add(1)
		go func(g *topom.GroupHealth) {
			defer wg.Done()
			defer utils.Recover("promote group")
			hc.promoteGroup(client, g, maxdown)
		}(g)
	}

	wg.Wait()
}

// promoteGroup promotes one healthy slave when the group's master is down. It
// keeps the existing safety rules: a group that is already promoting is left
// alone (no double promote), and an unhealthy or data-less slave is never
// picked.
func (hc *HealthyChecker) promoteGroup(client *topom.ApiClient, g *topom.GroupHealth, maxdown int) {
	if len(g.Servers) == 0 {
		return
	}
	switch hc.sstatus[g.Servers[0]] {
	case CodeMissing, CodeError, CodeTimeout:
	default:
		return
	}
	var synced int
	var picked, picked2 = 0, 0
	var mindown, mindown2 = maxdown + 1, 65535
	for i := 1; i < len(g.Servers); i++ {
		var addr = g.Servers[i]
		switch hc.sstatus[addr] {
		case CodeSyncReady:
			synced++
		case CodeSyncBroken:
			n, err := hc.masterLinkDownSince(addr)
			if err != nil {
				log.WarnErrorf(err, "try to get %s master_link_down_since_seconds failed", addr)
				continue
			}
			if n >= 0 && n < mindown {
				picked, mindown = i, n
			}
			if picked == 0 && n >= 0 && n < mindown2 {
				picked2, mindown2 = i, n
			}
		case CodeSyncError:
			if picked == 0 && picked2 == 0 {
				picked2 = i
			}
		}
	}
	switch {
	case picked == 0 && picked2 == 0:
		log.Warnf("try to promote group-[%d], but synced = %d & picked = %d & picked2 = %d, giveup", g.Id, synced, picked, picked2)
	case g.Promoting != "":
		log.Warnf("try to promote group-[%d], but group is promoting = %s, please fix it manually", g.Id, g.Promoting)
	case picked > 0 || picked2 > 0:
		var pick int
		if picked > 0 {
			pick = picked
		} else {
			pick = picked2
		}
		var slave = g.Servers[pick]
		log.Warnf("try to promote group-[%d] with slave %s", g.Id, slave)
		if err := client.GroupPromoteServer(g.Id, slave); err != nil {
			log.ErrorErrorf(err, "rpc promote server failed")
		}
		log.Warnf("done.")
	}
}
