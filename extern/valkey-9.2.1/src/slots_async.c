/* ==========================================================================
 * Codis: asynchronous slot migration family.
 *
 * Ported from the Redis 8 codis-server tree (src/slots_async.c) through the
 * Valkey 9 object/kvstore API:
 *   - outbound connections use the connection API (connCreate() +
 *     connConnect()), the Redis 8 anet path does not exist (D7);
 *   - fenced user clients block through the Valkey blocked.c machinery
 *     (BLOCKED_SLOTSMGRT) instead of the Redis 8 client flags (D12);
 *   - clients taking part in a migration are pinned to the main thread via
 *     clientMustStayOnMainThread() in io_threads.c (D9);
 *   - keyspace access goes through objectGetVal()/objectGetKey() and the
 *     per-slot kvstore hashtables; the tag walk uses the batch-2
 *     OrderedIndex instead of the Redis 8 zskiplist;
 *   - SLOTSRESTORE-ASYNC reuses the batch-3 absolute-expiry propagation
 *     (codisSlotsrestorePropagateItem(), src/slots.c).
 *
 * Command names, arities and reply shapes match the Redis 8 tree: the Codis proxy/dashboard
 * (pkg/utils/redis/client.go, pkg/topom/topom_slots.go) parses them verbatim.
 *
 * Codis: the source side of the migration connection is NOT a command
 * client. The cached outbound client never reaches processCommand(): its
 * connection gets a dedicated read handler (slotsmgrtAsyncReadHandler())
 * whose grammar accepts only the replies the Codis protocol defines for
 * SLOTSRESTORE-ASYNC(/-AUTH/-AUTH2/-SELECT) — the `*3` ACK array
 * SLOTSRESTORE-ASYNC-ACK <errcode> <message>, a `+OK` success line, or a
 * `-ERR ...` / `-<CODE> ...` failure line. Everything else is an illegal
 * frame and aborts the migration with non-zero-ACK semantics (no source
 * key deletion), and the generic parser refuses input for flagged clients
 * (networking.c processInputBuffer()). The handshake (AUTH, SELECT) is
 * staged one message at a time and no batch byte is queued before it is
 * ACKed.
 * ========================================================================== */
#include "server.h"
#include "cluster.h"

#define SLOTSMGRT_ASYNC_DEFAULT_TIMEOUT_MS (1000 * 30)
#define SLOTSMGRT_ASYNC_DEFAULT_MAXBULKS 200
#define SLOTSMGRT_ASYNC_DUMP_DEFAULT_MAXBULKS 1000
#define SLOTSMGRT_ASYNC_MAX_MAXBULKS (512LL * 1024)
#define SLOTSMGRT_ASYNC_DEFAULT_MAXBYTES (512LL * 1024)
#define SLOTSMGRT_ASYNC_MAX_MAXBYTES (INT_MAX / 2)
#define SLOTSMGRT_ASYNC_IDLE_TIMEOUT_MS (1000LL * 60)

/* Codis: staged handshake of the outbound migration connection (fix: no
 * batch byte may be queued before the prelude was ACKed). AUTH — when
 * credentials are configured — goes first, then SELECT, and only after both
 * replies were accepted does the connection become SLOTSMGRT_ASYNC_READY. */
typedef enum {
    SLOTSMGRT_ASYNC_HANDSHAKE_INIT = 0,  /* Nothing staged yet. */
    SLOTSMGRT_ASYNC_HANDSHAKE_AUTH,      /* AUTH / AUTH2 sent, reply pending. */
    SLOTSMGRT_ASYNC_HANDSHAKE_SELECT,    /* SELECT sent, reply pending. */
    SLOTSMGRT_ASYNC_HANDSHAKE_READY      /* Handshake ACKed: batch data allowed. */
} slotsmgrtAsyncHandshake;

/* Codis: same key-access trio as the sync family's CODIS_KEY_MIGRATE_PERM
 * (src/slots.c). The -DUMP variants only read, so they pass RO|ACCESS. */
#define SLOTSMGRT_ASYNC_MIGRATE_PERM (CMD_KEY_RW | CMD_KEY_ACCESS | CMD_KEY_DELETE)
#define SLOTSMGRT_ASYNC_DUMP_PERM (CMD_KEY_RO | CMD_KEY_ACCESS)

struct batchedObjectIterator {
    dict *keys;
    rax *tags; /* 每批只展开一次完整 CRC32，同时用于同 tag 围栏。 */
    dictIterator *di;
    list *removed_keys;
    long long timeout;
    long long maxbulks;
    long long maxbytes;
    long long emitted_msgs;
    long long migrated;
    int use_slot;
    int slot;
    /* Codis: the -DUMP variants report the wire stream of a migration, which
     * still opens every key with a standalone `delete` message; the online
     * batches emit the `object` message only — RESTORE already replaces the
     * target value after validating the payload, while a preceding delete
     * would lose the target's old value if the connection breaks. */
    int emit_delete;
};

static void slotsmgrtAsyncDecrRefCountVoid(void *o) {
    decrRefCount(o);
}

static batchedObjectIterator *createBatchedObjectIterator(long long timeout, long long maxbulks, long long maxbytes) {
    batchedObjectIterator *it = zcalloc(sizeof(*it));
    it->keys = dictCreate(&objectKeyPointerValueDictType);
    it->tags = raxNew();
    it->removed_keys = listCreate();
    listSetFreeMethod(it->removed_keys, slotsmgrtAsyncDecrRefCountVoid);
    it->timeout = timeout;
    it->maxbulks = maxbulks;
    it->maxbytes = maxbytes;
    it->slot = -1;
    return it;
}

static void freeBatchedObjectIterator(batchedObjectIterator *it) {
    if (it == NULL) return;
    if (it->di != NULL) dictReleaseIterator(it->di);
    if (it->keys != NULL) dictRelease(it->keys);
    raxFree(it->tags);
    if (it->removed_keys != NULL) listRelease(it->removed_keys);
    zfree(it);
}

static void batchedObjectIteratorAddKey(batchedObjectIterator *it, robj *key) {
    if (dictAdd(it->keys, key, NULL) == DICT_OK) incrRefCount(key);
}

static void batchedObjectIteratorAddDirect(batchedObjectIterator *it, robj *key) {
    sds name = objectGetVal(key);
    codisHashInfo info = codisHashInfoForKey(name, sdslen(name));
    if (info.has_tag) raxTryInsert(it->tags, (unsigned char *)&info.crc, sizeof(info.crc), NULL, NULL);
    batchedObjectIteratorAddKey(it, key);
}

/* Codis: the tag-index element is a raw (pointer, length) pair, not an sds. */
static void batchedObjectIteratorAddRaw(batchedObjectIterator *it, const char *key, size_t keylen) {
    robj *keyobj = createStringObject(key, keylen);
    if (dictAdd(it->keys, keyobj, NULL) != DICT_OK) decrRefCount(keyobj);
}

/* Codis: expand one key to its hash-tag group through the batch-2 tag index
 * (OrderedIndex seek on the full CRC32 score); keys without a tag are added
 * as-is. */
static void batchedObjectIteratorAddTagged(serverDb *db, batchedObjectIterator *it, robj *key) {
    sds key_sds = objectGetVal(key);
    codisHashInfo info = codisHashInfoForKey(key_sds, sdslen(key_sds));
    if (!info.has_tag || db->codis_tagged_keys == NULL) {
        batchedObjectIteratorAddKey(it, key);
        return;
    }

    if (!raxTryInsert(it->tags, (unsigned char *)&info.crc, sizeof(info.crc), NULL, NULL)) return;
    OrderedIndexIterator iter;
    orderedIndexInitIterator(&iter, db->codis_tagged_keys);
    orderedIndexSeekToScoreRange(&iter, (double)info.crc, (double)info.crc, false, false, 0);
    OrderedIndexItem *item;
    while ((item = orderedIndexNext(&iter)) != NULL) {
        if (orderedIndexItemGetScore(item) != (double)info.crc) break;
        const char *ele;
        size_t elelen;
        orderedIndexItemGetElement(item, &ele, &elelen);
        batchedObjectIteratorAddRaw(it, ele, elelen);
    }
    orderedIndexResetIterator(&iter);
}

/* Codis: the fence check is tag-aware (Redis 8 slots_async.c semantics) — a
 * key is part of the batch when it is batched itself or shares the hash tag
 * of a batched key. */
static int batchedObjectIteratorContains(batchedObjectIterator *it, robj *key) {
    if (dictFind(it->keys, key) != NULL) return 1;

    sds key_sds = objectGetVal(key);
    codisHashInfo info = codisHashInfoForKey(key_sds, sdslen(key_sds));
    return info.has_tag && raxFind(it->tags, (unsigned char *)&info.crc, sizeof(info.crc), NULL);
}

static int batchedObjectIteratorHasKeys(batchedObjectIterator *it) {
    return dictSize(it->keys) != 0;
}

static unsigned long batchedObjectIteratorKeyCount(batchedObjectIterator *it) {
    return dictSize(it->keys);
}

/* Codis: export the batched key objects for the bulk ACL check; the caller
 * provides an array of at least batchedObjectIteratorKeyCount() entries. */
static void batchedObjectIteratorExportKeys(batchedObjectIterator *it, robj **out) {
    dictIterator *di = dictGetIterator(it->keys);
    dictEntry *de;
    int i = 0;
    while ((de = dictNext(di)) != NULL) out[i++] = dictGetKey(de);
    dictReleaseIterator(di);
}

