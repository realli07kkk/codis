/* ==========================================================================
 * Codis: read-only HTTP export of the latest completed RDB file
 * (GET /codis/rdb/latest on the normal client port).
 *
 * Ported from the Redis 8 codis-server tree (src/codis_rdb_export.c) through
 * the Valkey 9.2 threading model:
 *   - recognition is a per-connection state machine
 *     (client.codis_rdb_export_probe: UNDETERMINED -> EXPORT | NOT_EXPORT)
 *     that is decided once, on the connection's first request. The HTTP
 *     shape is only probed while the state is UNDETERMINED; the first bytes
 *     that are not an export request mark NOT_EXPORT (final), and the RESP
 *     parser marks NOT_EXPORT as soon as it consumes anything
 *     (codisRdbExportNoteRespInput() from parseInputBuffer()), so a later
 *     read that starts at qb_pos 0 again (the query buffer is trimmed after a
 *     partially parsed command) cannot re-trigger the export;
 *   - one predicate, codisRdbExportTryHandle(), serves both read paths: on an
 *     IO worker it only records the read result in the per-read flags
 *     (READ_FLAGS_CODIS_RDB_EXPORT_CANDIDATE / READ_FLAGS_CODIS_RDB_NOT_EXPORT),
 *     which the main thread consumes in processClientIOReadsDone() and then
 *     runs the handling (mutable server config reads, file open, response);
 *     without IO threads the handling runs inline from readQueryFromClient().
 *     The worker never touches ClientFlags or the export state;
 *   - an active export client is pinned to the main thread by
 *     clientMustStayOnMainThread() (src/io_threads.c), so it is never handed
 *     to IO threads again for read or write;
 *   - the complete 9-byte RDB header is validated: the magic prefix and the
 *     "%03d" RDB version written by rdbWriteHeader() (rdb.c), e.g.
 *     "VALKEY081" for RDB_VERSION 81 — not just a 5-byte prefix (D10).
 *
 * The HTTP bytes, the streaming protocol (status line, headers, Content-Length
 * body framing, Connection: close) and the token-bucket rate limit are
 * byte-for-byte identical to the Redis 8 implementation: the Codis dashboard
 * (pkg/topom/topom_rdb_analysis_remote_fetch.go) issues GET /codis/rdb/latest
 * with an X-Codis-RDB-Auth header and parses status code, Content-Length and
 * Content-Disposition verbatim.
 * ========================================================================== */
#include "server.h"
#include "io_threads.h"

#include <ctype.h>
#include <errno.h>
#include <fcntl.h>
#include <strings.h>
#include <sys/stat.h>
#include <unistd.h>

#define CODIS_RDB_EXPORT_PATH "/codis/rdb/latest"
#define CODIS_RDB_EXPORT_AUTH_HEADER "X-Codis-RDB-Auth"
#define CODIS_RDB_EXPORT_MAX_HEADER (1024*8)

/* Codis: Valkey reads small requests into a per-thread shared query buffer
 * (networking.c, not exposed through server.h); the export hands it back
 * empty when it takes the connection over (codisRdbExportStartState). */
extern _Thread_local sds thread_shared_qb;

typedef struct codisRdbExportState {
    int fd;
    sds filename;
    sds header;
    size_t header_sent;
    off_t filesize;
    off_t sent_file_bytes;
    time_t mtime;
    char buf[PROTO_IOBUF_LEN];
    size_t buf_len;
    size_t buf_sent;
    long long resume_time_event_id;
    int throttle_paused;
} codisRdbExportState;

typedef struct codisRdbExportFile {
    int fd;
    sds filename;
    off_t filesize;
    time_t mtime;
} codisRdbExportFile;

static void codisRdbExportWriteHandler(connection *conn);
static void codisRdbExportAbort(client *c, const char *reason);
static void codisRdbExportResumeClient(client *c, codisRdbExportState *state,
                                       int delete_timer);
static long long codisRdbExportResumeTimeProc(struct aeEventLoop *eventLoop,
                                              long long id, void *clientData);

static void codisRdbExportHandOffToMainThread(client *c) {
    /* Codis: on an IO thread only the read result is recorded, in the
     * per-read flags; processClientIOReadsDone() consumes it on the main
     * thread and does the handling. No ClientFlags / export-state writes
     * happen on the worker path (D9). */
    c->read_flags |= READ_FLAGS_CODIS_RDB_EXPORT_CANDIDATE;
}

