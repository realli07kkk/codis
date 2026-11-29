#include "server.h"

/* ==========================================================================
 * Codis: CRC32/1024 slot model support.
 *
 * Only the tag-index half of src/slots.c lives here yet; the SLOTS* commands
 * are ported in a later batch. The keyspace itself is partitioned by
 * getKVStoreIndexForKey() returning the Codis slot under slot_count_bits = 10,
 * so the only extra per-DB state is serverDb.codis_tagged_keys: keys carrying
 * a {...} hash tag, ordered by the full CRC32 of the tag-or-key with an owned
 * sds copy of the key as element.
 *
 * The Redis 8 patch used a zskiplist here. Valkey 9 replaced zskiplists with
 * the fbtree-backed OrderedIndex (src/ordered_index.c), so the equivalent
 * ordered (score, element) index is used instead. Semantics are unchanged:
 * score = full CRC32, element = key name, duplicates are suppressed by the
 * caller-side existence check, and every helper is a no-op when Codis mode is
 * disabled.
 *
 * Every helper here is called from the main thread only, except
 * codisTagIndexFree(), which may also run on a lazy-free BIO thread.
 * ========================================================================== */

/* --------------------------------------------------------------------------
 * CRC32 (IEEE, reflected polynomial 0xEDB88320). This must match Go's
 * crc32.ChecksumIEEE, which is what pkg/proxy/mapper.go Hash() uses to derive
 * the 1024 slots, so the table is built exactly like the Redis 8 crc32.c.
 * -------------------------------------------------------------------------- */
#define CODIS_CRC32_IEEE_POLY 0xedb88320

static uint32_t codisCrc32tab[256];
static int codisCrc32tabReady = 0;

static void codisCrc32TabInit(void) {
    for (int i = 0; i < 256; i++) {
        uint32_t crc = i;
        for (int j = 0; j < 8; j++) {
            if (crc & 1) {
                crc = (crc >> 1) ^ CODIS_CRC32_IEEE_POLY;
            } else {
                crc = crc >> 1;
            }
        }
        codisCrc32tab[i] = crc;
    }
    codisCrc32tabReady = 1;
}

uint32_t codisCrc32Checksum(const char *buf, size_t len) {
    /* Lazily built so no init ordering is required; the first caller is
     * always on the main thread (startup, command execution or RDB load). */
    if (!codisCrc32tabReady) codisCrc32TabInit();

    uint32_t crc = 0xffffffffu; /* same as ~0 passed to the Redis 8 update */
    for (size_t i = 0; i < len; i++) {
        crc = codisCrc32tab[(uint8_t)(crc ^ (uint8_t)buf[i])] ^ (crc >> 8);
    }
    return ~crc;
}

/* Return the tag-index item holding 'key' at score 'crc', or NULL.
 *
 * Codis: every key of one hash tag shares the score (the tag's full CRC32), so
 * a score-range seek followed by an element walk would touch every same-tag
 * key -- O(K) per delete with K same-tag keys, O(K^2) for deleting all of them.
 * Seek by (score, element) instead: one descent, no scan (Redis 8 does the same
 * with zslDeleteByScoreAndElement). */
static OrderedIndexItem *codisTagIndexFind(OrderedIndex *index, sds key, uint32_t crc) {
    if (!index) return NULL;

    OrderedIndexIterator it;
    orderedIndexInitIterator(&it, index);
    OrderedIndexItem *item =
        orderedIndexSeekToScoreAndElement(&it, (double)crc, (const char *)key, sdslen(key));
    /* The iterator borrows tree pages; detach before the tree is modified. */
    orderedIndexResetIterator(&it);
    return item;
}

static int codisTagIndexContains(OrderedIndex *index, sds key, uint32_t crc) {
    return codisTagIndexFind(index, key, crc) != NULL;
}

static void codisTagIndexAddNoCheck(serverDb *db, sds key, codisHashInfo info) {
    /* The index owns a private copy of the key name. */
    orderedIndexInsert(db->codis_tagged_keys, (double)info.crc, (const char *)key, sdslen(key));
}

OrderedIndex *codisTagIndexCreate(void) {
    /* NULL keeps every helper a cheap no-op when Codis mode is disabled. */
    return server.codis_enabled ? orderedIndexCreate() : NULL;
}

void codisTagIndexFree(OrderedIndex *index) {
    if (index) orderedIndexFree(index);
}

void codisTagIndexReset(serverDb *db) {
    if (!server.codis_enabled) return;
    codisTagIndexFree(db->codis_tagged_keys);
    db->codis_tagged_keys = codisTagIndexCreate();
}

void codisTagIndexAdd(serverDb *db, sds key) {
    if (!server.codis_enabled || !db->codis_tagged_keys) return;

    codisHashInfo info = codisHashInfoForKey(key, sdslen(key));
    if (!info.has_tag) return;
    if (codisTagIndexContains(db->codis_tagged_keys, key, info.crc)) return;
    codisTagIndexAddNoCheck(db, key, info);
}

void codisTagIndexDelete(serverDb *db, sds key) {
    if (!server.codis_enabled || !db->codis_tagged_keys) return;

    codisHashInfo info = codisHashInfoForKey(key, sdslen(key));
    if (!info.has_tag) return;
    OrderedIndexItem *item = codisTagIndexFind(db->codis_tagged_keys, key, info.crc);
    if (item) orderedIndexDelete(db->codis_tagged_keys, item);
}