static void batchedObjectIteratorResetScan(batchedObjectIterator *it) {
    if (it->di != NULL) dictReleaseIterator(it->di);
    /* 迭代跨多个可读事件，期间围栏查询也可能推进 rehash。 */
    it->di = dictGetSafeIterator(it->keys);
    it->emitted_msgs = 0;
}

static void addReplySlotsrestoreAsyncObjectCommand(client *c, robj *key, robj *val) {
    long long ttl = 0;
    long long expireat = getExpire(c->db, key);
    if (expireat != -1) {
        ttl = expireat - mstime();
        if (ttl < 1) ttl = 1;
    }

    rio payload;
    createDumpPayload(&payload, val, key, c->db->id);
    sds buf = payload.io.buffer.ptr;

    addReplyArrayLen(c, 5);
    addReplyBulkCString(c, "SLOTSRESTORE-ASYNC");
    addReplyBulkCString(c, "object");
    addReplyBulk(c, key);
    addReplyBulkLongLong(c, ttl);
    addReplyBulkCBuffer(c, buf, sdslen(buf));

    sdsfree(buf);
}

static void addReplySlotsrestoreAsyncDeleteCommand(client *c, robj *key) {
    addReplyArrayLen(c, 3);
    addReplyBulkCString(c, "SLOTSRESTORE-ASYNC");
    addReplyBulkCString(c, "delete");
    addReplyBulk(c, key);
}

int codisMigrationPending(serverDb *db, robj *key) {
    return db->codis_pending && dictFind(db->codis_pending, key) != NULL;
}

/* 缺失也是需要保留的状态。空目标表示该键已经核对完毕。 */
int codisSetMigrationPending(serverDb *db, robj *key, const char *target) {
    if (!*target) {
        if (!db->codis_pending || dictDelete(db->codis_pending, key) != DICT_OK) return 0;
        if (dictIsEmpty(db->codis_pending)) {
            dictRelease(db->codis_pending);
            db->codis_pending = NULL;
        }
    } else {
        if (codisMigrationPending(db, key)) return 0;
        if (!db->codis_pending) db->codis_pending = dictCreate(&objectKeyHeapPointerValueDictType);
        incrRefCount(key);
        dictAdd(db->codis_pending, key, zstrdup(target));
    }
    return 1;
}

/* 仅失败批次及其重试需要记录恢复状态。和数据变更在同一执行单元传播，
 * 重放时只修改本地元数据，绝不发起网络请求。 */
static void updateMigrationPending(serverDb *db, robj *key, const char *target) {
    if (!codisSetMigrationPending(db, key, target)) return;
    robj *argv[] = {createStringObject("SLOTSRESTORE-ASYNC", 18), createStringObject("pending", 7),
                    key, createStringObject(target, strlen(target))};
    alsoPropagate(db->id, argv, 4, PROPAGATE_AOF | PROPAGATE_REPL, -1);
    decrRefCount(argv[0]);
    decrRefCount(argv[1]);
    decrRefCount(argv[3]);
    /* 在 CLIENT KILL 等命令的清理路径中不能让外层命令被自动传播。 */
    if (!server.in_call) server.dirty++;
}

/* 只记录可能已经写到目标的键。握手失败和未发送的键不产生补删任务。 */
static void rememberUnconfirmedKeys(slotsmgrtAsyncClient *ac) {
    batchedObjectIterator *it = ac->batched_iter;
    if (!it || !listLength(it->removed_keys)) return;

    enterExecutionUnit(1, 0);
    sds target = sdscatprintf(sdsempty(), "%s:%d", ac->host, ac->port);
    listIter li;
    listNode *ln;
    listRewind(it->removed_keys, &li);
    while ((ln = listNext(&li)) != NULL) {
        updateMigrationPending(ac->c->db, listNodeValue(ln), target);
    }
    sdsfree(target);
    exitExecutionUnit();
    postExecutionUnitOperations();
}

/* 删除或过期的键已经不在 keyspace/tag 索引中。重试时连同这些键一起
 * 做 ACL 检查，且只能向原目标补删，避免把旧批次的删除发给其他实例。 */
static int includeUnconfirmedKeys(client *c, batchedObjectIterator *it, int usetag, sds host, int port) {
    dict *pending = c->db->codis_pending;
    if (!pending) return C_OK;

    sds target = sdscatprintf(sdsempty(), "%s:%d", host, port);
    dictIterator *di = dictGetIterator(pending);
    dictEntry *de;
    int result = C_OK;
    while ((de = dictNext(di)) != NULL) {
        robj *key = dictGetKey(de);
        if (it->use_slot) {
            sds name = objectGetVal(key);
            if ((int)codisHashSlot(name, sdslen(name)) != it->slot) continue;
        } else if (usetag ? !batchedObjectIteratorContains(it, key) : !dictFind(it->keys, key)) {
            continue;
        }
        if (strcmp(dictGetVal(de), target) != 0) {
            addReplyError(c, "unconfirmed migration must be retried with the original target");
            result = C_ERR;
            break;
        }
        if (usetag) {
            batchedObjectIteratorAddTagged(c->db, it, key);
            batchedObjectIteratorAddKey(it, key);
        } else {
            batchedObjectIteratorAddDirect(it, key);
        }
    }
    dictReleaseIterator(di);
    sdsfree(target);
    return result;
}

static int batchedObjectIteratorNext(client *c, batchedObjectIterator *it) {
    if (it->di == NULL) batchedObjectIteratorResetScan(it);
    if (it->maxbulks > 0 && it->emitted_msgs >= it->maxbulks) return 0;

    dictEntry *de;
    while ((de = dictNext(it->di)) != NULL) {
        robj *key = dictGetKey(de);
        robj *val = lookupKeyReadWithFlags(c->db, key, LOOKUP_NOTOUCH);
        if (val == NULL) {
            if (it->emit_delete || !codisMigrationPending(c->db, key)) continue;
            addReplySlotsrestoreAsyncDeleteCommand(c, key);
        } else {
            if (it->emit_delete) addReplySlotsrestoreAsyncDeleteCommand(c, key);
            addReplySlotsrestoreAsyncObjectCommand(c, key, val);
        }
        incrRefCount(key);
        listAddNodeTail(it->removed_keys, key);
        it->emitted_msgs++;
        return it->emit_delete ? 2 : 1;
    }
    return 0;
}

static int batchedObjectIteratorReplyAll(client *c, batchedObjectIterator *it) {
    int total = 0;
    batchedObjectIteratorResetScan(it);
    int emitted;
    while ((emitted = batchedObjectIteratorNext(c, it)) != 0) total += emitted;
    return total;
}

static slotsmgrtAsyncClient *getSlotsmgrtAsyncClient(int db) {
    serverAssert(db >= 0 && db < server.dbnum);
    return &server.slotsmgrt_cached_clients[db];
}

static int slotsmgrtAsyncClientIsActive(slotsmgrtAsyncClient *ac) {
    return ac->batched_iter != NULL;
}

/* Codis: hand out the batch boundary replies to every fenced client. Each
 * waiter was tagged when it queued: the migration initiator
 * (SLOTSMGRTONE/TAGONE/SLOT/TAGSLOT-ASYNC) receives the migration counts
 * from ac->batched_iter (callers must keep the iterator attached until this
 * function returns), SLOTSMGRT-ASYNC-FENCE waiters receive +OK. Waiters that
 * disconnected are gone from the queue already — freeClient() unlinks them
 * (unlinkSlotsmgrtAsyncNormalClient) before this runs. */
static void notifySlotsmgrtAsyncClient(slotsmgrtAsyncClient *ac, const char *errmsg) {
    if (ac->blocked_list == NULL) return;

    while (listLength(ac->blocked_list) != 0) {
        listNode *head = listFirst(ac->blocked_list);
        client *blocked = listNodeValue(head);

        /* 正常 call() 在发起迁移时已经返回。WAIT 要等到本批次实际传播的位置。 */
        if (!errmsg) blocked->woff = server.primary_repl_offset;
        if (errmsg != NULL) {
            addReplyError(blocked, errmsg);
        } else if ((blocked->slotsmgrt_flags & CLIENT_SLOTSMGRT_ASYNC_INITIATOR) &&
                   ac->batched_iter != NULL)
        {
            batchedObjectIterator *it = ac->batched_iter;
            if (it->use_slot) {
                addReplyArrayLen(blocked, 2);
                addReplyLongLong(blocked, it->migrated);
                addReplyLongLong(blocked, kvstoreHashtableSize(ac->c->db->keys, it->slot));
            } else {
                addReplyLongLong(blocked, it->migrated);
            }
        } else {
            addReply(blocked, shared.ok);
        }
        updateStatsOnUnblock(blocked, 0, 0, errmsg != NULL);

        blocked->slotsmgrt_flags &= ~(CLIENT_SLOTSMGRT_ASYNC_NORMAL_CLIENT | CLIENT_SLOTSMGRT_ASYNC_INITIATOR);
        blocked->slotsmgrt_fenceq = NULL;
        listDelNode(ac->blocked_list, head);
        if (blocked->flag.blocked) unblockClient(blocked, 1);
    }
}

static void unlinkSlotsmgrtAsyncClient(slotsmgrtAsyncClient *ac, const char *errmsg) {
    rememberUnconfirmedKeys(ac);
    notifySlotsmgrtAsyncClient(ac, errmsg);

    serverLog(LL_WARNING,
              "slotsmgrt_async: unlink client %s:%d (DB=%d): used=%d, sending_msgs=%ld, blocked_clients=%lu (%s)",
              ac->host ? ac->host : "?", ac->port, ac->dbid, ac->used,
              ac->sending_msgs, ac->blocked_list ? (unsigned long)listLength(ac->blocked_list) : 0,
              errmsg ? errmsg : "done");

    sdsfree(ac->host);
    freeBatchedObjectIterator(ac->batched_iter);
    if (ac->blocked_list != NULL) listRelease(ac->blocked_list);
    if (ac->c) ac->c->slotsmgrt_flags &= ~CLIENT_SLOTSMGRT_ASYNC_CACHED_CLIENT;
    if (ac->connecting) connClose(ac->connecting);
    memset(ac, 0, sizeof(*ac));
}