static int codisRdbExportTokenEquals(const char *p, size_t len, const char *token) {
    size_t token_len = strlen(token);
    return len == token_len && memcmp(p, token, token_len) == 0;
}

static const char *codisRdbExportFindCRLF(const char *p, size_t len) {
    for (size_t i = 0; i + 1 < len; i++) {
        if (p[i] == '\r' && p[i+1] == '\n') return p + i;
    }
    return NULL;
}

static const char *codisRdbExportFindHeaderEnd(const char *p, size_t len) {
    for (size_t i = 0; i + 3 < len; i++) {
        if (p[i] == '\r' && p[i+1] == '\n' &&
            p[i+2] == '\r' && p[i+3] == '\n') return p + i + 4;
    }
    return NULL;
}

static int codisRdbExportGetRequestLineMatches(const char *p, size_t len) {
    const char *req10 = "GET " CODIS_RDB_EXPORT_PATH " HTTP/1.0";
    const char *req11 = "GET " CODIS_RDB_EXPORT_PATH " HTTP/1.1";
    size_t req_len = strlen(req10);
    size_t cmp_len = len < req_len ? len : req_len;

    return memcmp(p, req10, cmp_len) == 0 || memcmp(p, req11, cmp_len) == 0;
}

static int codisRdbExportVersionOk(const char *p, size_t len) {
    return codisRdbExportTokenEquals(p, len, "HTTP/1.0") ||
           codisRdbExportTokenEquals(p, len, "HTTP/1.1");
}

static int codisRdbExportParseRequestLine(const char *line, size_t len,
                                          int *is_export_get)
{
    const char *sp1 = memchr(line, ' ', len);
    if (!sp1) return C_ERR;
    const char *sp2 = memchr(sp1 + 1, ' ', len - (sp1 + 1 - line));
    if (!sp2) return C_ERR;

    size_t method_len = sp1 - line;
    const char *target = sp1 + 1;
    size_t target_len = sp2 - target;
    const char *version = sp2 + 1;
    size_t version_len = len - (version - line);

    if (memchr(version, ' ', version_len)) return C_ERR;

    int target_exact = codisRdbExportTokenEquals(target, target_len, CODIS_RDB_EXPORT_PATH);
    int version_ok = codisRdbExportVersionOk(version, version_len);
    int method_get = codisRdbExportTokenEquals(line, method_len, "GET");

    *is_export_get = 0;

    if (target_exact && version_ok && method_get) {
        *is_export_get = 1;
        return C_OK;
    }

    return C_ERR;
}

static int codisRdbExportHeaderNameEquals(const char *p, size_t len, const char *name) {
    size_t name_len = strlen(name);
    if (len != name_len) return 0;
    for (size_t i = 0; i < len; i++) {
        if (tolower((unsigned char)p[i]) != tolower((unsigned char)name[i]))
            return 0;
    }
    return 1;
}

static int codisRdbExportFindHeader(const char *headers, size_t len,
                                    const char *name,
                                    const char **value, size_t *value_len)
{
    const char *p = headers;
    const char *end = headers + len;

    while (p < end) {
        const char *line_end = codisRdbExportFindCRLF(p, end - p);
        if (!line_end) return 0;
        if (line_end == p) return 0;

        const char *colon = memchr(p, ':', line_end - p);
        if (colon) {
            const char *name_end = colon;
            while (name_end > p && (name_end[-1] == ' ' || name_end[-1] == '\t'))
                name_end--;

            const char *v = colon + 1;
            while (v < line_end && (*v == ' ' || *v == '\t')) v++;
            const char *v_end = line_end;
            while (v_end > v && (v_end[-1] == ' ' || v_end[-1] == '\t'))
                v_end--;

            if (codisRdbExportHeaderNameEquals(p, name_end - p, name)) {
                *value = v;
                *value_len = v_end - v;
                return 1;
            }
        }
        p = line_end + 2;
    }
    return 0;
}

/* Codis: Valkey keeps time_independent_strcmp() static inside acl.c, so the
 * constant-time comparison is reproduced here verbatim (same semantics as the
 * Redis 8 acl.c helper used by the original patch). */
static int codisRdbExportTimeIndependentStrEqual(const char *a, const char *b, int len) {
    int diff = 0;
    for (int j = 0; j < len; j++) {
        diff |= (a[j] ^ b[j]);
    }
    return diff; /* If zero strings are the same. */
}

