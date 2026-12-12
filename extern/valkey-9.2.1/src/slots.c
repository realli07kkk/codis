#include "server.h"
#include "cluster.h"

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

/* ==========================================================================
 * Codis: SLOTS* commands, synchronous family.
 *
 * Ported from the Redis 8 codis-server tree (src/slots.c) through the Valkey
 * 9 object/kvstore API. Command names, arities, flags, ACL categories, reply
 * shapes and error strings stay byte-identical: the Codis proxy
 * (pkg/utils/redis/client.go, pkg/proxy/session.go) parses them verbatim.
 * The asynchronous family (SLOTSMGRT*-ASYNC*, SLOTSRESTORE-ASYNC*) is out of
 * scope here and lives in a later batch.
 * ========================================================================== */

/* Codis: reply/argument errors must stay identical to the Redis 8 tree. */
static int codisParseSlot(client *c, robj *obj, int *slot) {
    long long val;

    if (getLongLongFromObjectOrReply(c, obj, &val, NULL) != C_OK) return C_ERR;
    if (val < 0 || val >= CODIS_SLOTS) {
        addReplyErrorFormat(c, "invalid slot number = %lld", val);
        return C_ERR;
    }
    *slot = (int)val;
    return C_OK;
}

static int codisParseSlotCount(client *c, robj *obj, int *count) {
    long long val;

    if (getLongLongFromObjectOrReply(c, obj, &val, NULL) != C_OK) return C_ERR;
    if (val < 0) {
        addReplyErrorFormat(c, "invalid slot count = %lld", val);
        return C_ERR;
    }
    /* Codis clamps an overlarge SLOTSINFO count instead of returning an error. */
    *count = val > CODIS_SLOTS ? CODIS_SLOTS : (int)val;
    return C_OK;
}

static int codisSlotKeyCount(serverDb *db, int slot, unsigned long *count) {
    if (slot < 0 || slot >= CODIS_SLOTS) return C_ERR;
    *count = kvstoreHashtableSize(db->keys, slot);
    return C_OK;
}

typedef struct codisSlotScanData {
    list *keys;
    unsigned long sampled;
} codisSlotScanData;

static void codisSdsFreeVoid(void *ptr) {
    sdsfree(ptr);
}

static void codisRobjDecrRefCountVoid(void *ptr) {
    decrRefCount(ptr);
}

static void codisSlotScanCallback(void *privdata, void *entry, int didx) {
    UNUSED(didx);
    codisSlotScanData *data = privdata;
    robj *o = entry;
    listAddNodeTail(data->keys, sdsdup(objectGetKey(o)));
    data->sampled++;
}

static void codisSlotCollectKeyCallback(void *privdata, void *entry, int didx) {
    UNUSED(didx);
    list *keys = privdata;
    robj *o = entry;
    sds key = objectGetKey(o);
    listAddNodeTail(keys, createStringObject(key, sdslen(key)));
}

/* Codis: key access required by the migration and bulk-delete commands, matching
 * the RW/ACCESS/DELETE key specs of the Redis 8 tree. */
#define CODIS_KEY_MIGRATE_PERM (CMD_KEY_RW | CMD_KEY_ACCESS | CMD_KEY_DELETE)

/* Codis: the slot/tag commands act on keys the command arguments never name (a
 * whole slot or a tag group), so the key half of processCommand()'s ACL check
 * has to be repeated here. ACLUserCheckKeyPerm() cannot do that: it passes as
 * soon as ANY selector allows the key, independently of the selector that
 * granted the command, so a multi-selector user could stitch permission from
 * different selectors (one grants the command and ~a:*, another only ~b:*) and
 * delete or migrate a slot holding both a:* and b:* keys. Instead all affected
 * keys are checked through ACLCheckAllUserCommandPerm(), which requires ONE
 * selector to allow the command, the database and every key together: the
 * executing command is copied shallowly with a single synthetic key spec that
 * names all of them, so the per-selector walk in acl.c
 * (ACLSelectorCheckCmd()/ACLSelectorCheckKey()) runs untouched.
 *
 * Returns an ACL_* code; *idxptr, when not NULL, receives 0 for a command, DB
 * or channel failure or the 1-based position of the first key no single
 * selector covers together with the command. Exported: the batch-4 async
 * family (slots_async.c) reuses it for its slot/tag batches. */
int codisAclCheckBulkCommand(client *c, robj **keys, int nkeys, int keyspec_flags, int *idxptr) {
    struct serverCommand bulkcmd = *c->cmd;
    keySpec spec = {
        .flags = keyspec_flags,
        .begin_search_type = KSPEC_BS_INDEX,
        .bs.index.pos = 1,
        .find_keys_type = KSPEC_FK_RANGE,
        .fk.range.lastkey = -1,
        .fk.range.keystep = 1,
        .fk.range.limit = 0,
    };
    robj **bulk_argv = zmalloc(sizeof(robj *) * (nkeys + 1));
    int idx = 0;
    int retval;

    bulk_argv[0] = c->argv[0];
    for (int i = 0; i < nkeys; i++) bulk_argv[i + 1] = keys[i];

    bulkcmd.key_specs = &spec;
    bulkcmd.key_specs_num = 1;
    /* The synthetic spec alone decides which argv entries are keys; the real
     * command's routing getkeys callback must not interfere. */
    bulkcmd.getkeys_proc = NULL;

    int dbid = (c->flag.multi && c->cmd->proc != execCommand) ? c->mstate->transaction_db_id : c->db->id;
    retval = ACLCheckAllUserCommandPerm(c->user, &bulkcmd, bulk_argv, nkeys + 1, dbid, &idx);
    zfree(bulk_argv);
    if (idxptr != NULL) *idxptr = idx;
    return retval;
}

/* Codis: reply with the same NOPERM error text and ACL log entry
 * processCommand() produces (server.c) for an ACL denial of the executing
 * command, and return C_ERR. 'idx' is the bulk index returned by
 * codisAclCheckBulkCommand(). Exported for the async family. */