static int releaseSlotsmgrtAsyncClient(int db, const char *errmsg) {
    slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(db);
    if (!ac->c && !ac->connecting) return 0;

    client *cached = ac->c;
    unlinkSlotsmgrtAsyncClient(ac, errmsg);
    if (cached) freeClient(cached);
    return 1;
}

/* 主从切换、全量同步和清库时，旧连接的 ACK 不能再生效。
 * 被替换的数据集无需创建恢复记录。 */
void slotsmgrtAsyncReset(int dbid) {
    if (!server.codis_enabled || !server.slotsmgrt_cached_clients) return;
    int first = dbid < 0 ? 0 : dbid;
    int end = dbid < 0 ? server.dbnum : dbid + 1;
    for (int i = first; i < end; i++) {
        slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(i);
        if (ac->batched_iter) listEmpty(ac->batched_iter->removed_keys);
        releaseSlotsmgrtAsyncClient(i, "interrupted: database replaced");
    }
}

/* 暂停复制后不能再由 ACK 回调删除源键或写恢复记录。先结束在途批次，
 * 保留已发键的恢复信息，让重试使用与断连时相同的处理流程。 */
int slotsmgrtAsyncPause(void) {
    if (!server.slotsmgrt_cached_clients) return 0;
    int aborted = 0;
    for (int i = 0; i < server.dbnum; i++) {
        if (slotsmgrtAsyncClientIsActive(getSlotsmgrtAsyncClient(i)))
            aborted |= releaseSlotsmgrtAsyncClient(i, "interrupted: replication paused");
    }
    return aborted;
}

static long slotsmgrtAsyncNextMessagesMicroseconds(slotsmgrtAsyncClient *ac, long atleast, long long usecs);
static void slotsmgrtAsyncDeleteSourceKeys(client *c, batchedObjectIterator *it);

static void slotsmgrtAsyncComplete(slotsmgrtAsyncClient *ac) {
    notifySlotsmgrtAsyncClient(ac, NULL);
    freeBatchedObjectIterator(ac->batched_iter);
    ac->batched_iter = NULL;
}

/* ==========================================================================
 * Codis: dedicated reply reader for the outbound migration connection.
 *
 * The migration client is NOT a command client. Its connection gets this
 * handler instead of readQueryFromClient(), and processInputBuffer()
 * (networking.c) refuses input for flagged clients, so nothing the target
 * sends can ever reach processCommand(). The grammar is exactly what the
 * Codis protocol lets a target answer for SLOTSRESTORE-ASYNC, -AUTH, -AUTH2
 * and -SELECT (see slotsrestoreReplyAck() / slotsrestoreAsyncCommand()):
 *
 *   reply     := ack-array | simple-ok | error-line
 *   ack-array := *3 "SLOTSRESTORE-ASYNC-ACK" <errcode> <message>   (bulks)
 *   simple-ok := "+OK" CRLF
 *   error-line := "-" <message> CRLF                               (any code)
 *
 * Everything else — an unknown RESP type, an integer/aggregate type, a bulk
 * or verbatim frame, or an array that is not a well-formed ACK (e.g. a
 * command-looking `*3 SET foo bar`) — is an illegal frame and aborts the
 * migration with the failure semantics of a non-zero ACK errcode: no source
 * key deletion (CANCEL semantics), the connection is closed and the client
 * released. One reply is consumed per outstanding message; leftover bytes
 * while nothing is outstanding are illegal too, so the target cannot inject
 * replies for messages the source never sent.
 * ========================================================================== */
#define SLOTSMGRT_ASYNC_ACK_NAME "SLOTSRESTORE-ASYNC-ACK"
#define SLOTSMGRT_ASYNC_MAX_REPLY_LEN (64 * 1024)

/* Codis: failure semantics of a non-zero ACK errcode — the batch is torn
 * down without deleting any source key, every fenced client is notified
 * with the error, the connection is closed and the client released. */
static int slotsmgrtAsyncFail(slotsmgrtAsyncClient *ac, client *c, const char *errmsg) {
    if (ac->c == c) unlinkSlotsmgrtAsyncClient(ac, errmsg);
    freeClient(c);
    return C_ERR;
}

/* Find one CRLF-terminated line at *pos. Returns 1 (line found: *crlen is
 * the content length without CR, *pos moves past LF), 0 (incomplete) or
 * -1 (malformed / runaway line). */
static int slotsmgrtAsyncNextLine(client *c, size_t *pos, size_t *crlen) {
    const char *q = c->querybuf;
    size_t len = sdslen(c->querybuf);
    const char *nl = memchr(q + *pos, '\n', len - *pos);
    if (nl == NULL) return (len - *pos > SLOTSMGRT_ASYNC_MAX_REPLY_LEN) ? -1 : 0;
    size_t nloff = (size_t)(nl - q);
    if (nloff == *pos || nloff - *pos > SLOTSMGRT_ASYNC_MAX_REPLY_LEN + 1 || q[nloff - 1] != '\r') return -1;
    *crlen = nloff - *pos - 1;
    *pos = nloff + 1;
    return 1;
}

/* Parse one bulk string `$<len>\r\n<data>\r\n`. ACK bulks are tiny (the
 * command name, the errcode, a message), so anything longer than
 * SLOTSMGRT_ASYNC_MAX_REPLY_LEN is an illegal frame and a hostile target
 * cannot inflate the query buffer with a huge declared length. */
static int slotsmgrtAsyncNextBulk(client *c, size_t *pos, sds *out) {
    const char *q = c->querybuf;
    if (*pos == sdslen(c->querybuf)) return 0;
    if (q[*pos] != '$') return -1;
    size_t numpos = *pos + 1;
    size_t p = numpos;
    size_t crlen;
    int r = slotsmgrtAsyncNextLine(c, &p, &crlen);
    if (r != 1) return r;

    long long blen;
    if (crlen == 0 || string2ll(q + numpos, crlen, &blen) == 0 || blen < 0 ||
        blen > SLOTSMGRT_ASYNC_MAX_REPLY_LEN)
    {
        return -1;
    }
    size_t data = p;
    if (sdslen(c->querybuf) < data + (size_t)blen + 2) return 0;
    if (q[data + blen] != '\r' || q[data + blen + 1] != '\n') return -1;

    *out = sdsnewlen(q + data, (size_t)blen);
    *pos = data + (size_t)blen + 2;
    return 1;
}

/* Parse the `*<n>\r\n` array header. */
static int slotsmgrtAsyncNextArrayLen(client *c, size_t *pos, long long *n) {
    const char *q = c->querybuf;
    if (*pos >= sdslen(c->querybuf) || q[*pos] != '*') return -1;
    size_t numpos = *pos + 1;
    size_t p = numpos;
    size_t crlen;
    int r = slotsmgrtAsyncNextLine(c, &p, &crlen);
    if (r != 1) return r;
    if (crlen == 0 || string2ll(q + numpos, crlen, n) == 0 || *n < 0 || *n > 1024) return -1;
    *pos = p;
    return 1;
}

/* Try to parse one legal reply at c->qb_pos. Returns 1 (parsed: *errcode and
 * *errmsg are set, the query buffer position advanced; *errmsg must be freed
 * by the caller), 0 (incomplete, need more bytes) or -1 (illegal frame). */
static int slotsmgrtAsyncParseReply(client *c, long long *errcode, sds *errmsg) {
    const char *q = c->querybuf;
    size_t pos = c->qb_pos;
    if (pos >= sdslen(c->querybuf)) return 0;

    if (q[pos] == '*') {
        long long n;
        int r = slotsmgrtAsyncNextArrayLen(c, &pos, &n);
        if (r != 1) return r;
        if (n != 3) return -1;

        sds argv[3] = {NULL, NULL, NULL};
        for (int i = 0; i < 3; i++) {
            r = slotsmgrtAsyncNextBulk(c, &pos, &argv[i]);
            if (r != 1) {
                for (int j = 0; j < 3; j++) {
                    if (argv[j] != NULL) sdsfree(argv[j]);
                }
                return r;
            }
        }
        if (sdslen(argv[0]) != strlen(SLOTSMGRT_ASYNC_ACK_NAME) ||
            strcasecmp(argv[0], SLOTSMGRT_ASYNC_ACK_NAME) != 0 ||
            string2ll(argv[1], sdslen(argv[1]), errcode) == 0)
        {
            /* Not a well-formed ACK — e.g. a command-looking array. */
            for (int j = 0; j < 3; j++) sdsfree(argv[j]);
            return -1;
        }
        sdsfree(argv[0]);
        sdsfree(argv[1]);
        *errmsg = argv[2];
        c->qb_pos = pos;
        return 1;
    }

    if (q[pos] == '+' || q[pos] == '-') {
        int is_error = (q[pos] == '-');
        size_t p = pos + 1;
        size_t crlen;
        int r = slotsmgrtAsyncNextLine(c, &p, &crlen);
        if (r != 1) return r;
        if (is_error) {
            *errcode = -1;
            *errmsg = sdsnewlen(q + pos + 1, crlen);
        } else {
            if (crlen != 2 || memcmp(q + pos + 1, "OK", 2) != 0) return -1;
            *errcode = 0;
            *errmsg = sdsnew("OK");
        }
        c->qb_pos = p;
        return 1;
    }

    return -1;
}