static int codisRdbExportAuthMatches(const char *value, size_t value_len) {
    char *auth = server.codis_rdb_export_auth;
    size_t auth_len = auth ? strlen(auth) : 0;

    if (auth_len == 0 || value_len != auth_len || value_len > INT_MAX)
        return 0;
    return codisRdbExportTimeIndependentStrEqual(value, auth, (int)value_len) == 0;
}

/* Codis: the RDB header is 9 bytes: magic prefix + "%03d" RDB version (D10).
 * Verified against rdbWriteHeader() (rdb.c) below. */
#define CODIS_RDB_EXPORT_HEADER_LEN 9

/* Codis: reproduce the header written by rdbWriteHeader() (rdb.c) verbatim —
 * rdbUseValkeyMagic() selects "VALKEY" for RDB_VERSION 81 (rdb.h) and the
 * version is printed with at most three digits, so the result is
 * "VALKEY081". */
static void codisRdbExportExpectedHeader(char *out, size_t out_len) {
    const char *magic_prefix = rdbUseValkeyMagic(RDB_VERSION) ? "VALKEY" : "REDIS0";
    serverAssert(out_len >= CODIS_RDB_EXPORT_HEADER_LEN + 1);
    snprintf(out, out_len, "%s%03d", magic_prefix, RDB_VERSION);
}

static int codisRdbExportReadHeader(int fd, char header[CODIS_RDB_EXPORT_HEADER_LEN]) {
    size_t done = 0;
    while (done < CODIS_RDB_EXPORT_HEADER_LEN) {
        ssize_t nread = pread(fd, header + done, CODIS_RDB_EXPORT_HEADER_LEN - done, done);
        if (nread == -1) {
            if (errno == EINTR) continue;
            return C_ERR;
        }
        if (nread == 0) return C_ERR;
        done += nread;
    }
    return C_OK;
}

static int codisRdbExportOpenDbfilename(codisRdbExportFile *file, const char **reason) {
    char *filename = server.rdb_filename;
    struct stat lst, fst;
    char header[CODIS_RDB_EXPORT_HEADER_LEN];
    char expected[CODIS_RDB_EXPORT_HEADER_LEN + 1];

    memset(file, 0, sizeof(*file));
    file->fd = -1;
    *reason = "unknown";

    if (filename == NULL || filename[0] == '\0') {
        *reason = "empty-dbfilename";
        return C_ERR;
    }
    if (strchr(filename, '/') != NULL || strchr(filename, '\\') != NULL) {
        *reason = "path-dbfilename";
        return C_ERR;
    }

    size_t filename_len = strlen(filename);
    if (filename_len < 4 || strcasecmp(filename + filename_len - 4, ".rdb") != 0) {
        *reason = "non-rdb-dbfilename";
        return C_ERR;
    }

    if (lstat(filename, &lst) == -1) {
        *reason = "lstat-failed";
        return C_ERR;
    }
    if (!S_ISREG(lst.st_mode)) {
        *reason = "not-regular-file";
        return C_ERR;
    }

#ifdef O_CLOEXEC
    int fd = open(filename, O_RDONLY | O_CLOEXEC);
#else
    int fd = open(filename, O_RDONLY);
#endif
    if (fd == -1) {
        *reason = "open-failed";
        return C_ERR;
    }

    if (fstat(fd, &fst) == -1) {
        *reason = "fstat-failed";
        close(fd);
        return C_ERR;
    }
    if (lst.st_dev != fst.st_dev || lst.st_ino != fst.st_ino ||
        lst.st_mode != fst.st_mode || !S_ISREG(fst.st_mode))
    {
        *reason = "identity-changed";
        close(fd);
        return C_ERR;
    }
    /* Codis: validate the complete header — magic AND "%03d" version digits —
     * so a file whose first five bytes merely spell the magic (or that was
     * written by a different RDB version) is not served (D10). */
    codisRdbExportExpectedHeader(expected, sizeof(expected));
    if (fst.st_size < CODIS_RDB_EXPORT_HEADER_LEN ||
        codisRdbExportReadHeader(fd, header) == C_ERR ||
        memcmp(header, expected, CODIS_RDB_EXPORT_HEADER_LEN) != 0)
    {
        *reason = "bad-rdb-header";
        close(fd);
        return C_ERR;
    }

    file->fd = fd;
    file->filename = sdsnew(filename);
    file->filesize = fst.st_size;
    file->mtime = fst.st_mtime;
    return C_OK;
}