int codisReplyAclDenial(client *c, int acl_retval, int idx, robj **keys, int nkeys) {
    robj *errored = (idx > 0 && idx <= nkeys) ? keys[idx - 1] : c->argv[0];
    sds msg = getAclErrorMessage(acl_retval, c->user, c->cmd, objectGetVal(errored), 0);
    addReplyErrorFormat(c, "-NOPERM %s", msg);
    /* addACLLogEntry() takes over 'object'; NULL lets it derive the command or
     * DB object from c->cmd, exactly like processCommand(). */
    addACLLogEntry(c, acl_retval, ACL_LOG_CTX_TOPLEVEL, 0, NULL,
                   acl_retval == ACL_DENIED_KEY ? sdsdup(objectGetVal(errored)) : NULL);
    sdsfree(msg);
    return C_ERR;
}

/* Codis: single entry point for the migration and bulk-delete commands. All
 * keys affected by the command are checked in one shot, before anything is
 * deleted on this side or sent to the target. Exported: the batch-4 async
 * family runs the same one-selector rule over its slot/tag batches. */
int codisCheckBulkPerm(client *c, robj **keys, int nkeys, uint64_t flags) {
    int idx = 0;
    int acl_retval = codisAclCheckBulkCommand(c, keys, nkeys, (int)flags, &idx);
    if (acl_retval == ACL_OK) return C_OK;
    return codisReplyAclDenial(c, acl_retval, idx, keys, nkeys);
}

void slotshashkeyCommand(client *c) {
    addReplyArrayLen(c, c->argc - 1);
    for (int i = 1; i < c->argc; i++) {
        sds key = objectGetVal(c->argv[i]);
        codisHashInfo info = codisHashInfoForKey(key, sdslen(key));
        addReplyLongLong(c, info.slot);
    }
}

void slotsinfoCommand(client *c) {
    int beg = 0;
    int end = CODIS_SLOTS;
    int count = CODIS_SLOTS;
    int non_empty = 0;

    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }
    if (c->argc > 3) {
        addReplyErrorFormat(c, "wrong number of arguments for '%s' command", c->cmd->fullname);
        return;
    }
    if (c->argc >= 2 && codisParseSlot(c, c->argv[1], &beg) != C_OK) return;
    if (c->argc >= 3 && codisParseSlotCount(c, c->argv[2], &count) != C_OK) return;
    if (count < CODIS_SLOTS - beg) end = beg + count;

    for (int i = beg; i < end; i++) {
        unsigned long size;
        if (codisSlotKeyCount(c->db, i, &size) != C_OK) continue;
        if (size != 0) non_empty++;
    }

    addReplyArrayLen(c, non_empty);
    for (int i = beg; i < end; i++) {
        unsigned long size;
        if (codisSlotKeyCount(c->db, i, &size) != C_OK) continue;
        if (size == 0) continue;
        addReplyArrayLen(c, 2);
        addReplyLongLong(c, i);
        addReplyLongLong(c, size);
    }
}

void slotsscanCommand(client *c) {
    int slot;
    unsigned long long cursor;
    unsigned long count = 10;

    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }
    if (c->argc != 3 && c->argc != 5) {
        addReplyErrorFormat(c, "wrong number of arguments for '%s' command", c->cmd->fullname);
        return;
    }
    if (codisParseSlot(c, c->argv[1], &slot) != C_OK) return;
    if (parseScanCursorOrReply(c, objectGetVal(c->argv[2]), &cursor) == C_ERR) return;
    if (c->argc == 5) {
        if (strcasecmp(objectGetVal(c->argv[3]), "count") != 0) {
            addReplyError(c, "syntax error");
            return;
        }
        long parsed_count;
        if (getLongFromObjectOrReply(c, c->argv[4], &parsed_count, NULL) != C_OK) return;
        if (parsed_count < 1) {
            addReplyError(c, "syntax error");
            return;
        }
        count = (unsigned long)parsed_count;
    }

    codisSlotScanData data = {
        .keys = listCreate(),
        .sampled = 0,
    };
    listSetFreeMethod(data.keys, codisSdsFreeVoid);
    unsigned long maxiterations = count * 10;
    do {
        /* Codis: the slot is a single kvstore hashtable, so the scan range is
         * both the first and the last index. */
        cursor = kvstoreScan(c->db->keys, cursor, slot, slot, codisSlotScanCallback, NULL, &data);
    } while (cursor != 0 && maxiterations-- && data.sampled < count);

    addReplyArrayLen(c, 2);
    addReplyBulkLongLong(c, cursor);
    addReplyArrayLen(c, listLength(data.keys));
    listNode *node;
    while ((node = listFirst(data.keys)) != NULL) {
        sds key = listNodeValue(node);
        addReplyBulkCBuffer(c, key, sdslen(key));
        listDelNode(data.keys, node);
    }
    listRelease(data.keys);
}

void slotsdelCommand(client *c) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }
    if (c->argc < 2) {
        addReplyErrorFormat(c, "wrong number of arguments for '%s' command", c->cmd->fullname);
        return;
    }

    int nslots = c->argc - 1;
    int *slots = zmalloc(sizeof(int) * nslots);
    for (int i = 0; i < nslots; i++) {
        if (codisParseSlot(c, c->argv[i + 1], &slots[i]) != C_OK) {
            zfree(slots);
            return;
        }
    }

    /* Codis: collect every key of every requested slot before deleting
     * anything, so an ACL key denial can still leave the keyspace untouched.
     * The scan callbacks stay read-only: the deletions happen once the whole
     * key set is known and authorized (same split as the Redis 8 tree). */
    list *keys = listCreate();
    listSetFreeMethod(keys, codisRobjDecrRefCountVoid);
    for (int i = 0; i < nslots; i++) {
        unsigned long long cursor = 0;
        do {
            cursor = kvstoreScan(c->db->keys, cursor, slots[i], slots[i], codisSlotCollectKeyCallback,
                                 NULL, keys);
        } while (cursor != 0);
    }

    /* Codis: one selector must allow the command and every key of every
     * requested slot together, or nothing is deleted at all. */
    listIter li;
    listNode *ln;
    int nkeys = (int)listLength(keys);
    robj **bulk = zmalloc(sizeof(robj *) * nkeys);
    int nbulk = 0;
    listRewind(keys, &li);
    while ((ln = listNext(&li)) != NULL) bulk[nbulk++] = listNodeValue(ln);
    if (codisCheckBulkPerm(c, bulk, nbulk, CODIS_KEY_MIGRATE_PERM) != C_OK) {
        zfree(bulk);
        listRelease(keys);
        zfree(slots);
        return;
    }
    zfree(bulk);

    while ((ln = listFirst(keys)) != NULL) {
        robj *key = listNodeValue(ln);
        if (dbSyncDelete(c->db, key)) {
            signalModifiedKey(c, c->db, key);
            server.dirty++;
        }
        listDelNode(keys, ln);
    }
    listRelease(keys);

    addReplyArrayLen(c, nslots);
    for (int i = 0; i < nslots; i++) {
        unsigned long size = 0;
        if (codisSlotKeyCount(c->db, slots[i], &size) != C_OK) size = 0;
        addReplyArrayLen(c, 2);
        addReplyLongLong(c, slots[i]);
        addReplyLongLong(c, size);
    }
    zfree(slots);
}