/* Codis: account one accepted reply and stage the next handshake step or the
 * next slice of batch messages. When the last message was ACKed the batch
 * completes (source keys are deleted there). The refill that completes the
 * handshake gives the batch its initial burst budget, matching what the
 * pipelined prelude used to spend on the first slice. */
static void slotsmgrtAsyncAckSuccess(client *c, slotsmgrtAsyncClient *ac) {
    int handshake_just_completed = (ac->handshake == SLOTSMGRT_ASYNC_HANDSHAKE_SELECT);
    ac->lastuse = mstime();
    ac->sending_msgs--;
    ac->sending_msgs += slotsmgrtAsyncNextMessagesMicroseconds(ac,
                                                              handshake_just_completed ? 3 : 2,
                                                              handshake_just_completed ? 500 : 10);
    if (ac->sending_msgs == 0) slotsmgrtAsyncDeleteSourceKeys(c, ac->batched_iter);
}

/* Parse and apply replies, one per outstanding message. Returns C_OK
 * normally, C_ERR when the migration was aborted (the client is released —
 * do not touch it afterwards). */
static int slotsmgrtAsyncConsumeReplies(client *c) {
    slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(c->db->id);
    if (ac->c != c) {
        freeClientAsync(c);
        return C_ERR;
    }

    /* 本次读取最多确认进入回调前发送的消息。回调中新入队的消息
     * 尚未上网，不能用同一缓冲区的多余字节确认它们。 */
    long outstanding = ac->sending_msgs;
    while (c->qb_pos < sdslen(c->querybuf)) {
        if (outstanding == 0)
            return slotsmgrtAsyncFail(ac, c, "interrupted: unexpected reply from the target");
        long long errcode = 0;
        sds msg = NULL;
        int parsed = slotsmgrtAsyncParseReply(c, &errcode, &msg);
        if (parsed == 0) break; /* partial reply: wait for the next read. */
        if (parsed < 0) {
            return slotsmgrtAsyncFail(ac, c, "interrupted: illegal reply from the target");
        }

        if (errcode != 0) {
            serverLog(LL_WARNING, "slotsmgrt_async: ack[%lld] %s", errcode, msg ? (char *)msg : "(null)");
            const char *why = (msg != NULL && sdslen(msg) != 0) ? (const char *)msg
                                                               : "interrupted: restore async ack error";
            slotsmgrtAsyncFail(ac, c, why);
            sdsfree(msg);
            return C_ERR;
        }
        outstanding--;
        if (ac->batched_iter == NULL || (outstanding == 0 && c->qb_pos < sdslen(c->querybuf))) {
            sdsfree(msg);
            return slotsmgrtAsyncFail(ac, c, "interrupted: unexpected ack");
        }
        slotsmgrtAsyncAckSuccess(c, ac);
        sdsfree(msg);
    }

    /* 只裁掉完整帧。最后一个 ACK 可能在行、bulk 或字段间任意位置断开。 */
    if (c->qb_pos) {
        sdsrange(c->querybuf, c->qb_pos, -1);
        c->qb_pos = 0;
    }
    return C_OK;
}

/* Codis: the read handler installed on the migration connection (in place of
 * readQueryFromClient()). It reads into the client's query buffer and feeds
 * the bytes to the ACK grammar above; it never parses or dispatches
 * commands. EOF or a hard error aborts the in-flight batch exactly like a
 * non-zero ACK (freeClient() unlinks the per-DB state and notifies the
 * fenced clients). */
static void slotsmgrtAsyncReadHandler(connection *conn) {
    client *c = connGetPrivateData(conn);

    /* Codis: migration clients stay on the main thread (D9); ignore a stray
     * event once the client is scheduled to close. */
    if (c->flag.close_asap) return;
    if (c->io_read_state != CLIENT_IDLE || c->io_write_state != CLIENT_IDLE) return;

    size_t qblen = c->querybuf ? sdslen(c->querybuf) : 0;
    if (c->querybuf == NULL) c->querybuf = sdsempty();
    c->querybuf = sdsMakeRoomFor(c->querybuf, PROTO_IOBUF_LEN);

    c->nread = connRead(conn, c->querybuf + qblen, sdsavail(c->querybuf));
    server.stat_total_reads_processed++;
    if (c->nread <= 0) {
        if (c->nread == 0 || connGetState(conn) != CONN_STATE_CONNECTED) {
            serverLog(LL_VERBOSE, "slotsmgrt_async: target connection closed (%s)",
                      connGetLastError(conn));
            freeClientAsync(c);
        }
        return; /* EAGAIN: nothing to parse yet. */
    }

    sdsIncrLen(c->querybuf, c->nread);
    if (qblen + (size_t)c->nread > c->querybuf_peak) c->querybuf_peak = qblen + (size_t)c->nread;
    c->last_interaction = server.unixtime;
    c->net_input_bytes += (unsigned long long)c->nread;
    server.stat_net_input_bytes += c->nread;

    /* 补发查找可能触发惰性过期。无论半帧、错误还是最后一次 ACK，
     * 都在本次事件结束前刷新传播队列。消费过程中可能释放 c。 */
    slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(c->db->id);
    enterExecutionUnit(1, 0);
    int result = slotsmgrtAsyncConsumeReplies(c);
    exitExecutionUnit();
    postExecutionUnitOperations();
    if (result == C_OK && ac->c == c && ac->batched_iter && ac->sending_msgs == 0) {
        slotsmgrtAsyncComplete(ac);
    }
}

/* 建连时由每库状态持有 connection，成功后交给专用 ACK client。 */
static void slotsmgrtAsyncConnected(connection *conn) {
    slotsmgrtAsyncClient *ac = connGetPrivateData(conn);
    serverAssert(ac->connecting == conn);
    if (connGetState(conn) != CONN_STATE_CONNECTED) {
        releaseSlotsmgrtAsyncClient(ac->dbid, "interrupted: connect to target failed");
        return;
    }
    ac->connecting = NULL;
    ac->c = createClient(conn);
    if (selectDb(ac->c, ac->dbid) != C_OK) {
        releaseSlotsmgrtAsyncClient(ac->dbid, "interrupted: cannot select source DB");
        return;
    }
    ac->c->slotsmgrt_flags |= CLIENT_SLOTSMGRT_ASYNC_CACHED_CLIENT;
    clientSetUser(ac->c, NULL, 1);
    if (connSetReadHandler(conn, slotsmgrtAsyncReadHandler) == C_ERR) {
        releaseSlotsmgrtAsyncClient(ac->dbid, "interrupted: cannot install ACK reader");
        return;
    }
    ac->sending_msgs = slotsmgrtAsyncNextMessagesMicroseconds(ac, 3, 500);
}

static slotsmgrtAsyncClient *getOrCreateSlotsmgrtAsyncClient(int db, sds host, int port) {
    slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(db);
    if (ac->c && !ac->c->flag.close_asap && ac->port == port && sdscmp(ac->host, host) == 0) return ac;

    releaseSlotsmgrtAsyncClient(db, "interrupted: build new connection");
    connection *conn = connCreate(connTypeOfCluster());
    if (!conn) return NULL;
    if (connConnect(conn, host, port, server.bind_source_addr, 0, slotsmgrtAsyncConnected) == C_ERR) {
        connClose(conn);
        return NULL;
    }
    connSetPrivateData(conn, ac);
    ac->connecting = conn;
    ac->dbid = db;
    ac->host = sdsdup(host);
    ac->port = port;
    return ac;
}

static void unlinkSlotsmgrtAsyncNormalClient(client *c) {
    serverAssert(c->slotsmgrt_flags & CLIENT_SLOTSMGRT_ASYNC_NORMAL_CLIENT);
    if (c->slotsmgrt_fenceq != NULL) {
        listNode *node = listSearchKey(c->slotsmgrt_fenceq, c);
        if (node != NULL) listDelNode(c->slotsmgrt_fenceq, node);
    }
    c->slotsmgrt_flags &= ~(CLIENT_SLOTSMGRT_ASYNC_NORMAL_CLIENT | CLIENT_SLOTSMGRT_ASYNC_INITIATOR);
    c->slotsmgrt_fenceq = NULL;
}

/* Codis: the shared migration-status query.
 *
 * Returns 0 when the DB has no migration in flight (or, with a key, when the
 * key is neither batched nor a member of a batched hash tag). Returns 1 when
 * the query hits — with block=1 the client is fenced in BLOCKED_SLOTSMGRT
 * until the batch boundary, with block=0 the caller just learns the status.
 * Returns -1 when the client is already fenced (it asked twice).
 * 'initiator' tags the waiter's reply kind (fix: the migration result goes
 * to the SLOTSMGRT*-ASYNC initiator, +OK goes to SLOTSMGRT-ASYNC-FENCE
 * waiters). */
static int getSlotsmgrtAsyncClientMigrationStatusOrBlock(client *c, robj *key, int block, int initiator) {
    slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(c->db->id);
    if (!slotsmgrtAsyncClientIsActive(ac)) return 0;
    if (key != NULL && ac->batched_iter != NULL) {
        /* Wrapper checks are intentionally tag-aware so writes to co-tagged
         * keys are fenced while a tagged key from the group is migrating. */
        if (!batchedObjectIteratorContains(ac->batched_iter, key)) return 0;
    }
    if (!block) return 1;

    if (c->slotsmgrt_flags & CLIENT_SLOTSMGRT_ASYNC_NORMAL_CLIENT) return -1;
    if (ac->blocked_list == NULL) ac->blocked_list = listCreate();

    c->slotsmgrt_flags |= CLIENT_SLOTSMGRT_ASYNC_NORMAL_CLIENT;
    if (initiator) c->slotsmgrt_flags |= CLIENT_SLOTSMGRT_ASYNC_INITIATOR;
    c->slotsmgrt_fenceq = ac->blocked_list;
    listAddNodeTail(ac->blocked_list, c);
    blockClient(c, BLOCKED_SLOTSMGRT);
    return 1;
}

