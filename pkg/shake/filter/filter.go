package filter

import (
	"fmt"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
	"slices"
	"strings"
	"sync"
)

// KeyAllowed 与普通过滤复用同一规则，供分片和重建校验使用。
func KeyAllowed(key string) bool { return !blockKeyFilter(key) && allowKeyFilter(key) }

// Filter returns:
// - true if the entry should be processed
// - false if it should be filtered out
func Filter(e *entry.Entry) bool {
	if !slotFilter(e) {
		return false
	}

	// Check if the database matches any of the allowed databases
	if len(config.Opt.Filter.AllowDB) > 0 {
		if !slices.Contains(config.Opt.Filter.AllowDB, e.DbId) {
			return false
		}
	}
	// Check if the database matches any of the blocked databases
	if len(config.Opt.Filter.BlockDB) > 0 {
		if slices.Contains(config.Opt.Filter.BlockDB, e.DbId) {
			return false
		}
	}

	// Check if the command matches any of the allowed commands
	// 超大对象拆出的各条写命令按同一个快照对象处理，避免只过滤其中一部分。
	command := e.CmdName
	if e.Snapshot {
		command = "RESTORE"
	}
	if len(config.Opt.Filter.AllowCommand) > 0 {
		if !slices.Contains(config.Opt.Filter.AllowCommand, command) {
			return false
		}
	}
	// Check if the command matches any of the blocked commands
	if len(config.Opt.Filter.BlockCommand) > 0 {
		if slices.Contains(config.Opt.Filter.BlockCommand, command) {
			return false
		}
	}

	// Check if the command group matches any of the allowed command groups
	if len(config.Opt.Filter.AllowCommandGroup) > 0 {
		if !slices.Contains(config.Opt.Filter.AllowCommandGroup, e.Group) {
			return false
		}
	}
	// Check if the command group matches any of the blocked command groups
	if len(config.Opt.Filter.BlockCommandGroup) > 0 {
		if slices.Contains(config.Opt.Filter.BlockCommandGroup, e.Group) {
			return false
		}
	}

	for _, key := range e.Keys {
		if !KeyAllowed(key) {
			return false
		}
	}
	return true
}

// Apply 为可独立投影的多键命令保留匹配的键，其余混合范围操作必须显式失败。
func Apply(e *entry.Entry, transactional bool) (bool, error) {
	if len(e.Keys) < 2 {
		return Filter(e), nil
	}
	criteria := *e
	criteria.Keys = nil
	if !Filter(&criteria) {
		return false, nil
	}
	kept := 0
	for _, k := range e.Keys {
		if KeyAllowed(k) {
			kept++
		}
	}
	if kept == 0 || kept == len(e.Keys) {
		return kept != 0, nil
	}
	if transactional || (e.CmdName != "DEL" && e.CmdName != "UNLINK" && e.CmdName != "MSET") {
		return false, fmt.Errorf("%s mixes included and excluded keys", e.CmdName)
	}
	args := []string{e.Argv[0]}
	for i, key := range e.Keys {
		if !KeyAllowed(key) {
			continue
		}
		args = append(args, key)
		if e.CmdName == "MSET" {
			args = append(args, e.Argv[e.KeyIndexes[i]])
		}
	}
	e.Argv = args
	e.ParseWithoutSlots()
	return true, nil
}

// blockKeyFilter is block key? default false
func blockKeyFilter(key string) bool {
	if len(config.Opt.Filter.BlockKeyRegex) == 0 &&
		len(config.Opt.Filter.BlockKeyPrefix) == 0 &&
		len(config.Opt.Filter.BlockKeySuffix) == 0 &&
		len(config.Opt.Filter.BlockKeys) == 0 {
		return false
	}
	if slices.Contains(config.Opt.Filter.BlockKeys, key) {
		return true
	}
	if blockKeyMatch(config.Opt.Filter.BlockKeyRegex, key) {
		return true
	}
	for _, prefix := range config.Opt.Filter.BlockKeyPrefix {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	for _, suffix := range config.Opt.Filter.BlockKeySuffix {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}

	return false
}

// allowKeyFilter is allow key? default true
func allowKeyFilter(key string) bool {
	if len(config.Opt.Filter.AllowKeyRegex) == 0 &&
		len(config.Opt.Filter.AllowKeyPrefix) == 0 &&
		len(config.Opt.Filter.AllowKeySuffix) == 0 &&
		len(config.Opt.Filter.AllowKeys) == 0 {
		return true
	}

	if slices.Contains(config.Opt.Filter.AllowKeys, key) {
		return true
	}
	// If the RE matches, there is no need to iterate over the others
	if allowKeyMatch(config.Opt.Filter.AllowKeyRegex, key) {
		return true
	}

	for _, prefix := range config.Opt.Filter.AllowKeyPrefix {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	for _, suffix := range config.Opt.Filter.AllowKeySuffix {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}
	return false
}

var (
	blockListOnce        sync.Once
	blockListKeyPatterns *KeysPattern
)

// blockKeyMatch
func blockKeyMatch(regList []string, key string) bool {
	blockListOnce.Do(func() {
		var err error
		blockListKeyPatterns, err = NewKeysPattern(regList)
		if err != nil {
			log.Panicf("%s,conf.Options.BlockKeyRegex[%+v]", err, regList)
		}
	})

	return blockListKeyPatterns.MatchKey(key)
}

var (
	allowOnce            sync.Once
	allowListKeyPatterns *KeysPattern
)

// allowKeyMatch
func allowKeyMatch(regList []string, key string) bool {
	if len(regList) == 1 {
		first := regList[0]
		if first == "*" || first == ".*" || first == "^.*$" {
			return true
		}
	}
	allowOnce.Do(func() {
		var err error
		allowListKeyPatterns, err = NewKeysPattern(regList)
		if err != nil {
			log.Panicf("%s,conf.Options.AllowKeyRegex[%+v]", err, regList)
		}
	})

	return allowListKeyPatterns.MatchKey(key)
}