void slotscheckCommand(client *c) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }
    if (c->argc != 1) {
        addReplyErrorFormat(c, "wrong number of arguments for '%s' command", c->cmd->fullname);
        return;
    }

    /* Codis: codisTagIndexAssert() covers both halves of the Redis 8 check:
     * every key sits in the hashtable of its own Codis slot, and the tag index
     * agrees with the keyspace (membership, score and cardinality). */
    sds err = NULL;
    if (codisTagIndexAssert(c->db, &err) != C_OK) {
        addReplyErrorFormat(c, "codis tag index check failed: %s", err ? err : "unknown error");
        sdsfree(err);
        return;
    }
    addReply(c, shared.ok);
}

/* ===================== Sync migration: common helpers ===================== */

/* Codis: argument parsing matched to the Redis 8 tree, error strings included. */
static int codisParseInt(client *c, robj *obj, int *p) {
    long long v;
    if (getLongLongFromObjectOrReply(c, obj, &v, NULL) != C_OK) return -1;
    if (v < INT_MIN || v > INT_MAX) {
        addReplyError(c, "value is out of range");
        return -1;
    }
    *p = (int)v;
    return 0;
}

static int codisParseTimeout(client *c, robj *obj, int *p) {
    int v;
    if (codisParseInt(c, obj, &v) != 0) return -1;
    if (v < 0) {
        addReplyErrorFormat(c, "invalid timeout = %d", v);
        return -1;
    }
    *p = (v == 0) ? 100 : v;
    return 0;
}

static int codisParsePort(client *c, robj *obj, int *p) {
    long port;
    if (getRangeLongFromObjectOrReply(c, obj, 0, 65535, &port, "invalid port") != C_OK) {
        return -1;
    }
    *p = (int)port;
    return 0;
}

/* ===================== Sync migration: socket cache ====================== */

#define SLOTSMGRT_SOCKET_CACHE_ITEMS 64
#define SLOTSMGRT_SOCKET_CACHE_TTL 15

/* Codis: same shape as the Redis 8 slotsmgrt_sockfd, but the raw fd is a
 * Valkey connection so TLS/proc-title style configuration keeps working. */
typedef struct codisSlotsmgrtSocket {
    connection *conn;
    int db;         /* Target DB currently selected on this connection, -1 if unknown. */
    int authorized; /* Did we already run AUTH on this connection? */
    time_t lasttime;
} codisSlotsmgrtSocket;

/* Codis: file-local cache. The Redis 8 tree initializes it in initServer() and
 * sweeps it from serverCron(); here ownership stays in this file and the sweep
 * is lazy (on every cache lookup) so no other translation unit is touched. */
static dict *codisSlotsmgrtSockets = NULL;

static void codisSlotsmgrtFreeSocketValue(void *privdata, void *val) {
    UNUSED(privdata);
    codisSlotsmgrtSocket *pfd = val;
    if (!pfd) return;
    connClose(pfd->conn);
    zfree(pfd);
}

/* The dict owns both halves of the entry, so dictDelete() frees the socket. */
static void codisSlotsmgrtDictEntryFree(void *entry) {
    dictEntry *de = entry;
    codisSlotsmgrtFreeSocketValue(NULL, de->v.val);
    dictEntryDestructorSdsKey(de);
}

static dictType codisSlotsmgrtDictType = {
    .entryGetKey = dictEntryGetKey,
    .hashFunction = dictSdsHash,
    .keyCompare = dictSdsKeyCompare,
    .entryDestructor = codisSlotsmgrtDictEntryFree,
};

/* Exported so a later batch can hook it from serverCron() like Redis 8. */
void slotsmgrt_cleanup(void) {
    if (codisSlotsmgrtSockets == NULL) return;

    dictIterator *di = dictGetSafeIterator(codisSlotsmgrtSockets);
    dictEntry *de;
    while ((de = dictNext(di)) != NULL) {
        codisSlotsmgrtSocket *pfd = dictGetVal(de);
        if ((server.unixtime - pfd->lasttime) > SLOTSMGRT_SOCKET_CACHE_TTL) {
            serverLog(LL_WARNING, "slotsmgrt: timeout target %s, lasttime = %ld, now = %ld",
                     (char *)dictGetKey(de), pfd->lasttime, server.unixtime);
            dictDelete(codisSlotsmgrtSockets, dictGetKey(de));
        }
    }
    dictReleaseIterator(di);
}

static dict *codisSlotsmgrtSocketCache(void) {
    if (codisSlotsmgrtSockets == NULL) codisSlotsmgrtSockets = dictCreate(&codisSlotsmgrtDictType);
    return codisSlotsmgrtSockets;
}

static sds codisSlotsmgrtSocketName(sds host, int port) {
    sds name = sdsdup(host);
    return sdscatprintf(name, ":%d", port);
}

static void codisSlotsmgrtEvictOldestSocket(dict *cache) {
    dictIterator *di = dictGetIterator(cache);
    dictEntry *de, *oldest = NULL;
    time_t oldest_time = 0;

    while ((de = dictNext(di)) != NULL) {
        codisSlotsmgrtSocket *pfd = dictGetVal(de);
        if (oldest == NULL || pfd->lasttime < oldest_time) {
            oldest = de;
            oldest_time = pfd->lasttime;
        }
    }
    dictReleaseIterator(di);

    if (oldest != NULL) dictDelete(cache, dictGetKey(oldest));
}

