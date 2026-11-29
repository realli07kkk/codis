// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

// valkeyCommandSpecs lists the Valkey 9.2 commands accepted by the proxy.
// Every command listed here takes its single key as argv[1], so the default
// getHashKey index routes them without any extra handling. Write flags are
// taken from the WRITE/READONLY command flags of the server's command JSON.
var valkeyCommandSpecs = map[string]OpFlag{
	// string
	"DELIFEQ": FlagWrite,
	"INCREX":  FlagWrite,

	// Path Hash write commands
	"PHDEL":     FlagWrite,
	"PHMSET":    FlagWrite,
	"PHPATHDEL": FlagWrite,
	"PHSET":     FlagWrite,

	// Path Hash read commands. The SCAN-family commands are cursor-based
	// (iterator state lives on the server), so they must stay on the primary
	// like HSCAN/SSCAN/ZSCAN.
	"PHGET":        0,
	"PHGETALL":     0,
	"PHMGET":       0,
	"PHPATHCOUNT":  0,
	"PHPATHEXISTS": 0,
	"PHPATHSCAN":   FlagMasterOnly,
	"PHPREFIXES":   0,
	"PHSCAN":       FlagMasterOnly,
}

// valkeyDeniedCommandSpecs lists Valkey commands the proxy rejects on purpose.
var valkeyDeniedCommandSpecs = map[string]OpFlag{
	// MSETEX takes numkeys as argv[1] (key_specs use find_keys/keynum), so the
	// generic unknown-command path would hash it and route a multi-key write to
	// a single shard. Reject it until same-slot validation is implemented.
	"MSETEX": FlagNotAllow,
}

func registerValkeyCommandOps(table map[string]OpInfo) {
	for name, flag := range valkeyCommandSpecs {
		table[name] = OpInfo{Name: name, Flag: flag}
	}
	for name, flag := range valkeyDeniedCommandSpecs {
		table[name] = OpInfo{Name: name, Flag: flag}
	}
}