/* Codis: the key-aware SLOTSMGRT-EXEC-WRAPPER fence (status 1). True only
 * while the given key is in the DB's current migrating batch or shares that
 * batch's hash tag; writes to unrelated keys proceed with status 2. */
int codisAsyncMigrationInProgress(int dbid, robj *key) {
    if (server.slotsmgrt_cached_clients == NULL) return 0;
    if (dbid < 0 || dbid >= server.dbnum) return 0;
    slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(dbid);
    if (!slotsmgrtAsyncClientIsActive(ac)) return 0;
    return key == NULL || batchedObjectIteratorContains(ac->batched_iter, key);
}

/* SWAPDB 检查整库，切换到同步迁移时只检查对应 slot。只在这两条
 * 管理命令上扫描，普通流量仍然按键查询。 */
int codisAsyncMigrationBusy(int dbid, int slot) {
    if (!server.codis_enabled || dbid < 0 || dbid >= server.dbnum || !server.db[dbid]) return 0;
    dict *pending = server.db[dbid]->codis_pending;
    batchedObjectIterator *it = getSlotsmgrtAsyncClient(dbid)->batched_iter;
    if (slot < 0) return it != NULL || pending != NULL;
    if (it && it->use_slot && it->slot == slot) return 1;
    dict *sets[] = {pending, it && !it->use_slot ? it->keys : NULL};
    for (int i = 0; i < 2; i++) {
        if (!sets[i]) continue;
        dictIterator *di = dictGetIterator(sets[i]);
        dictEntry *de;
        while ((de = dictNext(di)) != NULL) {
            sds name = objectGetVal((robj *)dictGetKey(de));
            if ((int)codisHashSlot(name, sdslen(name)) == slot) break;
        }
        dictReleaseIterator(di);
        if (de) return 1;
    }
    return 0;
}

static int slotsmgrtAsyncParseTarget(client *c, sds *host, int *port, long long *timeout) {
    long long port_ll;
    if (getLongLongFromObject(c->argv[2], &port_ll) != C_OK ||
        !(port_ll >= 1 && port_ll < 65536))
    {
        addReplyErrorFormat(c, "invalid value of port (%s)", (char *)objectGetVal(c->argv[2]));
        return C_ERR;
    }

    long long timeout_ll;
    if (getLongLongFromObject(c->argv[3], &timeout_ll) != C_OK ||
        !(timeout_ll >= 0 && timeout_ll <= INT_MAX))
    {
        addReplyErrorFormat(c, "invalid value of timeout (%s)", (char *)objectGetVal(c->argv[3]));
        return C_ERR;
    }
    if (timeout_ll == 0) timeout_ll = SLOTSMGRT_ASYNC_DEFAULT_TIMEOUT_MS;

    *host = objectGetVal(c->argv[1]);
    *port = (int)port_ll;
    *timeout = timeout_ll;
    return C_OK;
}

static int slotsmgrtAsyncParseNonNegative(client *c, robj *obj, const char *name, long long max, long long *val) {
    if (getLongLongFromObject(obj, val) != C_OK || *val < 0 || *val > max) {
        addReplyErrorFormat(c, "invalid value of %s (%s)", name, (char *)objectGetVal(obj));
        return C_ERR;
    }
    return C_OK;
}

static int slotsmgrtAsyncParseSlot(client *c, robj *obj, int *slot) {
    long long val;
    if (getLongLongFromObject(obj, &val) != C_OK) {
        addReplyErrorFormat(c, "invalid slot number = %s", (char *)objectGetVal(obj));
        return C_ERR;
    }
    if (val < 0 || val >= CODIS_SLOTS) {
        addReplyErrorFormat(c, "invalid slot number = %lld", val);
        return C_ERR;
    }
    *slot = (int)val;
    return C_OK;
}

/* Codis: pick the first numkeys keys of a slot from its kvstore hashtable
 * (the Redis 8 tree walked the same per-slot dict). */
static void slotsmgrtAsyncCollectSlotKeys(serverDb *db, batchedObjectIterator *it, int slot,
                                          long long numkeys, int usetag)
{
    if (kvstoreHashtableSize(db->keys, slot) == 0) return;

    kvstoreHashtableIterator *kvs_di = kvstoreGetHashtableIterator(db->keys, slot, HASHTABLE_ITER_SAFE);
    void *next;
    long long seen = 0;
    while (seen < numkeys && kvstoreHashtableIteratorNext(kvs_di, &next)) {
        robj *kv = next;
        sds key_sds = objectGetKey(kv);
        robj *key = createStringObject(key_sds, sdslen(key_sds));
        if (usetag) {
            batchedObjectIteratorAddTagged(db, it, key);
        } else {
            batchedObjectIteratorAddDirect(it, key);
        }
        decrRefCount(key);
        seen++;
    }
    kvstoreReleaseHashtableIterator(kvs_di);
}

static long long slotsmgrtAsyncMaxBufferLimit(long long maxbytes) {
    clientBufferLimitsConfig *config = &server.client_obuf_limits[CLIENT_TYPE_NORMAL];
    if (config->soft_limit_bytes != 0 && (long long)config->soft_limit_bytes < maxbytes) {
        maxbytes = (long long)config->soft_limit_bytes;
    }
    if (config->hard_limit_bytes != 0 && (long long)config->hard_limit_bytes < maxbytes) {
        maxbytes = (long long)config->hard_limit_bytes;
    }
    return maxbytes;
}

/* Codis: stage the handshake one message at a time (fix: no batch byte may
 * be queued before the handshake completed). The first call stages AUTH
 * (SLOTSRESTORE-ASYNC-AUTH, or -AUTH2 with a username) when credentials are
 * configured; its `+OK`/ACK stages SELECT; the SELECT reply completes the
 * handshake. Returns the number of messages queued (0 or 1). The target's
 * replies are consumed by the dedicated ACK reader and keep the
 * sending_msgs accounting. */
static int slotsmgrtAsyncSendPrelude(slotsmgrtAsyncClient *ac) {
    client *c = ac->c;

    if (ac->handshake == SLOTSMGRT_ASYNC_HANDSHAKE_READY) {
        /* Handshake already completed: only batch messages may follow. */
        return 0;
    }
    if (ac->handshake == SLOTSMGRT_ASYNC_HANDSHAKE_SELECT) {
        /* SELECT was ACKed: the handshake is complete. */
        ac->handshake = SLOTSMGRT_ASYNC_HANDSHAKE_READY;
        return 0;
    }
    if (ac->handshake == SLOTSMGRT_ASYNC_HANDSHAKE_AUTH) {
        /* AUTH was ACKed: stage SELECT. */
        ac->handshake = SLOTSMGRT_ASYNC_HANDSHAKE_SELECT;
        addReplyArrayLen(c, 2);
        addReplyBulkCString(c, "SLOTSRESTORE-ASYNC-SELECT");
        addReplyBulkLongLong(c, c->db->id);
        return 1;
    }

    /* HANDSHAKE_INIT: stage AUTH first, when credentials are configured. */
    char *auth_user = server.codis_migration_auth_user;
    char *auth_pass = server.codis_migration_auth_pass;
    if (auth_pass == NULL) {
        auth_user = NULL;
        auth_pass = server.requirepass;
    }
    ac->used = 1;
    if (auth_pass != NULL) {
        ac->handshake = SLOTSMGRT_ASYNC_HANDSHAKE_AUTH;
        if (auth_user != NULL) {
            addReplyArrayLen(c, 3);
            addReplyBulkCString(c, "SLOTSRESTORE-ASYNC-AUTH2");
            addReplyBulkCString(c, auth_user);
        } else {
            addReplyArrayLen(c, 2);
            addReplyBulkCString(c, "SLOTSRESTORE-ASYNC-AUTH");
        }
        addReplyBulkCString(c, auth_pass);
        return 1;
    }
    ac->handshake = SLOTSMGRT_ASYNC_HANDSHAKE_SELECT;
    addReplyArrayLen(c, 2);
    addReplyBulkCString(c, "SLOTSRESTORE-ASYNC-SELECT");
    addReplyBulkLongLong(c, c->db->id);
    return 1;
}

static long slotsmgrtAsyncNextMessagesMicroseconds(slotsmgrtAsyncClient *ac, long atleast, long long usecs) {
    batchedObjectIterator *it = ac->batched_iter;
    long long deadline = ustime() + usecs;
    long msgs = slotsmgrtAsyncSendPrelude(ac);

    /* Codis: the staged handshake is still waiting for its ACK — no batch
     * message may leave before AUTH (if configured) and SELECT succeeded. */
    if (ac->handshake != SLOTSMGRT_ASYNC_HANDSHAKE_READY) return msgs;

    if (it->maxbulks > 0 && it->emitted_msgs >= it->maxbulks) {
        it->emitted_msgs = 0;
    }
    while (getClientOutputBufferMemoryUsage(ac->c) < (size_t)it->maxbytes) {
        int emitted = batchedObjectIteratorNext(ac->c, it);
        if (emitted == 0) break;
        msgs += emitted;
        if (msgs < atleast) continue;
        if (ustime() >= deadline) return msgs;
    }
    return msgs;
}

