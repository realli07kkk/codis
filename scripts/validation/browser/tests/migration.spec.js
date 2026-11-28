'use strict';

// End-to-end data-migration console check.
//
// A throwaway codis-server (standalone, started from cluster.json bin_dir) is
// seeded with a handful of keys, a `scan` job migrates them into the Codis
// side through the dashboard API, and the FE page has to show that job name
// together with its terminal state. Only a one-shot cluster may run this:
// the job writes real keys into the Codis product.
//
// Selectors used (from cmd/fe/assets/data-migration.js):
//   .migration-page                     page container (route #/<product>/migration)
//   codis-data-table tbody tr           job list rows (helpers.dataRow)
// The state cell is a plain <status-tag status="...">, so its text is the raw
// job state ("succeeded" / "failed" / "stopped").

const fs = require('fs');
const net = require('net');
const os = require('os');
const path = require('path');
const { spawn } = require('child_process');
const { test, expect } = require('@playwright/test');
const {
  SERVER_ONLY_SKIP,
  api,
  dataRow,
  loadContext,
  openFE,
  pollJob,
  redisCli,
  sleep,
  splitAddr,
} = require('./helpers');

test.describe.configure({ mode: 'serial' });

// One scan job over five keys plus a FE round-trip stays well below a minute;
// leave room for a slow dashboard on a busy laptop.
test.setTimeout(180 * 1000);

const TERMINAL_MIGRATION_STATES = ['succeeded', 'failed', 'stopped'];
const KEY_COUNT = 5;

let ctx;
let server = null;
let keyPrefix = '';
const createdJobIds = new Set();

function freePort() {
  return new Promise((resolve, reject) => {
    const listener = net.createServer();
    listener.unref();
    listener.on('error', reject);
    listener.listen(0, '127.0.0.1', () => {
      const { port } = listener.address();
      listener.close(() => resolve(port));
    });
  });
}

function serverBinary() {
  const binDir = (ctx.cluster && ctx.cluster.bin_dir) || path.join(ctx.repo, 'bin');
  return path.join(binDir, 'codis-server');
}

async function waitTcp(addr, timeoutMs) {
  const { host, port } = splitAddr(addr);
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const open = await new Promise((resolve) => {
      const socket = net.connect({ host, port }, () => {
        socket.destroy();
        resolve(true);
      });
      socket.on('error', () => {
        socket.destroy();
        resolve(false);
      });
    });
    if (open) {
      return;
    }
    await sleep(200);
  }
  throw new Error(`${addr} did not accept TCP connections within ${timeoutMs}ms`);
}

function migrationPath(kind, id) {
  return `/api/topom/data-migration/${kind}/${ctx.xauth}/${encodeURIComponent(id)}`;
}

function skipUnlessMigrationAvailable() {
  test.skip(
    ctx.cluster && ctx.cluster.features && ctx.cluster.features.data_migration === false,
    'data migration is disabled in cluster.json features.data_migration (bin/codis-shake missing)'
  );
  const binary = serverBinary();
  test.skip(
    !fs.existsSync(binary),
    `codis-server binary not found: ${binary} (run make build-all)`
  );
}

async function startSourceServer(workDir) {
  const port = await freePort();
  const conf = path.join(workDir, `source-${port}.conf`);
  const log = path.join(workDir, 'source.log');
  fs.writeFileSync(conf, [
    `port ${port}`,
    'bind 127.0.0.1',
    'protected-mode no',
    // The migration worker talks plain RESP to the source; codis-server keeps
    // accepting that only with codis-enabled yes.
    'codis-enabled yes',
    'daemonize no',
    'save ""',
    'appendonly no',
    `dir ${workDir}`,
    `dbfilename dump-${port}.rdb`,
    '',
  ].join('\n'));

  const logFd = fs.openSync(log, 'a');
  const proc = spawn(serverBinary(), [conf], {
    cwd: workDir,
    stdio: ['ignore', logFd, logFd],
  });
  fs.closeSync(logFd);
  const addr = `127.0.0.1:${port}`;

  try {
    await waitTcp(addr, 30 * 1000);
  } catch (err) {
    throw new Error(`throwaway codis-server failed to start: ${err.message} | ${logTail(log)}`);
  }
  const deadline = Date.now() + 30 * 1000;
  let last = null;
  while (Date.now() < deadline) {
    try {
      if (redisCli(ctx, addr, 'PING') === 'PONG') {
        return { proc, addr, conf, log, workDir };
      }
      last = 'unexpected PING reply';
    } catch (err) {
      last = err.message.split('\n')[0];
    }
    await sleep(300);
  }
  throw new Error(`throwaway codis-server on ${addr} did not answer PING: ${last} | ${logTail(log)}`);
}

function logTail(log) {
  try {
    return fs.readFileSync(log, 'utf8').split('\n').slice(-6).join(' | ');
  } catch (ignore) {
    return '<no log>';
  }
}