static sds codisRdbExportAppendHeaderFilename(sds out, const char *filename) {
    for (const char *p = filename; *p; p++) {
        unsigned char ch = (unsigned char)*p;
        if (ch < ' ' || ch == '"' || ch == '\\' || ch == '\r' || ch == '\n')
            out = sdscatlen(out, "_", 1);
        else
            out = sdscatlen(out, p, 1);
    }
    return out;
}

static void codisRdbExportAccountWritten(client *c, ssize_t nwritten) {
    if (nwritten <= 0) return;
    /* Codis: the export write handler only runs on the main thread (the
     * client is pinned), so the plain update used by the Valkey networking
     * code replaces the Redis 8 atomicIncr(). */
    server.stat_net_output_bytes += nwritten;
    c->net_output_bytes += nwritten;
    c->last_interaction = server.unixtime;
}

static long long codisRdbExportRateBurst(void) {
    if (server.codis_rdb_export_rate_limit == 0) return 0;
    size_t burst = server.codis_rdb_export_rate_limit;
    if (burst > NET_MAX_WRITES_PER_EVENT) burst = NET_MAX_WRITES_PER_EVENT;
    if (burst == 0) burst = 1;
    return (long long)burst;
}

static void codisRdbExportRefillRateLimit(mstime_t now) {
    if (server.codis_rdb_export_rate_limit == 0) return;

    long long burst = codisRdbExportRateBurst();
    if (server.codis_rdb_export_rate_tokens > burst)
        server.codis_rdb_export_rate_tokens = burst;
    else if (server.codis_rdb_export_rate_tokens < 0)
        server.codis_rdb_export_rate_tokens = 0;

    if (server.codis_rdb_export_rate_last_ms == 0 ||
        server.codis_rdb_export_rate_last_ms > now)
    {
        server.codis_rdb_export_rate_tokens = burst;
        server.codis_rdb_export_rate_last_ms = now;
        return;
    }

    mstime_t elapsed = now - server.codis_rdb_export_rate_last_ms;
    if (elapsed <= 0) return;

    long double generated =
        (long double)server.codis_rdb_export_rate_limit * (long double)elapsed / 1000.0L;
    if (generated < 1.0L) return;

    /* Codis: clamp the refill to the bucket's remaining capacity before the
     * integer conversion. Tokens were normalized to [0, burst] above, so the
     * converted value is at most (burst - tokens) <= burst and the conversion
     * can never overflow, whatever the configured rate (no LLONG_MAX bound
     * cast is involved). */
    long double capacity = (long double)(burst - server.codis_rdb_export_rate_tokens);
    if (generated >= capacity) {
        server.codis_rdb_export_rate_tokens = burst;
    } else {
        server.codis_rdb_export_rate_tokens += (long long)generated;
    }
    server.codis_rdb_export_rate_last_ms = now;
}

void codisRdbExportRateLimitChanged(void) {
    mstime_t now = mstime();

    if (server.codis_rdb_export_rate_limit == 0) {
        server.codis_rdb_export_rate_tokens = 0;
        server.codis_rdb_export_rate_last_ms = 0;
    } else {
        long long burst = codisRdbExportRateBurst();
        if (server.codis_rdb_export_rate_last_ms == 0 ||
            server.codis_rdb_export_rate_tokens > burst)
            server.codis_rdb_export_rate_tokens = burst;
        else if (server.codis_rdb_export_rate_tokens < 0)
            server.codis_rdb_export_rate_tokens = 0;
        server.codis_rdb_export_rate_last_ms = now;
    }

    listIter li;
    listNode *ln;
    listRewind(server.clients, &li);
    while ((ln = listNext(&li)) != NULL) {
        client *c = listNodeValue(ln);
        codisRdbExportState *state = c->codis_rdb_export_state;
        if (state && state->throttle_paused)
            codisRdbExportResumeClient(c, state, 1);
    }
}

static size_t codisRdbExportBodyAllowance(size_t written_in_event) {
    if (written_in_event >= NET_MAX_WRITES_PER_EVENT) return 0;

    size_t event_left = NET_MAX_WRITES_PER_EVENT - written_in_event;
    if (server.codis_rdb_export_rate_limit == 0) return event_left;

    codisRdbExportRefillRateLimit(mstime());
    if (server.codis_rdb_export_rate_tokens <= 0) return 0;
    if ((unsigned long long)server.codis_rdb_export_rate_tokens < event_left)
        return (size_t)server.codis_rdb_export_rate_tokens;
    return event_left;
}

