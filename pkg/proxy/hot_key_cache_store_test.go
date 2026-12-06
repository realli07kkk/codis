// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

// store caches value for the tests that drive the cache directly instead of
// through a Router. Such an entry carries no routing claim (slotVersion 0), so
// no Router lookup can ever serve it by accident.
//
// This helper exists only in test binaries on purpose: production code must go
// through storeClaimed with the token's claim, and the compiler enforces that
// because store does not exist outside _test.go.
func (c *HotKeyCache) store(k hotKeyCacheKey, slot int, value []byte, now int64) {
	c.storeClaimed(k, slot, 0, value, now)
}