void codisTagIndexRebuild(serverDb *db) {
    if (!server.codis_enabled || !db) return;

    codisTagIndexReset(db);
    kvstoreIterator *kvs_it = kvstoreIteratorInit(db->keys, HASHTABLE_ITER_SAFE);
    void *next;
    while (kvstoreIteratorNext(kvs_it, &next)) {
        robj *o = next;
        sds key = objectGetKey(o);
        codisHashInfo info = codisHashInfoForKey(key, sdslen(key));
        /* Keys in a keyspace are unique, so no existence check is needed. */
        if (info.has_tag) codisTagIndexAddNoCheck(db, key, info);
    }
    kvstoreIteratorRelease(kvs_it);
}

unsigned long codisTagIndexLength(const serverDb *db) {
    if (!db || !db->codis_tagged_keys) return 0;
    return orderedIndexLength(db->codis_tagged_keys);
}

/* Full diagnostic scan of the current DB: keyspace -> index -> keyspace.
 * Returns C_OK when they agree, otherwise C_ERR with a description of the
 * first inconsistency in *err. */
int codisTagIndexAssert(serverDb *db, sds *err) {
    size_t tagged_keys = 0;

    if (!server.codis_enabled) {
        if (err) *err = sdsnew("codis mode is not enabled");
        return C_ERR;
    }
    if (!db->codis_tagged_keys) {
        if (err) *err = sdsnew("codis tag index is not initialized");
        return C_ERR;
    }

    /* (a) every key of this DB sits in the hashtable of its Codis slot -- the
     * D4 check: the keyspace partitioning must agree with codisHashSlot(). It
     * covers untagged keys as well, whose slot comes from the whole key name. */
    kvstoreIterator *kvs_it = kvstoreIteratorInit(db->keys, HASHTABLE_ITER_SAFE);
    void *next;
    while (kvstoreIteratorNext(kvs_it, &next)) {
        robj *o = next;
        sds key = objectGetKey(o);
        codisHashInfo info = codisHashInfoForKey(key, sdslen(key));

        int dict_index = kvstoreIteratorGetCurrentHashtableIndex(kvs_it);
        if (dict_index != (int)info.slot) {
            kvstoreIteratorRelease(kvs_it);
            if (err) {
                sds keyrepr = sdscatrepr(sdsempty(), key, sdslen(key));
                *err = sdscatprintf(sdsempty(),
                                    "key %s found in dict index %d but codis slot is %d (crc=%u)",
                                    keyrepr, dict_index, (int)info.slot, info.crc);
                sdsfree(keyrepr);
            }
            return C_ERR;
        }

        /* (b) every tagged key of the keyspace is indexed at the right score. */
        if (!info.has_tag) continue;
        tagged_keys++;

        OrderedIndexItem *item = codisTagIndexFind(db->codis_tagged_keys, key, info.crc);
        if (!item) {
            kvstoreIteratorRelease(kvs_it);
            if (err) {
                sds keyrepr = sdscatrepr(sdsempty(), key, sdslen(key));
                *err = sdscatprintf(sdsempty(),
                                    "codis tag index is missing tagged key %s (crc=%u, slot=%u)",
                                    keyrepr, info.crc, info.slot);
                sdsfree(keyrepr);
            }
            return C_ERR;
        }
        if (orderedIndexItemGetScore(item) != (double)info.crc) {
            kvstoreIteratorRelease(kvs_it);
            if (err) {
                sds keyrepr = sdscatrepr(sdsempty(), key, sdslen(key));
                *err = sdscatprintf(sdsempty(),
                                    "codis tag index has wrong score for key %s: %f != crc %u",
                                    keyrepr, orderedIndexItemGetScore(item), info.crc);
                sdsfree(keyrepr);
            }
            return C_ERR;
        }
    }
    kvstoreIteratorRelease(kvs_it);

    if (codisTagIndexLength(db) != tagged_keys) {
        if (err) {
            *err = sdscatprintf(sdsempty(),
                                "codis tag index length mismatch: index=%lu keyspace=%zu",
                                codisTagIndexLength(db), tagged_keys);
        }
        return C_ERR;
    }

    /* (b) every indexed element is a live key of this DB that carries a tag. */
    OrderedIndexIterator it;
    OrderedIndexItem *item;
    orderedIndexInitIterator(&it, db->codis_tagged_keys);
    while ((item = orderedIndexNext(&it)) != NULL) {
        const char *ele;
        size_t elelen;
        orderedIndexItemGetElement(item, &ele, &elelen);
        codisHashInfo info = codisHashInfoForKey(ele, elelen);
        /* The element is a raw pointer into the packed index item, not an sds,
         * so build one for the keyspace lookup. This is a diagnostic scan, so
         * the allocation is acceptable. */
        sds elekey = sdsnewlen(ele, elelen);
        robj *val = dbFind(db, elekey);
        int ok = val && info.has_tag && orderedIndexItemGetScore(item) == (double)info.crc;
        if (!ok) {
            orderedIndexResetIterator(&it);
            if (err) {
                sds keyrepr = sdscatrepr(sdsempty(), ele, elelen);
                if (!val) {
                    *err = sdscatprintf(sdsempty(),
                                        "codis tag index holds key %s that is not in the keyspace",
                                        keyrepr);
                } else if (!info.has_tag) {
                    *err = sdscatprintf(sdsempty(),
                                        "codis tag index holds key %s that has no hash tag", keyrepr);
                } else {
                    *err = sdscatprintf(sdsempty(),
                                        "codis tag index has wrong score for key %s", keyrepr);
                }
                sdsfree(keyrepr);
            }
            sdsfree(elekey);
            return C_ERR;
        }
        sdsfree(elekey);
    }
    orderedIndexResetIterator(&it);

    return C_OK;
}