static void codisRdbExportConsumeBodyBytes(size_t n) {
    if (server.codis_rdb_export_rate_limit == 0 || n == 0) return;
    if ((unsigned long long)server.codis_rdb_export_rate_tokens <= n)
        server.codis_rdb_export_rate_tokens = 0;
    else
        server.codis_rdb_export_rate_tokens -= n;
}

static long long codisRdbExportResumeDelayMs(void) {
    if (server.codis_rdb_export_rate_limit == 0) return 0;

    codisRdbExportRefillRateLimit(mstime());
    long long burst = codisRdbExportRateBurst();
    long long tokens = server.codis_rdb_export_rate_tokens;
    if (tokens >= burst) return 0;
    if (tokens < 0) tokens = 0;

    unsigned long long missing = (unsigned long long)(burst - tokens);
    unsigned long long rate = (unsigned long long)server.codis_rdb_export_rate_limit;
    unsigned long long delay = (missing * 1000 + rate - 1) / rate;
    if (delay == 0) delay = 1;
    if (delay > LLONG_MAX) delay = LLONG_MAX;
    return (long long)delay;
}

static void codisRdbExportPauseUntilBudget(client *c, codisRdbExportState *state) {
    if (server.codis_rdb_export_rate_limit == 0 || state->throttle_paused) return;

    long long delay = codisRdbExportResumeDelayMs();
    if (delay <= 0) delay = 1;

    if (c->conn) connSetWriteHandler(c->conn, NULL);
    state->throttle_paused = 1;
    state->resume_time_event_id =
        aeCreateTimeEvent(server.el, delay, codisRdbExportResumeTimeProc, c, NULL);
    if (state->resume_time_event_id == AE_DELETED_EVENT_ID) {
        state->throttle_paused = 0;
        codisRdbExportAbort(c, "rate-limit timer creation failed");
    }
}

static void codisRdbExportClearResumeTimer(codisRdbExportState *state) {
    if (state->resume_time_event_id != AE_DELETED_EVENT_ID) {
        aeDeleteTimeEvent(server.el, state->resume_time_event_id);
        state->resume_time_event_id = AE_DELETED_EVENT_ID;
    }
}

static void codisRdbExportFinish(client *c) {
    if (c->conn) connSetWriteHandler(c->conn, NULL);
    codisRdbExportCleanupClient(c);
    freeClientAsync(c);
}

static void codisRdbExportAbort(client *c, const char *reason) {
    codisRdbExportState *state = c->codis_rdb_export_state;
    if (state && state->fd != -1) {
        serverLog(LL_WARNING,
            "Codis RDB export aborted for %s after %lld/%lld bytes: %s",
            state->filename ? state->filename : "?", (long long)state->sent_file_bytes,
            (long long)state->filesize, reason);
    }
    codisRdbExportFinish(c);
}

static int codisRdbExportWriteOrDefer(client *c, const char *buf, size_t len,
                                      ssize_t *nwritten)
{
    *nwritten = connWrite(c->conn, buf, len);
    if (*nwritten <= 0) {
        if (*nwritten == -1 && connGetState(c->conn) != CONN_STATE_CONNECTED) {
            codisRdbExportAbort(c, connGetLastError(c->conn));
            return C_ERR;
        }
        return C_ERR;
    }
    codisRdbExportAccountWritten(c, *nwritten);
    return C_OK;
}

static int codisRdbExportWriteBodyOrDefer(client *c, const char *buf, size_t len,
                                          size_t allowance, ssize_t *nwritten)
{
    if (len > allowance) len = allowance;
    if (codisRdbExportWriteOrDefer(c, buf, len, nwritten) == C_ERR)
        return C_ERR;
    codisRdbExportConsumeBodyBytes((size_t)*nwritten);
    return C_OK;
}

static int codisRdbExportStartState(client *c, codisRdbExportState *state) {
    c->codis_rdb_export_state = state;
    state->resume_time_event_id = AE_DELETED_EVENT_ID;

    /* Codis: the request (whose shape was matched at the head of the query
     * buffer before any of it was parsed) is discarded here. Valkey may have
     * read it into the per-thread shared query buffer: clear that one in
     * place and hand it back for reuse, like resetSharedQueryBuf() does; a
     * client-owned buffer is just cleared. */
    if (c->querybuf == thread_shared_qb) {
        sdsclear(thread_shared_qb);
        c->querybuf = NULL;
    } else if (c->querybuf) {
        sdsclear(c->querybuf);
    }
    c->qb_pos = 0;
    c->qb_applied = 0;

    /* Codis: no Redis 8 CLIENT_IO_READ_ENABLED io_flag exists on Valkey.
     * Dropping the read handler stops the socket reads, and the active export
     * state keeps the client out of IO-thread dispatch through
     * clientMustStayOnMainThread() (src/io_threads.c). */
    if (c->conn) connSetReadHandler(c->conn, NULL);
    if (!c->conn || connSetWriteHandler(c->conn, codisRdbExportWriteHandler) == C_ERR) {
        codisRdbExportCleanupClient(c);
        freeClientAsync(c);
        return C_ERR;
    }
    return C_OK;
}