static codisSlotsmgrtSocket *codisSlotsmgrtGetSocket(client *c, sds host, int port, int timeout) {
    /* Client is unused: the Redis 8 signature is kept so the call sites match. */
    UNUSED(c);
    dict *cache = codisSlotsmgrtSocketCache();
    sds name = codisSlotsmgrtSocketName(host, port);

    codisSlotsmgrtSocket *pfd = dictFetchValue(cache, name);
    if (pfd != NULL) {
        sdsfree(name);
        pfd->lasttime = server.unixtime;
        return pfd;
    }

    /* Lazy replacement for the serverCron() sweep of the Redis 8 tree. */
    slotsmgrt_cleanup();
    if (dictSize(cache) >= SLOTSMGRT_SOCKET_CACHE_ITEMS) codisSlotsmgrtEvictOldestSocket(cache);

    connection *conn = connCreate(connTypeOfCluster());
    if (connBlockingConnect(conn, host, port, timeout) != C_OK) {
        const char *errstr = connGetLastError(conn);
        serverLog(LL_WARNING, "slotsmgrt: connect to target %s:%d, error = '%s'", host, port,
                 errstr ? errstr : "unknown error");
        addReplyErrorFormat(c, "Can't connect to target node: %s", errstr ? errstr : "unknown error");
        connClose(conn);
        sdsfree(name);
        return NULL;
    }
    serverLog(LL_WARNING, "slotsmgrt: connect to target %s:%d", host, port);

    pfd = zmalloc(sizeof(*pfd));
    pfd->conn = conn;
    pfd->db = -1;
    pfd->authorized = (server.requirepass == NULL && server.codis_migration_auth_pass == NULL) ? 1 : 0;
    pfd->lasttime = server.unixtime;
    dictAdd(cache, name, pfd);
    return pfd;
}

static void codisSlotsmgrtCloseSocket(sds host, int port) {
    if (codisSlotsmgrtSockets == NULL) return;

    sds name = codisSlotsmgrtSocketName(host, port);
    if (dictFetchValue(codisSlotsmgrtSockets, name) == NULL) {
        serverLog(LL_WARNING, "slotsmgrt: close target %s:%d again", host, port);
        sdsfree(name);
        return;
    }
    serverLog(LL_WARNING, "slotsmgrt: close target %s:%d", host, port);
    /* The entry destructor closes the connection and frees the socket. */
    dictDelete(codisSlotsmgrtSockets, name);
    sdsfree(name);
}

/* ===================== Sync migration: core ============================== */

/* Codis: write a buffered RESP command on the cached connection and read one
 * reply line into 'rbuf'. Returns 0 on success, -1 on a socket error (the
 * client error reply has already been sent); 'stage' names the failing step in
 * the log message. */
static int codisSlotsmgrtRoundTrip(client *c, sds host, int port, codisSlotsmgrtSocket *pfd,
                                   rio *cmd, int timeout, const char *stage, int n,
                                   const char *onekey, char *rbuf, size_t rbufsize) {
    sds buf = cmd->io.buffer.ptr;
    size_t pos = 0, towrite;
    ssize_t nwritten = 0;

    while ((towrite = sdslen(buf) - pos) > 0) {
        towrite = (towrite > (64 * 1024) ? (64 * 1024) : towrite);
        nwritten = connSyncWrite(pfd->conn, buf + pos, towrite, timeout);
        if (nwritten != (ssize_t)towrite) {
            const char *errstr = connGetLastError(pfd->conn);
            serverLog(LL_WARNING,
                      "slotsmgrt: writing to target %s:%d, error '%s', nkeys = %d, "
                      "onekey = '%s', cmd.len = %ld, pos = %ld, towrite = %ld",
                      host, port, errstr ? errstr : "unknown error", n, onekey, sdslen(buf),
                      (long)pos, (long)towrite);
            addReplySds(c, sdsnew("-IOERR error or timeout writing to target\r\n"));
            sdsfree(buf);
            return -1;
        }
        pos += nwritten;
    }
    sdsfree(buf);

    if (connSyncReadLine(pfd->conn, rbuf, rbufsize, timeout) <= 0) {
        const char *errstr = connGetLastError(pfd->conn);
        serverLog(LL_WARNING,
                  "slotsmgrt: %s failed, reading from target %s:%d: nkeys = %d, "
                  "onekey = '%s', error = '%s'",
                  stage, host, port, n, onekey, errstr ? errstr : "unknown error");
        addReplySds(c, sdsnew("-IOERR error or timeout reading from target\r\n"));
        return -1;
    }
    return 0;
}

/* Migrate one SLOTSRESTORE batch. The handshake is staged: AUTH and SELECT are
 * each written and acknowledged before the payload is sent, so a rejected
 * SELECT can never leave the target applying the restore in the previously
 * selected DB. One SLOTSRESTORE command carries the whole batch and therefore
 * yields exactly one reply line; the caller drops the local keys only when this
 * returns 0, i.e. only when that reply is +OK.
 * Returns 0 on success, -1 on error (an error reply was already sent). */