static batchedObjectIterator *slotsmgrtAsyncCreateIteratorFromCommand(client *c, int usetag, int usekey,
                                                                      long long timeout, long long *remaining)
{
    long long maxbulks;
    if (slotsmgrtAsyncParseNonNegative(c, c->argv[4], "maxbulks", INT_MAX, &maxbulks) != C_OK) return NULL;
    if (maxbulks == 0) maxbulks = SLOTSMGRT_ASYNC_DEFAULT_MAXBULKS;
    if (maxbulks > SLOTSMGRT_ASYNC_MAX_MAXBULKS) maxbulks = SLOTSMGRT_ASYNC_MAX_MAXBULKS;

    long long maxbytes;
    if (slotsmgrtAsyncParseNonNegative(c, c->argv[5], "maxbytes", INT_MAX, &maxbytes) != C_OK) return NULL;
    if (maxbytes == 0) maxbytes = SLOTSMGRT_ASYNC_DEFAULT_MAXBYTES;
    if (maxbytes > SLOTSMGRT_ASYNC_MAX_MAXBYTES) maxbytes = SLOTSMGRT_ASYNC_MAX_MAXBYTES;
    maxbytes = slotsmgrtAsyncMaxBufferLimit(maxbytes);

    batchedObjectIterator *it = createBatchedObjectIterator(timeout, maxbulks, maxbytes);
    *remaining = 0;

    if (usekey) {
        it->use_slot = 0;
        for (int i = 6; i < c->argc; i++) {
            if (usetag) {
                batchedObjectIteratorAddTagged(c->db, it, c->argv[i]);
            } else {
                batchedObjectIteratorAddDirect(it, c->argv[i]);
            }
        }
        return it;
    }

    int slot;
    if (slotsmgrtAsyncParseSlot(c, c->argv[6], &slot) != C_OK) {
        freeBatchedObjectIterator(it);
        return NULL;
    }

    long long numkeys;
    if (slotsmgrtAsyncParseNonNegative(c, c->argv[7], "numkeys", INT_MAX, &numkeys) != C_OK) {
        freeBatchedObjectIterator(it);
        return NULL;
    }
    if (numkeys == 0) numkeys = 100;

    slotsmgrtAsyncCollectSlotKeys(c->db, it, slot, numkeys, usetag);
    it->use_slot = 1;
    it->slot = slot;
    *remaining = kvstoreHashtableSize(c->db->keys, slot);
    return it;
}

/* Codis: authorize every key the batch is about to move with the sync
 * family's one-selector rule (codisCheckBulkPerm, src/slots.c) before a
 * connection is opened or anything is queued, so a single denied key aborts
 * the whole batch with nothing migrated on either side. The tag/slot
 * iterators collect keys the command arguments never name, which the plain
 * processCommand() key check cannot see. */
static int slotsmgrtAsyncCheckBatchPerm(client *c, batchedObjectIterator *it, int perm_flags) {
    unsigned long nkeys = batchedObjectIteratorKeyCount(it);
    robj **bulk = zmalloc(sizeof(robj *) * nkeys);
    batchedObjectIteratorExportKeys(it, bulk);
    int retval = codisCheckBulkPerm(c, bulk, (int)nkeys, perm_flags);
    zfree(bulk);
    return retval;
}

static void slotsmgrtAsyncGenericCommand(client *c, int usetag, int usekey) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }

    if (c->flag.deny_blocking || isPausedActions(PAUSE_ACTION_REPLICA)) {
        addReplyError(c, "async migration is not allowed in a non-blocking context");
        return;
    }

    sds host;
    int port;
    long long timeout;
    if (slotsmgrtAsyncParseTarget(c, &host, &port, &timeout) != C_OK) return;

    if (getSlotsmgrtAsyncClientMigrationStatusOrBlock(c, NULL, 0, 0) != 0) {
        addReplyError(c, "the specified DB is being migrated");
        return;
    }
    if (c->slotsmgrt_flags & CLIENT_SLOTSMGRT_ASYNC_NORMAL_CLIENT) {
        addReplyError(c, "previous operation has not finished");
        return;
    }

    long long remaining = 0;
    batchedObjectIterator *it = slotsmgrtAsyncCreateIteratorFromCommand(c, usetag, usekey, timeout, &remaining);
    if (it == NULL) return;
    if (includeUnconfirmedKeys(c, it, usetag, host, port) != C_OK) {
        freeBatchedObjectIterator(it);
        return;
    }
    if (!batchedObjectIteratorHasKeys(it)) {
        freeBatchedObjectIterator(it);
        if (usekey) {
            addReplyLongLong(c, 0);
        } else {
            addReplyArrayLen(c, 2);
            addReplyLongLong(c, 0);
            addReplyLongLong(c, remaining);
        }
        return;
    }

    if (slotsmgrtAsyncCheckBatchPerm(c, it, SLOTSMGRT_ASYNC_MIGRATE_PERM) != C_OK) {
        freeBatchedObjectIterator(it);
        return;
    }

    slotsmgrtAsyncClient *ac = getOrCreateSlotsmgrtAsyncClient(c->db->id, host, port);
    if (ac == NULL) {
        freeBatchedObjectIterator(it);
        addReplyErrorFormat(c, "create client to %s:%d failed", host, port);
        return;
    }

    serverAssert(ac->batched_iter == NULL);
    ac->timeout = timeout;
    ac->lastuse = mstime();
    ac->batched_iter = it;
    if (ac->c) ac->sending_msgs = slotsmgrtAsyncNextMessagesMicroseconds(ac, 3, 500);

    int ret = getSlotsmgrtAsyncClientMigrationStatusOrBlock(c, NULL, 1, 1);
    if (ret < 0) addReplyError(c, "previous operation has not finished (call fence again)");
    if (!ac->connecting && ac->sending_msgs == 0) {
        slotsmgrtAsyncComplete(ac);
    }
}

/* SLOTSMGRTSLOT-ASYNC host port timeout maxbulks maxbytes slot numkeys */
void slotsmgrtSlotAsyncCommand(client *c) {
    slotsmgrtAsyncGenericCommand(c, 0, 0);
}

/* SLOTSMGRTTAGSLOT-ASYNC host port timeout maxbulks maxbytes slot numkeys */
void slotsmgrtTagSlotAsyncCommand(client *c) {
    slotsmgrtAsyncGenericCommand(c, 1, 0);
}

/* SLOTSMGRTONE-ASYNC host port timeout maxbulks maxbytes key [key ...] */
void slotsmgrtOneAsyncCommand(client *c) {
    slotsmgrtAsyncGenericCommand(c, 0, 1);
}

/* SLOTSMGRTTAGONE-ASYNC host port timeout maxbulks maxbytes key [key ...] */
void slotsmgrtTagOneAsyncCommand(client *c) {
    slotsmgrtAsyncGenericCommand(c, 1, 1);
}

/* Codis: the -DUMP variants never touch the network; they serialize the
 * SLOTSRESTORE-ASYNC commands the migration would send and reply them
 * directly to the caller. */
static void slotsmgrtAsyncDumpGenericCommand(client *c, int usetag) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }

    long long timeout;
    if (slotsmgrtAsyncParseNonNegative(c, c->argv[1], "timeout", INT_MAX, &timeout) != C_OK) return;
    if (timeout == 0) timeout = SLOTSMGRT_ASYNC_DEFAULT_TIMEOUT_MS;

    long long maxbulks;
    if (slotsmgrtAsyncParseNonNegative(c, c->argv[2], "maxbulks", INT_MAX, &maxbulks) != C_OK) return;
    if (maxbulks == 0) maxbulks = SLOTSMGRT_ASYNC_DUMP_DEFAULT_MAXBULKS;

    batchedObjectIterator *it = createBatchedObjectIterator(timeout, maxbulks, INT_MAX);
    /* Codis: -DUMP reports the messages the online path would send; only the
     * dump keeps the standalone `delete` prefix (the online batch sends the
     * `object` message alone). */
    it->emit_delete = 1;
    for (int i = 3; i < c->argc; i++) {
        if (usetag) {
            batchedObjectIteratorAddTagged(c->db, it, c->argv[i]);
        } else {
            batchedObjectIteratorAddDirect(it, c->argv[i]);
        }
    }

    if (batchedObjectIteratorHasKeys(it) &&
        slotsmgrtAsyncCheckBatchPerm(c, it, SLOTSMGRT_ASYNC_DUMP_PERM) != C_OK)
    {
        freeBatchedObjectIterator(it);
        return;
    }

    void *replylen = addReplyDeferredLen(c);
    int total = batchedObjectIteratorReplyAll(c, it);
    setDeferredArrayLen(c, replylen, total);
    freeBatchedObjectIterator(it);
}

/* SLOTSMGRTONE-ASYNC-DUMP timeout maxbulks key [key ...] */
void slotsmgrtOneAsyncDumpCommand(client *c) {
    slotsmgrtAsyncDumpGenericCommand(c, 0);
}

/* SLOTSMGRTTAGONE-ASYNC-DUMP timeout maxbulks key [key ...] */
void slotsmgrtTagOneAsyncDumpCommand(client *c) {
    slotsmgrtAsyncDumpGenericCommand(c, 1);
}

/* SLOTSMGRT-ASYNC-FENCE: block until the current batch boundary (+OK), fail
 * when already fenced, or reply +OK immediately when nothing is in flight. */