static int codisRdbExportStartErrorResponse(client *c, int code, const char *text) {
    codisRdbExportState *state = zcalloc(sizeof(*state));
    sds body = sdscatprintf(sdsempty(), "%s\n", text);

    state->fd = -1;
    state->header = sdscatprintf(sdsempty(),
        "HTTP/1.1 %d %s\r\n"
        "Content-Type: text/plain\r\n"
        "Content-Length: %zu\r\n"
        "Connection: close\r\n"
        "\r\n"
        "%s",
        code, text, sdslen(body), body);
    sdsfree(body);

    return codisRdbExportStartState(c, state);
}

static int codisRdbExportStartFileResponse(client *c, codisRdbExportFile *file) {
    codisRdbExportState *state = zcalloc(sizeof(*state));

    state->fd = file->fd;
    state->filename = file->filename;
    state->filesize = file->filesize;
    state->mtime = file->mtime;
    state->header = sdscatprintf(sdsempty(),
        "HTTP/1.1 200 OK\r\n"
        "Content-Type: application/octet-stream\r\n"
        "Content-Length: %lld\r\n"
        "Content-Disposition: attachment; filename=\"",
        (long long)file->filesize);
    state->header = codisRdbExportAppendHeaderFilename(state->header, file->filename);
    state->header = sdscatprintf(state->header,
        "\"\r\n"
        "X-Codis-RDB-Mtime: %lld\r\n"
        "Connection: close\r\n"
        "\r\n",
        (long long)file->mtime);

    serverLog(LL_NOTICE,
        "Codis RDB export started for %s (%lld bytes) to %s",
        file->filename, (long long)file->filesize, getClientPeerId(c));

    file->fd = -1;
    file->filename = NULL;
    return codisRdbExportStartState(c, state);
}

/* Codis: shape of the query buffer head while the connection is UNDETERMINED. */
#define CODIS_RDB_EXPORT_SHAPE_NOT_HTTP 0
#define CODIS_RDB_EXPORT_SHAPE_INCOMPLETE 1
#define CODIS_RDB_EXPORT_SHAPE_READY 2

/* Codis: only a plain user connection can issue the export request. Fake
 * clients have no socket, replication / slot-import links carry a RESP command
 * stream, and the async-migration target socket has its own ACK reader. */
static int codisRdbExportProbeEligible(client *c) {
    if (c->conn == NULL || c->flag.fake) return 0;
    if (isReplicatedClient(c)) return 0;
    if (c->slotsmgrt_flags != 0) return 0;
    return 1;
}

static int codisRdbExportClassifyShape(client *c) {
    if (c->querybuf == NULL || c->qb_pos != 0)
        return CODIS_RDB_EXPORT_SHAPE_NOT_HTTP;

    const char *p = c->querybuf;
    size_t len = sdslen(c->querybuf);
    if (len == 0) return CODIS_RDB_EXPORT_SHAPE_NOT_HTTP;

    const char *line_end = codisRdbExportFindCRLF(p, len);
    if (!line_end) {
        if (codisRdbExportGetRequestLineMatches(p, len))
            return CODIS_RDB_EXPORT_SHAPE_INCOMPLETE;
        return CODIS_RDB_EXPORT_SHAPE_NOT_HTTP;
    }

    int is_export_get = 0;
    if (codisRdbExportParseRequestLine(p, line_end - p, &is_export_get) == C_ERR ||
        !is_export_get)
    {
        return CODIS_RDB_EXPORT_SHAPE_NOT_HTTP;
    }

    if (!codisRdbExportFindHeaderEnd(p, len)) return CODIS_RDB_EXPORT_SHAPE_INCOMPLETE;
    return CODIS_RDB_EXPORT_SHAPE_READY;
}

/* Codis: the first decision is final — the connection is a RESP client and is
 * never inspected again. Shares the recording path with the RESP parser so an
 * IO worker never writes the client's state. */
static int codisRdbExportRejectRequest(client *c) {
    codisRdbExportNoteRespInput(c);
    return CODIS_RDB_EXPORT_NOT_HTTP;
}