static int codisSlotsmgrt(client *c, sds host, int port, codisSlotsmgrtSocket *pfd, int db,
                          int timeout, robj **keys, robj **vals, int n) {
    char *auth_user = server.codis_migration_auth_user;
    char *auth_pass = server.codis_migration_auth_pass;
    if (auth_pass == NULL) {
        auth_user = NULL;
        auth_pass = server.requirepass;
    }

    char rbuf[1024];
    const char *onekey = n > 0 ? objectGetVal(keys[0]) : "(none)";

    /* Stage 1: AUTH. A fresh socket (or one whose AUTH was rejected) has to be
     * authenticated before anything else may be sent on it. */
    if (pfd->authorized == 0 && auth_pass != NULL) {
        rio cmd;
        rioInitWithBuffer(&cmd, sdsempty());
        serverAssertWithInfo(c, NULL, rioWriteBulkCount(&cmd, '*', auth_user != NULL ? 3 : 2));
        serverAssertWithInfo(c, NULL, rioWriteBulkString(&cmd, "AUTH", 4));
        if (auth_user != NULL) {
            serverAssertWithInfo(c, NULL, rioWriteBulkString(&cmd, auth_user, strlen(auth_user)));
        }
        serverAssertWithInfo(c, NULL, rioWriteBulkString(&cmd, auth_pass, strlen(auth_pass)));
        if (codisSlotsmgrtRoundTrip(c, host, port, pfd, &cmd, timeout, "auth", n, onekey, rbuf,
                                    sizeof(rbuf)) != 0) {
            return -1;
        }
        if (rbuf[0] != '+') {
            serverLog(LL_WARNING,
                      "slotsmgrt: auth failed, reading from target %s:%d: nkeys = %d, "
                      "onekey = '%s', response = '%s'",
                      host, port, n, onekey, rbuf);
            addReplyError(c, "error on slotsrestore, auth failed");
            return -1;
        }
        pfd->authorized = 1;
    }

    /* Stage 2: SELECT. pfd->db only moves forward once the target accepted the
     * switch; a rejected or lost SELECT resets it to "unknown" so the next
     * attempt re-sends it instead of writing into the wrong DB. */
    if (pfd->db != db) {
        rio cmd;
        rioInitWithBuffer(&cmd, sdsempty());
        serverAssertWithInfo(c, NULL, rioWriteBulkCount(&cmd, '*', 2));
        serverAssertWithInfo(c, NULL, rioWriteBulkString(&cmd, "SELECT", 6));
        serverAssertWithInfo(c, NULL, rioWriteBulkLongLong(&cmd, db));
        if (codisSlotsmgrtRoundTrip(c, host, port, pfd, &cmd, timeout, "select", n, onekey, rbuf,
                                    sizeof(rbuf)) != 0) {
            pfd->db = -1;
            return -1;
        }
        if (rbuf[0] != '+') {
            serverLog(LL_WARNING,
                      "slotsmgrt: select failed, reading from target %s:%d: nkeys = %d, "
                      "onekey = '%s', response = '%s'",
                      host, port, n, onekey, rbuf);
            pfd->db = -1;
            addReplyError(c, "error on slotsrestore, select failed");
            return -1;
        }
        pfd->db = db;
    }

    /* Stage 3: the payload. */
    {
        rio cmd;
        rioInitWithBuffer(&cmd, sdsempty());
        serverAssertWithInfo(c, NULL, rioWriteBulkCount(&cmd, '*', 1 + 3 * n));
        serverAssertWithInfo(c, NULL, rioWriteBulkString(&cmd, "SLOTSRESTORE", 12));
        for (int i = 0; i < n; i++) {
            robj *key = keys[i];
            robj *val = vals[i];
            long long ttl = 0, expireat = objectGetExpire(val);
            if (expireat != -1) {
                ttl = expireat - commandTimeSnapshot();
                if (ttl < 1) ttl = 1;
            }
            sds skey = objectGetVal(key);
            serverAssertWithInfo(c, NULL, rioWriteBulkString(&cmd, skey, sdslen(skey)));
            serverAssertWithInfo(c, NULL, rioWriteBulkLongLong(&cmd, ttl));
            {
                rio pld;
                createDumpPayload(&pld, val, key, c->db->id);
                sds buf = pld.io.buffer.ptr;
                serverAssertWithInfo(c, NULL, rioWriteBulkString(&cmd, buf, sdslen(buf)));
                sdsfree(buf);
            }
        }
        if (codisSlotsmgrtRoundTrip(c, host, port, pfd, &cmd, timeout, "migration", n, onekey,
                                    rbuf, sizeof(rbuf)) != 0) {
            return -1;
        }
        if (rbuf[0] != '+') {
            serverLog(LL_WARNING,
                      "slotsmgrt: migration failed, reading from target %s:%d: nkeys = %d, "
                      "onekey = '%s', response = '%s'",
                      host, port, n, onekey, rbuf);
            addReplyError(c, "error on slotsrestore, migration failed");
            return -1;
        }
    }

    pfd->lasttime = server.unixtime;
    serverLog(LL_VERBOSE, "slotsmgrt: migrate to %s:%d, nkeys = %d, onekey = '%s'", host, port, n,
              onekey);
    return 0;
}

/* Drop the migrated keys locally and propagate the removal as a single DEL so
 * the replica and the AOF replay the same deletion (Redis 8 semantics). */
static void codisSlotsmgrtRemoveKeys(client *c, robj **keys, int n) {
    robj **propargv = zmalloc(sizeof(robj *) * (n + 1));
    int propargc = 0;

    propargv[propargc++] = shared.del;

    for (int i = 0; i < n; i++) {
        if (dbSyncDelete(c->db, keys[i])) {
            signalModifiedKey(c, c->db, keys[i]);
            server.dirty++;
            propargv[propargc++] = keys[i];
        }
    }

    if (propargc > 1) {
        alsoPropagate(c->db->id, propargv, propargc, PROPAGATE_AOF | PROPAGATE_REPL, c->slot);
        preventCommandPropagation(c);
    }
    zfree(propargv);
}

/* Migrate a single key. Returns -1 on error, >=0 for count migrated. */
static int codisSlotsmgrtOneKey(client *c, sds host, int port, int timeout, robj *key) {
    /* Codis: SLOTSMGRTONE declares its key, but SLOTSMGRTSLOT picks one from the
     * slot keyspace, which the command arguments never mention. */
    robj *one[1] = {key};
    if (codisCheckBulkPerm(c, one, 1, CODIS_KEY_MIGRATE_PERM) != C_OK) return -1;

    codisSlotsmgrtSocket *pfd = codisSlotsmgrtGetSocket(c, host, port, timeout);
    if (pfd == NULL) return -1;

    robj *val = lookupKeyWrite(c->db, key);
    if (val == NULL) return 0;
    robj *keys[] = {key};
    robj *vals[] = {val};
    if (codisSlotsmgrt(c, host, port, pfd, c->db->id, timeout, keys, vals, 1) != 0) {
        codisSlotsmgrtCloseSocket(host, port);
        return -1;
    }
    codisSlotsmgrtRemoveKeys(c, keys, 1);
    return 1;
}

/* Migrate a key with hash-tag awareness: if it carries a {...} tag, every key
 * sharing the same CRC (same tag bucket of the per-DB index) moves together.
 * Returns -1 on error, >=0 for the number of keys migrated. */