async function stopSourceServer(target) {
  if (!target) {
    return;
  }
  const { proc } = target;
  if (proc && proc.exitCode === null && proc.signalCode === null) {
    try {
      proc.kill('SIGTERM');
    } catch (err) {
      // The process may already be gone; the temp dir is still removed below.
    }
    const deadline = Date.now() + 10 * 1000;
    while ((proc.exitCode === null && proc.signalCode === null) && Date.now() < deadline) {
      await sleep(100);
    }
    if (proc.exitCode === null && proc.signalCode === null) {
      try {
        proc.kill('SIGKILL');
      } catch (err) {
        // ignore
      }
    }
  }
  try {
    fs.rmSync(target.workDir, { recursive: true, force: true });
  } catch (err) {
    console.warn(`failed to remove ${target.workDir}: ${err.message}`);
  }
}

function codisSideAddr() {
  const proxies = (ctx.cluster && ctx.cluster.proxies) || [];
  return proxies.length ? proxies[0].addr : null;
}

function deleteKeysOnCodisSide() {
  const addr = codisSideAddr();
  if (!addr || !keyPrefix) {
    return;
  }
  for (let i = 0; i < KEY_COUNT; i += 1) {
    try {
      redisCli(ctx, addr, 'DEL', `${keyPrefix}${i}`);
    } catch (err) {
      console.warn(`failed to delete ${keyPrefix}${i}: ${err.message}`);
    }
  }
}

async function removeJob(request, id) {
  const result = await api(request, 'PUT', migrationPath('remove', id));
  if (result.status !== 200 && result.status !== 800) {
    console.warn(`failed to remove migration job ${id}: ${result.status} ${JSON.stringify(result.data)}`);
    return false;
  }
  createdJobIds.delete(id);
  return true;
}

test.beforeAll(async () => {
  ctx = loadContext();
});

test.afterAll(async ({ request }) => {
  for (const id of Array.from(createdJobIds)) {
    try {
      await removeJob(request, id);
    } catch (err) {
      console.warn(`failed to remove migration job ${id}: ${err.message}`);
    }
  }
  if (!ctx.remote) {
    deleteKeysOnCodisSide();
  }
  await stopSourceServer(server);
  server = null;
});

test('data migration: scan job from a standalone Redis is listed with its terminal state @serverOnly', async ({ page, request }) => {
  test.skip(ctx.remote, SERVER_ONLY_SKIP);
  skipUnlessMigrationAvailable();

  const stamp = Date.now();
  const name = `browser-migration-${stamp}`;
  keyPrefix = `mig-fe:${stamp}:`;
  const workDir = fs.mkdtempSync(path.join(os.tmpdir(), 'codis-migration-spec-'));

  try {
    server = await startSourceServer(workDir);
    for (let i = 0; i < KEY_COUNT; i += 1) {
      redisCli(ctx, server.addr, 'SET', `${keyPrefix}${i}`, `value-${i}`);
    }

    const created = await api(request, 'PUT', '/api/topom/data-migration/create/' + ctx.xauth, {
      name,
      mode: 'scan',
      source: { kind: 'standalone', address: server.addr },
      target: { kind: 'codis', codis_scope: 'current' },
      filter: { allow_key_prefix: [keyPrefix] },
    });
    expect(created.status, JSON.stringify(created.data)).toBe(200);
    expect(created.data && created.data.id, JSON.stringify(created.data)).toBeTruthy();
    const jobId = String(created.data.id);
    createdJobIds.add(jobId);

    const job = await pollJob(
      (method, apiPath) => api(request, method, apiPath),
      migrationPath('get', jobId),
      (data) => data && TERMINAL_MIGRATION_STATES.includes(data.state),
      120 * 1000
    );
    expect(job.state, `scan job ${jobId} ended ${job.state}: ${job.error || ''}`).toBe('succeeded');
    expect(job.name).toBe(name);

    const proxyAddr = codisSideAddr();
    if (proxyAddr) {
      await expect.poll(
        () => redisCli(ctx, proxyAddr, 'EXISTS', `${keyPrefix}0`),
        { timeout: 30 * 1000 }
      ).toBe('1');
    }

    await openFE(page, '/migration');
    const container = page.locator('.migration-page');
    await expect(container).toBeVisible();
    await expect(container).toContainText('数据迁移');

    const row = dataRow(page, name);
    await expect(row).toBeVisible({ timeout: 20 * 1000 });
    await expect(row).toContainText(name);
    await expect(row).toContainText('succeeded');
    await expect(row).toContainText(server.addr);

    expect(await removeJob(request, jobId), 'the job record should be removable').toBe(true);
    await expect.poll(async () => {
      const current = await api(request, 'GET', migrationPath('get', jobId));
      return current.status;
    }, { timeout: 15 * 1000 }).toBe(800);
  } finally {
    deleteKeysOnCodisSide();
    await stopSourceServer(server);
    server = null;
  }
});