/* Codis: handling of a fully received request. Runs on the main thread only:
 * it reads mutable server config, opens the file and takes the connection
 * over for streaming. */
static int codisRdbExportHandleRequest(client *c) {
    const char *p = c->querybuf;
    size_t len = sdslen(c->querybuf);
    const char *line_end = codisRdbExportFindCRLF(p, len);
    const char *header_end = codisRdbExportFindHeaderEnd(p, len);

    c->codis_rdb_export_probe = CODIS_RDB_EXPORT_EXPORT;

    if ((size_t)(header_end - p) > CODIS_RDB_EXPORT_MAX_HEADER) {
        codisRdbExportStartErrorResponse(c, 400, "Bad Request");
        return CODIS_RDB_EXPORT_HANDLED;
    }

    if (!server.codis_rdb_export_enabled) {
        codisRdbExportStartErrorResponse(c, 404, "Not Found");
        return CODIS_RDB_EXPORT_HANDLED;
    }

    const char *auth_value = NULL;
    size_t auth_len = 0;
    const char *headers = line_end + 2;
    size_t headers_len = header_end - headers - 2;
    if (!codisRdbExportFindHeader(headers, headers_len, CODIS_RDB_EXPORT_AUTH_HEADER,
                                  &auth_value, &auth_len) ||
        !codisRdbExportAuthMatches(auth_value, auth_len))
    {
        codisRdbExportStartErrorResponse(c, 403, "Forbidden");
        return CODIS_RDB_EXPORT_HANDLED;
    }

    codisRdbExportFile file;
    const char *reason = NULL;
    if (codisRdbExportOpenDbfilename(&file, &reason) == C_ERR) {
        serverLog(LL_WARNING,
            "Codis RDB export candidate not available for %s to %s: %s",
            server.rdb_filename ? server.rdb_filename : "?", getClientPeerId(c), reason);
        codisRdbExportStartErrorResponse(c, 404, "Not Found");
        return CODIS_RDB_EXPORT_HANDLED;
    }

    codisRdbExportStartFileResponse(c, &file);
    return CODIS_RDB_EXPORT_HANDLED;
}

/* Codis: the one recognition predicate, shared by the main-thread read path
 * (readQueryFromClient) and the IO-thread read path
 * (ioThreadReadQueryFromClient -> processClientIOReadsDone). */
int codisRdbExportTryHandle(client *c) {
    /* Decided once, on the connection's first request. */
    if (c->codis_rdb_export_probe != CODIS_RDB_EXPORT_UNDETERMINED ||
        c->codis_rdb_export_state != NULL)
        return CODIS_RDB_EXPORT_NOT_HTTP;

    if (!codisRdbExportProbeEligible(c)) return codisRdbExportRejectRequest(c);

    int shape = codisRdbExportClassifyShape(c);
    if (shape == CODIS_RDB_EXPORT_SHAPE_NOT_HTTP)
        return codisRdbExportRejectRequest(c);

    if (!inMainThread()) {
        /* Codis: an IO worker only records the read result in the per-read
         * flags; the main thread consumes it and runs the handling (D9). */
        codisRdbExportHandOffToMainThread(c);
        return CODIS_RDB_EXPORT_HANDLED;
    }

    if (shape == CODIS_RDB_EXPORT_SHAPE_INCOMPLETE) {
        if (sdslen(c->querybuf) > CODIS_RDB_EXPORT_MAX_HEADER) {
            c->codis_rdb_export_probe = CODIS_RDB_EXPORT_EXPORT;
            codisRdbExportStartErrorResponse(c, 400, "Bad Request");
            return CODIS_RDB_EXPORT_HANDLED;
        }
        return CODIS_RDB_EXPORT_WAIT_MORE;
    }

    return codisRdbExportHandleRequest(c);
}

/* Codis: called by parseInputBuffer() (networking.c) when the RESP parser
 * consumed input. The connection then speaks RESP: the decision is final even
 * if the query buffer is trimmed back to qb_pos 0 afterwards with only the
 * rest of a partially parsed command left (e.g. a chunked bulk value that
 * happens to look like an HTTP request).
 *
 * On the main thread the client's state is written directly. On an IO worker
 * the decision is only recorded in the per-read flags and applied by the main
 * thread (codisRdbExportApplyPendingDecision() before the predicate runs), so
 * a worker never writes client state and the main thread never re-inspects a
 * buffer that a worker already parsed. */