static int codisSlotsmgrtTagCommand(client *c, sds host, int port, int timeout, robj *key) {
    sds key_sds = objectGetVal(key);
    codisHashInfo info = codisHashInfoForKey(key_sds, sdslen(key_sds));
    if (!info.has_tag) return codisSlotsmgrtOneKey(c, host, port, timeout, key);
    if (c->db->codis_tagged_keys == NULL) return 0;

    list *l = listCreate();
    listSetFreeMethod(l, codisRobjDecrRefCountVoid);
    {
        /* Collect the whole tag group first: the lookups below may expire keys
         * and therefore mutate the index the iterator walks. */
        OrderedIndexIterator it;
        orderedIndexInitIterator(&it, c->db->codis_tagged_keys);
        orderedIndexSeekToScoreRange(&it, (double)info.crc, (double)info.crc, false, false, 0);
        OrderedIndexItem *item;
        while ((item = orderedIndexNext(&it)) != NULL) {
            if (orderedIndexItemGetScore(item) != (double)info.crc) break;
            const char *ele;
            size_t elelen;
            orderedIndexItemGetElement(item, &ele, &elelen);
            listAddNodeTail(l, createStringObject(ele, elelen));
        }
        orderedIndexResetIterator(&it);
    }

    int max = (int)listLength(l);
    if (max == 0) {
        listRelease(l);
        return 0;
    }

    robj **keys = zmalloc(sizeof(robj *) * max);
    robj **vals = zmalloc(sizeof(robj *) * max);

    int n = 0;
    for (int i = 0; i < max; i++) {
        listNode *head = listFirst(l);
        robj *tagged_key = listNodeValue(head);
        robj *val = lookupKeyWrite(c->db, tagged_key);
        if (val != NULL) {
            keys[n] = tagged_key;
            vals[n] = val;
            n++;
            incrRefCount(tagged_key);
            incrRefCount(val);
        }
        listDelNode(l, head);
    }
    listRelease(l);

    /* Codis: a tag group is all-or-nothing. One selector must allow the command
     * and every member the command is about to move together, checked before a
     * connection is opened, so a single denied key aborts the whole group with
     * nothing migrated on either side. */
    int ret = 0;
    if (codisCheckBulkPerm(c, keys, n, CODIS_KEY_MIGRATE_PERM) != C_OK) {
        ret = -1;
        goto cleanup;
    }

    if (n != 0) {
        codisSlotsmgrtSocket *pfd = codisSlotsmgrtGetSocket(c, host, port, timeout);
        if (pfd == NULL) {
            ret = -1;
        } else if (codisSlotsmgrt(c, host, port, pfd, c->db->id, timeout, keys, vals, n) != 0) {
            codisSlotsmgrtCloseSocket(host, port);
            ret = -1;
        } else {
            codisSlotsmgrtRemoveKeys(c, keys, n);
            ret = n;
        }
    }

cleanup:
    for (int i = 0; i < n; i++) {
        decrRefCount(keys[i]);
        decrRefCount(vals[i]);
    }
    zfree(keys);
    zfree(vals);
    return ret;
}

/* ===================== Sync migration commands =========================== */

typedef int (*codisSlotsmgrtProc)(client *c, sds host, int port, int timeout, robj *key);

static void codisSlotsmgrtKeyCommand(client *c, codisSlotsmgrtProc migrate) {
    /* Codis: the keyspace is only split into one hashtable per slot in Codis
     * mode. Standalone mode has a single hashtable, so every per-slot lookup
     * below would index it with a slot number (kvstore.c hashtables[idx]). */
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }

    sds host = objectGetVal(c->argv[1]);
    int port, timeout;
    if (codisParsePort(c, c->argv[2], &port) != 0) return;
    if (codisParseTimeout(c, c->argv[3], &timeout) != 0) return;

    sds name = objectGetVal(c->argv[4]);
    if (codisAsyncMigrationBusy(c->db->id, codisHashSlot(name, sdslen(name)))) {
        addReplyError(c, "finish the async migration of this slot first");
        return;
    }
    int succ = migrate(c, host, port, timeout, c->argv[4]);
    if (succ < 0) return;
    addReplyLongLong(c, succ);
}

static void codisSlotsmgrtSlotCommand(client *c, codisSlotsmgrtProc migrate) {
    /* Codis: same guard as codisSlotsmgrtKeyCommand(): never touch a slot's
     * hashtable outside Codis mode. */
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }

    sds host = objectGetVal(c->argv[1]);
    int port, timeout, slot;
    if (codisParsePort(c, c->argv[2], &port) != 0) return;
    if (codisParseTimeout(c, c->argv[3], &timeout) != 0) return;
    if (codisParseSlot(c, c->argv[4], &slot) != C_OK) return;

    if (codisAsyncMigrationBusy(c->db->id, slot)) {
        addReplyError(c, "finish the async migration of this slot first");
        return;
    }
    int succ = 0;
    void *entry = NULL;
    if (kvstoreHashtableRandomEntry(c->db->keys, slot, &entry)) {
        robj *kv = entry;
        sds skey = objectGetKey(kv);
        robj *key = createStringObject(skey, sdslen(skey));
        succ = migrate(c, host, port, timeout, key);
        decrRefCount(key);
        if (succ < 0) return;
    }
    addReplyArrayLen(c, 2);
    addReplyLongLong(c, succ);
    addReplyLongLong(c, (long long)kvstoreHashtableSize(c->db->keys, slot));
}

/* SLOTSMGRTSLOT host port timeout slot */
void slotsmgrtslotCommand(client *c) {
    codisSlotsmgrtSlotCommand(c, codisSlotsmgrtOneKey);
}

/* SLOTSMGRTONE host port timeout key */
void slotsmgrtoneCommand(client *c) {
    codisSlotsmgrtKeyCommand(c, codisSlotsmgrtOneKey);
}

/* SLOTSMGRTTAGSLOT host port timeout slot */
void slotsmgrttagslotCommand(client *c) {
    codisSlotsmgrtSlotCommand(c, codisSlotsmgrtTagCommand);
}

/* SLOTSMGRTTAGONE host port timeout key */
void slotsmgrttagoneCommand(client *c) {
    codisSlotsmgrtKeyCommand(c, codisSlotsmgrtTagCommand);
}

/* Codis: reproduce upstream RESTORE's propagation semantics for a whole batch.
 * Upstream rewrites the TTL argument into an absolute timestamp plus ABSTTL so
 * that an AOF replay does not restart the TTL (cluster.c restoreCommand). The
 * SLOTSRESTORE wire syntax has no ABSTTL spelling, so the data is propagated
 * without a relative TTL and every expiry follows it as an explicit PEXPIREAT
 * at its absolute unix time (the same command EXPIRE/PEXPIRE propagate).
 * Already-expired items are never propagated as data; the removal of a stale
 * local copy is propagated as DEL/UNLINK, like RESTORE's rewrite to DEL.
 *
 * The commands are queued per item, in the original batch order -- the value
 * first, then that item's PEXPIREAT, then the next item. Propagating all
 * values first and all expiries afterwards would make a replica or an AOF
 * replay apply an earlier item's PEXPIREAT to the value a later item wrote for
 * the same key. Every alsoPropagate() call below lands in server.also_propagate
 * and is flushed together, so the batch still reaches replicas and the AOF as
 * one MULTI/EXEC transaction. */