void slotsmgrtAsyncFenceCommand(client *c) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }

    if (c->flag.deny_blocking) {
        addReplyError(c, "migration fence is not allowed in a non-blocking context");
        return;
    }
    int ret = getSlotsmgrtAsyncClientMigrationStatusOrBlock(c, NULL, 1, 0);
    if (ret == 0) {
        addReply(c, shared.ok);
    } else if (ret != 1) {
        addReplyError(c, "previous operation has not finished (call fence again)");
    }
}

/* SLOTSMGRT-ASYNC-CANCEL: drop the cached migration client; the in-flight
 * batch is aborted and every source key stays. Replies 1 when a client was
 * released, 0 otherwise. */
void slotsmgrtAsyncCancelCommand(client *c) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }

    addReplyLongLong(c, releaseSlotsmgrtAsyncClient(c->db->id, "interrupted: canceled"));
}

/* SLOTSMGRT-ASYNC-STATUS: 18-element key/value array, or a null array when
 * the DB has no cached migration client. */
void slotsmgrtAsyncStatusCommand(client *c) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }

    slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(c->db->id);
    if (!ac->c && !ac->connecting) {
        addReplyNullArray(c);
        return;
    }

    addReplyArrayLen(c, 18);
    addReplyBulkCString(c, "host");
    addReplyBulkCString(c, ac->host);
    addReplyBulkCString(c, "port");
    addReplyBulkLongLong(c, ac->port);
    addReplyBulkCString(c, "used");
    addReplyBulkLongLong(c, ac->used);
    addReplyBulkCString(c, "timeout");
    addReplyBulkLongLong(c, ac->timeout);
    addReplyBulkCString(c, "lastuse");
    addReplyBulkLongLong(c, ac->lastuse);
    addReplyBulkCString(c, "since_lastuse");
    addReplyBulkLongLong(c, mstime() - ac->lastuse);
    addReplyBulkCString(c, "sending_msgs");
    addReplyBulkLongLong(c, ac->sending_msgs);
    addReplyBulkCString(c, "blocked_clients");
    addReplyBulkLongLong(c, ac->blocked_list ? listLength(ac->blocked_list) : 0);
    addReplyBulkCString(c, "batched_iterator");
    if (ac->batched_iter == NULL) {
        addReplyNullArray(c);
    } else {
        addReplyArrayLen(c, 10);
        addReplyBulkCString(c, "keys");
        addReplyBulkLongLong(c, batchedObjectIteratorKeyCount(ac->batched_iter));
        addReplyBulkCString(c, "timeout");
        addReplyBulkLongLong(c, ac->batched_iter->timeout);
        addReplyBulkCString(c, "maxbulks");
        addReplyBulkLongLong(c, ac->batched_iter->maxbulks);
        addReplyBulkCString(c, "maxbytes");
        addReplyBulkLongLong(c, ac->batched_iter->maxbytes);
        addReplyBulkCString(c, "emitted_msgs");
        addReplyBulkLongLong(c, ac->batched_iter->emitted_msgs);
    }
}

/* SLOTSMGRT-EXEC-WRAPPER hash-key command [args...] lives in src/slots.c;
 * its status-1 fence consults codisAsyncMigrationInProgress() above. */

/* Codis: per-DB timeout sweep, called from serverCron() every second like
 * the Redis 8 tree (together with the sync family's slotsmgrt_cleanup()). */
void slotsmgrtAsyncCleanup(void) {
    if (server.slotsmgrt_cached_clients == NULL) return;
    for (int i = 0; i < server.dbnum; i++) {
        slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(i);
        if (!ac->c && !ac->connecting) continue;

        long long elapsed = mstime() - ac->lastuse;
        long long timeout = slotsmgrtAsyncClientIsActive(ac) ? ac->timeout : SLOTSMGRT_ASYNC_IDLE_TIMEOUT_MS;
        if (elapsed > timeout) {
            releaseSlotsmgrtAsyncClient(i, slotsmgrtAsyncClientIsActive(ac) ?
                                        "interrupted: migration timeout" :
                                        "interrupted: idle timeout");
        }
    }
}

/* Codis: freeClient() hook. The cached migration client unlinks its per-DB
 * state (notifying fenced clients), a fence client removes itself from its
 * fence queue before blocked.c unblocks it. */
void slotsmgrtAsyncUnlinkClient(client *c) {
    if (c->slotsmgrt_flags & CLIENT_SLOTSMGRT_ASYNC_CACHED_CLIENT) {
        slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(c->db->id);
        serverAssert(ac->c == c);
        unlinkSlotsmgrtAsyncClient(ac, "interrupted: connection closed");
    }
    if (c->slotsmgrt_flags & CLIENT_SLOTSMGRT_ASYNC_NORMAL_CLIENT) {
        unlinkSlotsmgrtAsyncNormalClient(c);
    }
}

/* Codis: the ACK reply builder. A non-zero errcode also closes the
 * connection so a half-authenticated or failed restore never lingers. */
static int slotsrestoreReplyAck(client *c, int err_code, const char *fmt, ...) {
    va_list ap;
    va_start(ap, fmt);
    sds msg = sdscatvprintf(sdsempty(), fmt, ap);
    va_end(ap);

    addReplyArrayLen(c, 3);
    addReplyBulkCString(c, "SLOTSRESTORE-ASYNC-ACK");
    addReplyBulkLongLong(c, err_code);
    addReplyBulkSds(c, msg);

    if (err_code != 0) c->flag.close_after_reply = 1;
    return err_code == 0 ? C_OK : C_ERR;
}

static int slotsrestoreAsyncPayloadExpectedType(const char *cmd) {
    if (!strcasecmp(cmd, "object")) return -1;
    if (!strcasecmp(cmd, "string")) return OBJ_STRING;
    if (!strcasecmp(cmd, "list")) return OBJ_LIST;
    if (!strcasecmp(cmd, "hash")) return OBJ_HASH;
    if (!strcasecmp(cmd, "dict")) return OBJ_SET;
    if (!strcasecmp(cmd, "zset")) return OBJ_ZSET;
    return -2;
}

/* Codis: write one restored object on the target. TTL handling matches the
 * batch-3 SLOTSRESTORE semantics: the absolute expiry is resolved once, an
 * already-expired item is never created (its stale local copy is removed and
 * the removal propagated as DEL), and the batch is propagated with a zero
 * TTL followed by an explicit absolute PEXPIREAT so replica/AOF replay never
 * restarts the TTL (codisSlotsrestorePropagateItem(), src/slots.c). */
static int slotsrestoreAsyncRestoreObjectPayload(client *c, robj *key, long long ttl, robj *payload_obj,
                                                 int expected_type)
{
    /* Codis: the TTL was already validated by slotsrestoreAsyncHandle()
     * (>= 0 and within the upper bound, before anything was written). */
    sds buf = objectGetVal(payload_obj);
    if (verifyDumpPayload((unsigned char *)buf, sdslen(buf), NULL) != C_OK) {
        return slotsrestoreReplyAck(c, -1, "dump payload version or checksum are wrong");
    }

    rio payload;
    rioInitWithBuffer(&payload, buf);
    int type = rdbLoadObjectType(&payload);
    robj *val = NULL;
    if (type == -1 ||
        (val = rdbLoadObject(type, &payload, objectGetVal(key), c->db->id, NULL, RDBFLAGS_NONE, 0)) == NULL)
    {
        return slotsrestoreReplyAck(c, -1, "bad data format");
    }

    int val_type = val->type;
    if (expected_type != -1 && val_type != expected_type) {
        decrRefCount(val);
        return slotsrestoreReplyAck(c, -1, "wrong payload type (expect=%d,got=%d)", expected_type, val_type);
    }

    mstime_t expireat = 0;
    if (ttl != 0) expireat = commandTimeSnapshot() + ttl;

    int expired_del = 0;
    if (expireat != 0 && checkAlreadyExpired(expireat)) {
        if (dbDelete(c->db, key)) {
            signalModifiedKey(c, c->db, key);
            server.dirty++;
            expired_del = 1;
        }
        decrRefCount(val);
    } else {
        /* dbAdd() consumes the value reference. */
        dbDelete(c->db, key);
        dbAdd(c->db, key, &val);
        if (expireat != 0) setExpire(c, c->db, key, expireat);
        signalModifiedKey(c, c->db, key);
        server.dirty++;
    }

    preventCommandPropagation(c);
    codisSlotsrestorePropagateItem(c, key, payload_obj, 1, expired_del, expireat);
    return slotsrestoreReplyAck(c, 0, "1");
}