void codisRdbExportNoteRespInput(client *c) {
    if (inMainThread()) {
        if (c->codis_rdb_export_probe == CODIS_RDB_EXPORT_UNDETERMINED)
            c->codis_rdb_export_probe = CODIS_RDB_EXPORT_NOT_EXPORT;
        return;
    }
    c->read_flags |= READ_FLAGS_CODIS_RDB_NOT_EXPORT;
}

/* Codis: main thread only: apply the decision recorded by an IO worker. Runs
 * before codisRdbExportTryHandle() consumes the candidate flag, i.e. before
 * any parse path can clear read_flags. */
void codisRdbExportApplyPendingDecision(client *c) {
    if (!(c->read_flags & READ_FLAGS_CODIS_RDB_NOT_EXPORT)) return;
    c->read_flags &= ~READ_FLAGS_CODIS_RDB_NOT_EXPORT;
    if (c->codis_rdb_export_probe == CODIS_RDB_EXPORT_UNDETERMINED)
        c->codis_rdb_export_probe = CODIS_RDB_EXPORT_NOT_EXPORT;
}

void codisRdbExportCleanupClient(client *c) {
    codisRdbExportState *state = c->codis_rdb_export_state;
    if (!state) return;

    codisRdbExportClearResumeTimer(state);
    if (state->fd != -1) close(state->fd);
    sdsfree(state->filename);
    sdsfree(state->header);
    zfree(state);
    c->codis_rdb_export_state = NULL;
}

static void codisRdbExportResumeClient(client *c, codisRdbExportState *state,
                                       int delete_timer)
{
    if (delete_timer)
        codisRdbExportClearResumeTimer(state);
    else
        state->resume_time_event_id = AE_DELETED_EVENT_ID;
    state->throttle_paused = 0;

    if (!c->conn || connSetWriteHandler(c->conn, codisRdbExportWriteHandler) == C_ERR)
        codisRdbExportAbort(c, "rate-limit resume failed");
}

/* Codis: Valkey's aeTimeProc returns long long (Redis 8 used int). */
static long long codisRdbExportResumeTimeProc(struct aeEventLoop *eventLoop,
                                              long long id, void *clientData)
{
    UNUSED(eventLoop);
    UNUSED(id);

    client *c = clientData;
    codisRdbExportState *state = c->codis_rdb_export_state;
    if (!state) return AE_NOMORE;

    codisRdbExportResumeClient(c, state, 0);
    return AE_NOMORE;
}

static void codisRdbExportWriteHandler(connection *conn) {
    client *c = connGetPrivateData(conn);
    codisRdbExportState *state = c->codis_rdb_export_state;
    ssize_t nwritten;
    ssize_t nread;
    size_t written_in_event = 0;

    if (!state) {
        freeClientAsync(c);
        return;
    }

    while (state->header_sent < sdslen(state->header)) {
        size_t left = sdslen(state->header) - state->header_sent;
        if (codisRdbExportWriteOrDefer(c, state->header + state->header_sent,
                                       left, &nwritten) == C_ERR)
            return;
        state->header_sent += nwritten;
        written_in_event += nwritten;
        if (written_in_event >= NET_MAX_WRITES_PER_EVENT) return;
    }

    if (state->fd == -1) {
        codisRdbExportFinish(c);
        return;
    }

    while (1) {
        if (state->buf_sent == state->buf_len) {
            do {
                nread = read(state->fd, state->buf, sizeof(state->buf));
            } while (nread == -1 && errno == EINTR);

            if (nread == -1) {
                codisRdbExportAbort(c, strerror(errno));
                return;
            }
            if (nread == 0) {
                if (state->sent_file_bytes != state->filesize) {
                    codisRdbExportAbort(c, "short read");
                    return;
                }
                codisRdbExportFinish(c);
                return;
            }
            state->buf_len = nread;
            state->buf_sent = 0;
        }

        size_t left = state->buf_len - state->buf_sent;
        size_t allowance = codisRdbExportBodyAllowance(written_in_event);
        if (allowance == 0) {
            codisRdbExportPauseUntilBudget(c, state);
            return;
        }
        if (codisRdbExportWriteBodyOrDefer(c, state->buf + state->buf_sent,
                                           left, allowance, &nwritten) == C_ERR)
            return;
        state->buf_sent += nwritten;
        state->sent_file_bytes += nwritten;
        written_in_event += nwritten;
        if (written_in_event >= NET_MAX_WRITES_PER_EVENT) return;
    }
}