/* Codis: propagate one restored item. Shared with the batch-4 async family:
 * SLOTSRESTORE-ASYNC restores exactly one item per command and calls this
 * with its own key/payload arguments. */
void codisSlotsrestorePropagateItem(client *c, robj *key, robj *payload, int written, int expired_del,
                                    mstime_t expireat)
{
    if (expired_del) {
        /* Already expired: propagate only the removal of the stale local
         * copy, never data. */
        robj *aux = server.lazyfree_lazy_server_del ? shared.unlink : shared.del;
        robj *argv[2] = {aux, key};
        alsoPropagate(c->db->id, argv, 2, PROPAGATE_AOF | PROPAGATE_REPL, c->slot);
        return;
    }
    if (!written) return;
    robj *cmdname = createStringObject("SLOTSRESTORE", 12);
    robj *zero = createStringObject("0", 1);
    robj *argv[4] = {cmdname, key, zero, payload};
    alsoPropagate(c->db->id, argv, 4, PROPAGATE_AOF | PROPAGATE_REPL, c->slot);
    if (expireat != 0) {
        robj *when = createStringObjectFromLongLong(expireat);
        robj *pargv[3] = {shared.pexpireat, key, when};
        alsoPropagate(c->db->id, pargv, 3, PROPAGATE_AOF | PROPAGATE_REPL, c->slot);
        decrRefCount(when);
    }
    decrRefCount(zero);
    decrRefCount(cmdname);
}

static void codisSlotsrestorePropagate(client *c, int n, int *written, int *expired_del,
                                       mstime_t *expireats) {
    /* The command's own (relative-TTL) propagation is replaced below. */
    preventCommandPropagation(c);

    for (int i = 0; i < n; i++) {
        codisSlotsrestorePropagateItem(c, c->argv[i * 3 + 1], c->argv[i * 3 + 3], written[i],
                                       expired_del[i], expireats[i]);
    }
}

/* SLOTSRESTORE key ttlms payload [key ttlms payload ...] */
void slotsrestoreCommand(client *c) {
    mstime_t now;
    int n;

    if (c->argc < 4 || (c->argc - 1) % 3 != 0) {
        addReplyError(c, "wrong number of arguments for 'slotsrestore' command");
        return;
    }
    n = (c->argc - 1) / 3;
    now = commandTimeSnapshot();

    long long *ttls = zmalloc(sizeof(long long) * n);
    mstime_t *expireats = zmalloc(sizeof(mstime_t) * n);
    robj **vals = zmalloc(sizeof(robj *) * n);
    int *written = zcalloc(sizeof(int) * n);
    int *expired_del = zcalloc(sizeof(int) * n);
    for (int i = 0; i < n; i++) {
        vals[i] = NULL;
        expireats[i] = 0;
    }

    for (int i = 0; i < n; i++) {
        robj *key = c->argv[i * 3 + 1];
        robj *ttl = c->argv[i * 3 + 2];
        robj *payload_obj = c->argv[i * 3 + 3];
        if (lookupKeyWrite(c->db, key) != NULL) {
            serverLog(LL_WARNING, "slotsrestore: key = '%s' already exists",
                     (char *)objectGetVal(key));
        }
        if (getLongLongFromObjectOrReply(c, ttl, &ttls[i], NULL) != C_OK) {
            goto cleanup;
        } else if (ttls[i] < 0) {
            addReplyError(c, "invalid ttl value, must be >= 0");
            goto cleanup;
        } else if (ttls[i] > LLONG_MAX - now) {
            /* Codis: same out-of-range check as upstream RESTORE
             * (cluster.c restoreCommand), and it runs for every item before any
             * key is written, so a bad item cannot leave a partial batch. */
            addReplyErrorExpireTime(c);
            goto cleanup;
        }
        /* Codis: resolve the absolute expiry once, here; storing and
         * propagating it both use this value. */
        if (ttls[i] != 0) expireats[i] = now + ttls[i];
        sds payload = objectGetVal(payload_obj);
        if (verifyDumpPayload((unsigned char *)payload, sdslen(payload), NULL) != C_OK) {
            addReplyError(c, "dump payload version or checksum are wrong");
            goto cleanup;
        }
        rio rdb;
        rioInitWithBuffer(&rdb, payload);
        int type = rdbLoadObjectType(&rdb);
        if (type == -1) {
            addReplyError(c, "bad data format");
            goto cleanup;
        }
        robj *val = rdbLoadObject(type, &rdb, objectGetVal(key), c->db->id, NULL, RDBFLAGS_NONE, 0);
        if (val == NULL) {
            addReplyError(c, "bad data format");
            goto cleanup;
        }
        vals[i] = val;
    }

    for (int i = 0; i < n; i++) {
        robj *key = c->argv[i * 3 + 1];
        robj *val = vals[i];
        if (expireats[i] != 0 && checkAlreadyExpired(expireats[i])) {
            /* Codis: an item that is already expired is never created, exactly
             * like upstream RESTORE (cluster.c restoreCommand). A stale local
             * copy is dropped and its removal propagated as DEL. */
            if (dbDelete(c->db, key)) {
                signalModifiedKey(c, c->db, key);
                server.dirty++;
                expired_del[i] = 1;
            }
            decrRefCount(val);
            vals[i] = NULL;
            continue;
        }
        /* dbAdd() consumes the value reference; mark it as consumed so the
         * cleanup path below cannot free a value owned by the keyspace. */
        dbDelete(c->db, key);
        dbAdd(c->db, key, &val);
        vals[i] = NULL;
        written[i] = 1;
        if (expireats[i] != 0) setExpire(c, c->db, key, expireats[i]);
        signalModifiedKey(c, c->db, key);
        server.dirty++;
    }
    codisSlotsrestorePropagate(c, n, written, expired_del, expireats);
    addReply(c, shared.ok);

cleanup:
    for (int i = 0; i < n; i++) {
        if (vals[i] != NULL) decrRefCount(vals[i]);
    }
    zfree(written);
    zfree(expired_del);
    zfree(expireats);
    zfree(vals);
    zfree(ttls);
}