static int slotsrestoreAsyncHandle(client *c) {
    /* Codis: refuse while this server is itself migrating the DB out, so a
     * chained migration never writes behind its own fence. */
    if (getSlotsmgrtAsyncClientMigrationStatusOrBlock(c, NULL, 0, 0) != 0) {
        return slotsrestoreReplyAck(c, -1, "the specified DB is being migrated");
    }

    if (c->argc < 2) {
        return slotsrestoreReplyAck(c, -1, "wrong number of arguments (argc=%d,cmd=)", c->argc);
    }

    const char *cmd = objectGetVal(c->argv[1]);
    if (c->argc < 3) {
        return slotsrestoreReplyAck(c, -1, "wrong number of arguments (argc=%d,cmd=%s)", c->argc, cmd);
    }

    robj *key = c->argv[2];

    if (!strcasecmp(cmd, "delete")) {
        if (c->argc != 3) {
            return slotsrestoreReplyAck(c, -1, "wrong number of arguments (argc=%d,cmd=%s)", c->argc, cmd);
        }
        int deleted = dbDelete(c->db, key);
        if (deleted) {
            signalModifiedKey(c, c->db, key);
            server.dirty++;
            preventCommandPropagation(c);
            codisSlotsrestorePropagateItem(c, key, NULL, 0, 1, 0);
        }
        return slotsrestoreReplyAck(c, 0, deleted ? "1" : "0");
    }

    if (c->argc < 4) {
        return slotsrestoreReplyAck(c, -1, "wrong number of arguments (argc=%d,cmd=%s)", c->argc, cmd);
    }

    long long ttl;
    /* Codis: TTL rules identical to the committed sync SLOTSRESTORE
     * (src/slots.c): a non-integer is rejected with the generic error, a
     * negative TTL with "invalid ttl value, must be >= 0", and the upper
     * bound is checked BEFORE `now + ttl` is computed — all before anything
     * is written for this message. */
    if (getLongLongFromObject(c->argv[3], &ttl) != C_OK) {
        return slotsrestoreReplyAck(c, -1, "value is not an integer or out of range");
    }
    if (ttl < 0) {
        return slotsrestoreReplyAck(c, -1, "invalid ttl value, must be >= 0");
    }
    if (ttl != 0 && ttl > LLONG_MAX - commandTimeSnapshot()) {
        return slotsrestoreReplyAck(c, -1, "invalid expire time in 'slotsrestore' command");
    }

    if (!strcasecmp(cmd, "expire")) {
        if (c->argc != 4) {
            return slotsrestoreReplyAck(c, -1, "wrong number of arguments (argc=%d,cmd=%s)", c->argc, cmd);
        }
        if (lookupKeyWrite(c->db, key) == NULL) {
            return slotsrestoreReplyAck(c, -1, "the specified key doesn't exist (%s)", (char *)objectGetVal(key));
        }
        mstime_t expireat = (ttl != 0) ? commandTimeSnapshot() + ttl : 0;
        if (ttl != 0) {
            setExpire(c, c->db, key, expireat);
        } else {
            removeExpire(c->db, key);
        }
        signalModifiedKey(c, c->db, key);
        server.dirty++;
        /* Codis: propagate the absolute expiry so replica/AOF replay never
         * restarts a TTL (same rule as the sync SLOTSRESTORE); a cleared TTL
         * is propagated as PERSIST. The command's own (relative-TTL)
         * propagation is replaced, not stacked. */
        preventCommandPropagation(c);
        if (ttl != 0) {
            robj *when = createStringObjectFromLongLong(expireat);
            robj *pargv[3] = {shared.pexpireat, key, when};
            alsoPropagate(c->db->id, pargv, 3, PROPAGATE_AOF | PROPAGATE_REPL, c->slot);
            decrRefCount(when);
        } else {
            robj *pargv[2] = {shared.persist, key};
            alsoPropagate(c->db->id, pargv, 2, PROPAGATE_AOF | PROPAGATE_REPL, c->slot);
        }
        return slotsrestoreReplyAck(c, 0, "1");
    }

    int expected_type = slotsrestoreAsyncPayloadExpectedType(cmd);
    if (expected_type != -2) {
        if (c->argc != 5) {
            return slotsrestoreReplyAck(c, -1, "wrong number of arguments (argc=%d,cmd=%s)", c->argc, cmd);
        }
        return slotsrestoreAsyncRestoreObjectPayload(c, key, ttl, c->argv[4], expected_type);
    }

    return slotsrestoreReplyAck(c, -1, "unknown command (argc=%d,cmd=%s)", c->argc, cmd);
}

/* SLOTSRESTORE-ASYNC delete key | expire key ttlms | <type> key ttlms payload */
void slotsrestoreAsyncCommand(client *c) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }
    if (c->argc == 4 && mustObeyClient(c) && !strcasecmp(objectGetVal(c->argv[1]), "pending")) {
        server.dirty += codisSetMigrationPending(c->db, c->argv[2], objectGetVal(c->argv[3]));
        return;
    }
    slotsrestoreAsyncHandle(c);
}

static void slotsrestoreAsyncAuthReply(client *c, robj *username, robj *password) {
    robj *err = NULL;
    int result = ACLAuthenticateUser(c, username, password, &err);
    if (result == AUTH_OK) {
        slotsrestoreReplyAck(c, 0, "OK");
    } else if (result == AUTH_ERR) {
        slotsrestoreReplyAck(c, -1, "%s", err ? (char *)objectGetVal(err) : "invalid username-password pair or user is disabled");
    }
    if (err) decrRefCount(err);
}

/* SLOTSRESTORE-ASYNC-AUTH password */
void slotsrestoreAsyncAuthCommand(client *c) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }
    redactClientCommandArgument(c, 1);
    if (DefaultUser->flags & USER_FLAG_NOPASS) {
        slotsrestoreReplyAck(c, -1, "Client sent AUTH, but no password is set");
        return;
    }
    slotsrestoreAsyncAuthReply(c, shared.default_username, c->argv[1]);
}

/* SLOTSRESTORE-ASYNC-AUTH2 username password */
void slotsrestoreAsyncAuth2Command(client *c) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }
    redactClientCommandArgument(c, 2);
    slotsrestoreAsyncAuthReply(c, c->argv[1], c->argv[2]);
}

/* SLOTSRESTORE-ASYNC-SELECT index */
void slotsrestoreAsyncSelectCommand(client *c) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }
    /* Codis: switching the restore connection's DB must not bypass the ACL.
     * A migration user may SELECT only when the same selector that grants
     * the command also grants `select`; otherwise the handshake fails here —
     * before the source stages or sends any restore message. */
    struct serverCommand *select_cmd = lookupCommandByCString("select");
    if (select_cmd != NULL) {
        int acl_idx;
        int acl_retval = ACLCheckAllUserCommandPerm(c->user, select_cmd, c->argv, c->argc, c->db->id, &acl_idx);
        if (acl_retval != ACL_OK) {
            sds msg = getAclErrorMessage(acl_retval, c->user, select_cmd, objectGetVal(c->argv[0]), 0);
            addACLLogEntry(c, acl_retval, ACL_LOG_CTX_TOPLEVEL, 0, NULL, NULL);
            slotsrestoreReplyAck(c, -1, "select failed: %s", (char *)msg);
            sdsfree(msg);
            return;
        }
    }
    long long db;
    if (getLongLongFromObject(c->argv[1], &db) != C_OK ||
        db < 0 || db > INT_MAX || selectDb(c, (int)db) != C_OK)
    {
        slotsrestoreReplyAck(c, -1, "invalid DB index (%s)", (char *)objectGetVal(c->argv[1]));
        return;
    }
    slotsrestoreReplyAck(c, 0, "OK");
}

/* Codis: delete the delivered source keys and propagate the removal as one
 * DEL so the replica and the AOF replay the same deletion (Redis 8
 * semantics; the sync family's codisSlotsmgrtRemoveKeys() does the same). */
static void slotsmgrtAsyncDeleteSourceKeys(client *c, batchedObjectIterator *it) {
    unsigned long keycount = listLength(it->removed_keys);
    robj **propargv = keycount ? zmalloc(sizeof(robj *) * (keycount + 1)) : NULL;
    int propargc = 0;

    if (propargv != NULL) propargv[propargc++] = shared.del;

    while (listLength(it->removed_keys) != 0) {
        listNode *head = listFirst(it->removed_keys);
        robj *key = listNodeValue(head);
        if (c->db->codis_pending) updateMigrationPending(c->db, key, "");
        if (dbSyncDelete(c->db, key)) {
            signalModifiedKey(c, c->db, key);
            server.dirty++;
            it->migrated++;
            if (propargv != NULL) propargv[propargc++] = key;
        }
        listDelNode(it->removed_keys, head);
    }

    if (propargc > 1) {
        alsoPropagate(c->db->id, propargv, propargc, PROPAGATE_AOF | PROPAGATE_REPL, c->slot);
        preventCommandPropagation(c);
    }
    zfree(propargv);
}

static int slotsrestoreAsyncAckHandle(client *c) {
    slotsmgrtAsyncClient *ac = getSlotsmgrtAsyncClient(c->db->id);
    if (ac->c != c) {
        addReplyError(c, "invalid client, permission denied");
        return C_ERR;
    }

    long long errcode;
    if (getLongLongFromObject(c->argv[1], &errcode) != C_OK) {
        addReplyErrorFormat(c, "invalid errcode (%s)", (char *)objectGetVal(c->argv[1]));
        return C_ERR;
    }

    const char *errmsg = objectGetVal(c->argv[2]);
    if (errcode != 0) {
        serverLog(LL_WARNING, "slotsmgrt_async: ack[%lld] %s", errcode, errmsg ? errmsg : "(null)");
        unlinkSlotsmgrtAsyncClient(ac, errmsg ? errmsg : "interrupted: restore async ack error");
        return C_ERR;
    }

    if (ac->batched_iter == NULL) {
        addReplyError(c, "invalid iterator (NULL)");
        return C_ERR;
    }
    if (ac->sending_msgs == 0) {
        addReplyError(c, "invalid pending messages");
        return C_ERR;
    }

    /* Codis: the same accounting core the dedicated ACK reader uses. */
    slotsmgrtAsyncAckSuccess(c, ac);
    if (ac->sending_msgs == 0) slotsmgrtAsyncComplete(ac);
    return C_OK;
}

/* SLOTSRESTORE-ASYNC-ACK errcode message */
void slotsrestoreAsyncAckCommand(client *c) {
    if (!server.codis_enabled) {
        addReplyError(c, "codis mode is disabled");
        return;
    }
    if (slotsrestoreAsyncAckHandle(c) != C_OK) {
        c->flag.close_after_reply = 1;
    }
}