/* 只在迁移期间解析内层命令的键。路由键可能只是脚本或多键命令
 * 的第一个键，其余声明的键也不能穿过围栏。 */
static int codisWrapperWriteFenced(client *c, robj *route_key) {
    int dbid = c->db->id;
    if (!codisAsyncMigrationInProgress(dbid, NULL) || !(getCommandFlags(c) & (CMD_WRITE | CMD_MAY_REPLICATE)))
        return 0;
    if (codisAsyncMigrationInProgress(dbid, route_key)) return 1;

    getKeysResult result;
    initGetKeysResult(&result);
    int count = getKeysFromCommand(c->cmd, c->argv, c->argc, &result);
    int fenced = 0;
    for (int i = 0; i < count; i++) {
        if (codisAsyncMigrationInProgress(dbid, c->argv[result.keys[i].pos])) {
            fenced = 1;
            break;
        }
    }
    getKeysFreeResult(&result);
    return fenced;
}

/* SLOTSMGRT-EXEC-WRAPPER hash-key command [args...] */
void slotsmgrtExecWrapperCommand(client *c) {
    addReplyArrayLen(c, 2);
    if (c->argc < 3) {
        addReplyLongLong(c, -1);
        addReplyError(c, "wrong number of arguments for SLOTSMGRT-EXEC-WRAPPER");
        return;
    }

    int wrapped_argc = c->argc - 2;
    robj **wrapped_argv = c->argv + 2;
    struct serverCommand *cmd = lookupCommand(wrapped_argv, wrapped_argc);
    if (cmd == NULL) {
        addReplyLongLong(c, -1);
        addReplyErrorFormat(c, "invalid command specified (%s)", (char *)objectGetVal(c->argv[2]));
        return;
    }
    if ((cmd->arity > 0 && cmd->arity != wrapped_argc) || (cmd->arity < 0 && wrapped_argc < -cmd->arity)) {
        addReplyLongLong(c, -1);
        addReplyErrorFormat(c, "wrong number of arguments for command (%s)",
                           (char *)objectGetVal(c->argv[2]));
        return;
    }

    /* Codis: authorize before probing the routing key, so a denied caller can
     * not use the status codes to learn whether the key exists, and the routing
     * key itself is ACL-enforced (its declared VARIABLE_FLAGS key spec is
     * skipped by getKeysFromCommandWithSpecs(), so processCommand() never
     * checks it). One selector must allow the outer command and read access to
     * the routing key together; with keys = &c->argv[1] the bulk index maps
     * 1:1 onto c->argv. */
    int acl_errpos = 0;
    int acl_retval = codisAclCheckBulkCommand(c, &c->argv[1], 1, CMD_KEY_ACCESS, &acl_errpos);
    if (acl_retval != ACL_OK) {
        sds msg = getAclErrorMessage(acl_retval, c->user, c->cmd, objectGetVal(c->argv[acl_errpos]), 0);
        addReplyLongLong(c, -1);
        addReplyErrorFormat(c, "-NOPERM %s", msg);
        addACLLogEntry(c, acl_retval, ACL_LOG_CTX_TOPLEVEL, acl_errpos, NULL, NULL);
        sdsfree(msg);
        return;
    }

    /* The rewrite below drops the old argv, so keep an own reference to the
     * routing key across it: the status 0 probe has to run after both ACL
     * checks but still against that key. */
    robj *route_key = c->argv[1];
    incrRefCount(route_key);

    robj **argv = zmalloc(sizeof(robj *) * wrapped_argc);
    for (int i = 0; i < wrapped_argc; i++) {
        argv[i] = wrapped_argv[i];
        incrRefCount(argv[i]);
    }
    replaceClientCommandVector(c, wrapped_argc, argv);
    c->cmd = c->lastcmd = c->realcmd = cmd;

    /* Codis: processCommand() only authorized the wrapper's own arguments. Now
     * that the inner command vector is in place, run the same ACL check it runs
     * for a real command -- command, keys and pub/sub channels -- before any
     * key lookup happens. CMD_WRITE implies the @write category for every
     * registered command (commands.def is generated with those implicit
     * categories, Redis 8's setImplicitACLCategories() equivalent), so a user
     * restricted with '-@write' is denied here just like a top-level write. */
    acl_errpos = 0;
    acl_retval = ACLCheckAllPerm(c, &acl_errpos);
    if (acl_retval != ACL_OK) {
        sds msg = getAclErrorMessage(acl_retval, c->user, c->cmd, objectGetVal(c->argv[acl_errpos]), 0);
        addReplyLongLong(c, -1);
        addReplyErrorFormat(c, "-NOPERM %s", msg);
        addACLLogEntry(c, acl_retval, ACL_LOG_CTX_TOPLEVEL, acl_errpos, NULL, NULL);
        sdsfree(msg);
        /* Nothing ran, so nothing may be propagated: call() is the only thing
         * that propagates the rewritten vector and it is not reached. */
        decrRefCount(route_key);
        return;
    }

    /* 脚本可在运行时声明只读，旧式 EVAL 则只有 MAY_REPLICATE。
     * 先检查围栏，避免同 tag 的新键在迁移期间提前写到目标。 */
    if (codisWrapperWriteFenced(c, route_key)) {
        addReplyLongLong(c, 1);
        addReplyError(c, "the specified key is being migrated");
        decrRefCount(route_key);
        return;
    }
    /* 上次恢复的 ACK 丢失时，即使本地已删除，缺失也以源端为准。 */
    if (lookupKeyWrite(c->db, route_key) == NULL && !codisMigrationPending(c->db, route_key)) {
        addReplyLongLong(c, 0);
        addReplyError(c, "the specified key doesn't exist");
        decrRefCount(route_key);
        return;
    }
    decrRefCount(route_key);

    addReplyLongLong(c, 2);
    /* 由内层命令决定如何传播。嵌套 call 返回时会恢复 prevent_prop，
     * 必须显式禁止外层再次传播原命令（例如 SPOP 已经传播了 SREM）。 */
    call(c, CMD_CALL_FULL);
    preventCommandPropagation(c);
}
