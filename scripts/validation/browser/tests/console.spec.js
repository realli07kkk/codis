'use strict';

// 全部请求由浏览器拦截，不连接真实 Dashboard，也不需要 cluster.json。
const path = require('path');
const { test, expect } = require('@playwright/test');
const assets = process.env.CODIS_FE_ASSETS || path.resolve(__dirname, '../../../../cmd/fe/assets');
const origin = 'http://console.test';
const mock = origin + '/?mock=1#/codis-demo/';
const real = origin + '/#/demo/';
const snapshots = process.env.CODIS_FE_SNAPSHOTS;
const errors = new WeakMap();

test.setTimeout(25000);
test.beforeEach(async ({ page }) => {
  const failures = [];
  errors.set(page, failures);
  page.setDefaultTimeout(6000);
  page.on('pageerror', error => failures.push(error.message));
  page.on('console', message => {
    if (message.type() === 'error' && !message.text().includes('Failed to load resource')) {
      failures.push(message.text());
    }
  });
  await page.route('**/*', async route => {
    const url = new URL(route.request().url());
    if (url.origin !== origin) return route.abort();
    const file = url.pathname.slice(1) || 'index.html';
    if (file === 'list') return route.fulfill({ json: ['demo'] });
    if (file === 'topom') return route.fulfill({ json: { stats: {} } });
    if (file.startsWith('api/')) {
      failures.push('未预期的 API 请求 ' + file);
      return route.fulfill({ status: 500 });
    }
    return route.fulfill({ path: path.join(assets, file) });
  });
});
test.afterEach(async ({ page }) => {
  expect(errors.get(page)).toEqual([]);
});

async function snap(page, name) {
  if (snapshots) await page.screenshot({ path: path.join(snapshots, name + '.png'), animations: 'disabled' });
}

test('窄屏保留集群切换和九个导航入口，跳过导航不改路由', async ({ page }) => {
  await page.goto(mock + 'proxies');
  await expect(page.locator('tbody tr').first()).toBeVisible();
  for (const width of [1366, 820, 390, 320]) {
    await page.setViewportSize({ width, height: 800 });
    await page.waitForTimeout(250);
    await snap(page, 'proxies-' + width);
    const menu = page.locator('.sidebar-navigation button');
    await expect(menu).toHaveCount(9);
    await expect(menu.last()).toBeInViewport({ ratio: 1 });
    for (const button of await menu.all()) await expect(button).toHaveAccessibleName(/.+/);
    await expect(page.locator('#product-select')).toHaveCSS('opacity', '1');
    await expect(page.locator('.environment-badge')).toBeVisible();
    const badge = await page.locator('.environment-badge').boundingBox();
    const picker = await page.locator('#product-select').boundingBox();
    expect(picker.x + picker.width).toBeLessThanOrEqual(badge.x);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
  await page.locator('.skip-link').focus();
  await page.keyboard.press('Enter');
  await expect(page.locator('#workspace')).toBeFocused();
  expect(page.url()).toBe(mock + 'proxies');
  await page.locator('#product-select').selectOption({ label: 'codis-order' });
  await expect(page).toHaveURL(/codis-order\/overview/);
  await expect(page.locator('.overview-page .metric-card').first()).toBeVisible();
  await snap(page, 'overview-320');
});

test('Slots 清除筛选、刷新焦点、间隔上界', async ({ page }) => {
  await page.goto(mock + 'slots');
  const grid = page.locator('button.slot-cell');
  await expect(grid).toHaveCount(1024);
  const group = page.getByLabel('Slot Group 筛选');
  await group.selectOption({ index: 1 });
  await group.selectOption({ label: '全部 Group' });
  await expect(grid).toHaveCount(1024);
  await expect(page.locator('.slot-cell[tabindex="0"]')).toHaveCount(1);
  await grid.first().focus();
  await page.keyboard.press('ArrowRight');
  await expect(grid.nth(1)).toBeFocused();
  await page.locator('.topbar [title="刷新当前集群"]').evaluate(node => node.click());
  await page.waitForTimeout(600);
  await expect(grid.nth(1)).toBeFocused();
  await page.locator('button[ng-click="$ctrl.openInterval()"]').click();
  await page.locator('#slots-action-interval').fill('0');
  await page.getByRole('button', { name: '保存执行间隔' }).click();
  await expect(page.locator('.confirm-dialog__details')).toContainText('0 µs');
  await page.locator('.confirm-cancel').click();
  await page.locator('#slots-action-interval').fill('1000001');
  await page.getByRole('button', { name: '保存执行间隔' }).click();
  await expect(page.locator('.resource-drawer')).toContainText('1,000,000');
  await expect(page.locator('.confirm-accept')).toHaveCount(0);
  await page.locator('#slots-action-interval').fill('1000000');
  await page.getByRole('button', { name: '保存执行间隔' }).click();
  await expect(page.locator('.confirm-accept')).toBeVisible();
});

test('PITR 拦截毫秒和未来时间，转换需显式确认', async ({ page }) => {
  await page.goto(mock + 'recovery');
  await page.getByRole('button', { name: '新建闪回任务' }).first().click();
  await page.locator('#pitr-server-addr').fill('example.test:6379');
  const time = page.locator('#pitr-truncate-ts');
  const submit = page.locator('.resource-drawer__footer .button-primary');
  await time.fill('1716000000000');
  await submit.click();
  await expect(page.locator('.form-error').last()).toContainText('毫秒');
  await page.getByText('检测到毫秒，转换为 Unix 秒').click();
  await expect(time).toHaveValue('1716000000');
  await time.fill('4102444800');
  await submit.click();
  await expect(page.locator('.form-error').last()).toContainText('不能晚于');
  await expect(page.locator('.confirm-accept')).toHaveCount(0);
});

test('四种 HA 观测、严重度、采样覆盖率与确认内容一致', async ({ page }) => {
  const models = [1, 2, 3, 4].map(id => ({ id, servers: [{ server: 'a:' + id }, { server: 'b:' + id }] }));
  const stats = {};
  for (const { id } of models) {
    stats['a:' + id] = { stats: { used_memory: 0 } };
    stats['b:' + id] = { stats: { master_addr: 'a:' + id, master_link_status: 'up' } };
  }
  stats['a:4'] = { error: { Cause: 'connection refused (private info)' } };
  stats['b:4'].stats.master_link_status = 'down';
  const sample = {
    group: { models, stats },
    sentinels: { model: { servers: ['s:1'] }, masters: { 1: 'a:1', 2: 'b:2', 3: 'c:3' }, stats: { 's:1': { stats: {} } } },
    proxy: { models: [{ token: 'one' }, { token: 'two' }], stats: { one: { stats: { online: true, ops: { qps: 0 } } } } }
  };
  await page.route('**/topom?*', route => route.fulfill({ json: { stats: sample } }));
  await page.goto(real + 'groups');
  const rows = page.locator('tbody tr');
  await expect(rows).toHaveCount(4);
  await expect(rows.locator('[data-key="haState"]')).toHaveText(['OK', '冲突', '冲突', '未知']);
  await expect(rows.last().locator('[data-key="status"]')).toHaveText('错误');
  for (const index of [1, 2, 3]) {
    await rows.nth(index).getByTitle('Resync Group').click();
    const text = page.locator('.confirm-dialog__details');
    await expect(text).toContainText(['b:2', 'c:3', '未知'][index - 1]);
    await expect(text).toContainText('a:' + (index + 1));
    await expect(text).toContainText('demo');
    await page.locator('.confirm-cancel').click();
  }
  await page.locator('.sidebar-navigation').getByRole('button', { name: '集群总览' }).click();
  const cards = page.locator('.overview-metrics');
  await expect(cards).toContainText('部分采样 1/2');
  await expect(cards).toContainText('部分采样 3/4');
  await expect(cards).toContainText('共 11 个实例 · 异常 2 · 未知 1');
  await expect(page.locator('body')).not.toContainText('private info');
  await snap(page, 'overview');
});

test('隐藏选择不能执行，整批取消无写入，刷新后折线更新', async ({ page }) => {
  await page.goto(mock + 'proxies');
  const rows = page.locator('tbody tr');
  const spark = rows.first().locator('sparkline path').first();
  await expect(spark).toBeAttached();
  const first = await spark.getAttribute('d');
  await page.locator('.topbar [title="刷新当前集群"]').click();
  await expect(spark).not.toHaveAttribute('d', first);
  await rows.first().locator('input').check();
  await page.locator('.filter-search input').fill('003');
  await expect(page.locator('.batch-bar')).toContainText('筛选隐藏 1 项');
  await expect(page.getByText('批量移除')).toBeDisabled();
  await page.getByText('清除隐藏项').click();
  await expect(page.locator('.batch-bar')).toHaveCount(0);
  await page.locator('.filter-search input').fill('');
  await page.locator('.data-table-select-all').check();
  await page.getByText('批量移除').click();
  await expect(page.locator('.confirm-dialog__details')).toContainText('force=1');
  await page.getByText('取消整批').click();
  await expect(rows).toHaveCount(4);
  await expect(page.locator('.batch-bar')).toContainText('4');
  expect(await page.evaluate(() => Object.keys(localStorage).filter(k => k.startsWith('codis.console.')))).toEqual([]);
});

test('ACL 过期草稿保留并回读，限流部分下发失败只提示一次', async ({ page }) => {
  let acl = { revision: 4, enabled: true, sync_status: 'ready', users: [{ name: 'app', rules: ['+get'], enabled: true }] };
  let qps = { revision: 4, limit: 100, enabled: true, sync_status: 'ready' };
  const puts = [];
  await page.route('**/api/topom/acl/**', async route => {
    if (route.request().method() === 'GET') return route.fulfill({ json: acl });
    puts.push(route.request().postDataJSON().expected_revision);
    acl = { ...acl, revision: 5 };
    return route.fulfill({ status: 409, json: { Cause: 'acl revision conflict' } });
  });
  await page.route('**/api/topom/proxy/qps-limit/**', async route => {
    if (route.request().method() === 'GET') return route.fulfill({ json: qps });
    qps = { ...qps, revision: 5, limit: 23888, sync_status: 'proxy_sync_failed:proxy1' };
    return route.fulfill({ status: 500, json: { Cause: 'partial failure' } });
  });
  await page.goto(real + 'security');
  await page.locator('#security-panel-acl .table-link').click();
  await page.locator('#acl-user-rules').fill('+get +set');
  await page.getByText('保存用户').click();
  await expect(page.locator('.drawer-error')).toContainText('版本冲突');
  await expect(page.locator('#acl-user-rules')).toHaveValue('+get +set');
  await expect(page.locator('.resource-drawer__footer .button-primary')).toBeDisabled();
  expect(puts).toEqual([4]);
  await page.keyboard.press('Escape');
  await page.locator('#security-tab-qps').click();
  await expect(page.locator('.page-header-row status-tag')).toHaveCount(0);
  await page.getByText('编辑限流').click();
  await page.locator('#qps-limit-input').fill('23888');
  await page.getByText('保存并同步').click();
  await expect(page.locator('.drawer-error')).toContainText('#5 · 23888 QPS · 部分同步失败');
  await expect(page.locator('.resource-drawer [role=alert]')).toHaveCount(1);
  await expect(page.locator('.drawer-error')).toBeFocused();
  await expect(page.locator('#qps-limit-input')).toHaveValue('23888');
  await snap(page, 'qps-failure');
  expect(await page.locator('script[src="mock-api.js"]').count()).toBe(0);
});

test('RDB 丢失记录停止轮询，未知文件长度不显示虚假百分比', async ({ page }) => {
  let gets = 0;
  await page.addInitScript(() => localStorage.setItem('codis.console.rdb-analysis.demo.job-id', '"saved"'));
  await page.route('**/api/topom/rdb-analysis/**', route => {
    gets++;
    if (gets === 1) return route.fulfill({ status: 500, json: { Cause: 'rdb analysis job saved not found' } });
    return route.fulfill({ json: { id: 'saved', status: 'running', bytes_read: 6400, objects_read: 42 } });
  });
  await page.goto(real + 'analysis');
  await expect(page.getByText('忘记本地记录')).toBeVisible();
  await expect(page.locator('body')).not.toContainText('queued');
  await page.waitForTimeout(2000);
  expect(gets).toBe(1);
  await page.getByText('重试', { exact: true }).click();
  await expect(page.locator('.metrics-grid')).toContainText('长度未知');
  await expect(page.locator('.metrics-grid')).toContainText('42 个对象');
  await expect(page.locator('[role=progressbar]')).not.toHaveAttribute('aria-valuenow');
});

test('迁移终态与过期采样，10 MiB 日志直接定位末尾、回看并停止轮询', async ({ page }) => {
  const job = { id: 'stop', name: 'old-job', state: 'stopped', exit_code: 1, mode: 'sync',
    stats: { stale: true, consistent: true, write_ops: 789.1, extra_keys: 4 } };
  const offsets = [];
  const size = 10 * 1024 * 1024;
  await page.route('**/api/topom/data-migration/jobs/**', route => route.fulfill({ json: [job] }));
  await page.route('**/api/topom/data-migration/get/**', route => route.fulfill({ json: job }));
  await page.route('**/api/topom/data-migration/log/**', route => {
    const offset = Number(new URL(route.request().url()).searchParams.get('offset'));
    const next = Math.min(size, offset + 65536);
    offsets.push(offset);
    return route.fulfill({ json: { file: 'shake.log', offset, size, next_offset: next,
      truncated: next < size, text: next === size ? 'last-line' : 'older' } });
  });
  await page.goto(real + 'migration');
  const row = page.locator('tbody tr');
  await expect(row).toContainText('采样过期');
  await expect(row).toContainText('异常停止');
  await expect(row).not.toContainText('789.1');
  await expect(page.locator('.metric-card').filter({ hasText: '已完成' }).locator('strong')).toHaveText('0');
  await row.locator('.table-link').click();
  await expect(page.locator('.resource-drawer')).toContainText('last-line');
  await page.waitForTimeout(2250);
  expect(offsets).toEqual([0, size - 65536]);
  await page.getByText('上一段').click();
  await expect(page.locator('.resource-drawer')).toContainText('older');
  await page.getByText('返回最新日志').click();
  await expect(page.locator('.resource-drawer')).toContainText('last-line');
});

test('迁移确认列出目标与过滤范围，切换手动分片不暴露认证信息', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 720 });
  await page.goto(mock + 'migration');
  await expect(page.locator('.migration-page tbody tr').first()).toBeVisible();
  await expect(page.locator('.migration-page tbody tr').nth(2)).toBeInViewport({ ratio: 1 });
  await expect(page.locator('.migration-page .table-actions').first()).toBeInViewport({ ratio: 1 });
  await snap(page, 'migration-1280');
  await page.setViewportSize({ width: 390, height: 844 });
  await page.waitForTimeout(250);
  await snap(page, 'migration-390');
  await expect(page.locator('td[data-key="targetDisplay"]').first()).toBeInViewport();
  await expect(page.locator('td[data-key="state"]').first()).toBeInViewport();
  await page.locator('page-header button').first().click();
  await page.locator('#migration-name').fill('example');
  await page.locator('#migration-source-address').fill('source.test:6379');
  await page.locator('#migration-source-password').fill('example-private-value');
  const clear = page.locator('#migration-empty-db');
  await clear.evaluate(node => { node.closest('details').open = true; });
  await clear.check();
  const db = page.locator('#migration-allow-db');
  await db.evaluate(node => { node.closest('details').open = true; });
  await db.fill('1');
  const submit = page.locator('.resource-drawer__footer .button-primary');
  await submit.click();
  const dialog = page.locator('.confirm-dialog');
  await expect(dialog).toContainText('codis-demo');
  await expect(dialog).toContainText('10.20.1.20:6379');
  await expect(dialog).toContainText('allow_db · 1');
  await expect(dialog).toContainText('所有 DB');
  await expect(dialog).not.toContainText('example-private-value');
  await snap(page, 'migration-confirm');
  await page.locator('.confirm-cancel').click();
  await page.locator('#migration-target-scope-manual').check();
  await page.locator('#migration-target-shards').fill('other.test:6380 0-1023');
  await submit.click();
  await expect(dialog).toContainText('other.test:6380 · Slots 0-1023');
  await expect(dialog).not.toContainText('10.20.1.20:6379');
});

test('Rebalance 发送有序计划摘要，计划变更后强制重新预览', async ({ page }) => {
  const { createHash } = require('crypto');
  const digest = createHash('sha256').update('2=1\n12=2\n').digest('hex');
  const calls = [];
  await page.route('**/topom?*', route => route.fulfill({ json: {
    stats: {
      group: { models: [1, 2].map(id => ({ id, servers: [{ server: 'a:' + id }] })) },
      slots: Array.from({ length: 1024 }, (_, id) => ({ id, group_id: 1, action: {} }))
    }
  } }));
  await page.route('**/api/topom/slots/rebalance/**', route => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith('/0')) return route.fulfill({ json: { 12: 2, 2: 1 } });
    calls.push(url.searchParams.get('expected_plan'));
    return route.fulfill({ status: 409, json: { Cause: 'rebalance plan changed: preview again' } });
  });
  await page.goto(real + 'slots');
  await expect(page.locator('button.slot-cell')).toHaveCount(1024);
  await snap(page, 'slots');
  await page.getByRole('button', { name: '自动 Rebalance' }).click();
  const submit = page.locator('.resource-drawer__footer .button-primary');
  await submit.click();
  await page.locator('.confirm-accept').click();
  await expect(page.locator('.drawer-error')).toContainText('重新生成预览');
  await expect(submit).toBeDisabled();
  expect(calls).toEqual([digest]);
});

test('发现列表从空恢复，转发 403 后区分产品移除和拒绝访问', async ({ page }) => {
  let products = [];
  await page.route('**/list', route => route.fulfill({ json: products }));
  await page.route('**/topom?*', route => route.fulfill({ status: 403 }));
  await page.goto(real + 'overview');
  await expect(page.getByText('还没有可管理的集群')).toBeVisible();
  products = ['demo'];
  await page.getByText('刷新集群列表').click();
  await expect(page.locator('.sidebar-health')).toContainText('无访问权限');
  products = ['new'];
  await page.locator('.topbar [title="刷新当前集群"]').click();
  await expect(page.getByText('集群不存在或已移除')).toBeVisible();
  await expect(page.locator('.sidebar-health')).not.toContainText('运行平稳');
  expect(page.url()).toBe(real + 'overview');
});

test('隐藏标签暂停定时采样，恢复后只补一次，离开页面取消定时器', async ({ page }) => {
  let count = 0;
  await page.route('**/api/topom/stats/**', route => {
    count++;
    return route.fulfill({ json: {} });
  });
  await page.clock.install();
  await page.goto(real + 'overview');
  await expect(page.locator('.overview-calm')).toContainText('暂无可监控实例');
  await page.evaluate(() => {
    Object.defineProperty(document, 'hidden', { value: true, configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));
  });
  await page.clock.fastForward(6000);
  expect(count).toBe(0);
  await page.evaluate(() => {
    delete document.hidden;
    document.dispatchEvent(new Event('visibilitychange'));
  });
  await expect.poll(() => count).toBe(1);
  await page.locator('.sidebar-navigation').getByRole('button', { name: 'Group 与 Server' }).click();
  await expect(page.locator('groups-page')).toBeVisible();
  await page.clock.fastForward(10000);
  expect(count).toBe(1);
});

test('ACL 下发失败可以重推当前版本，QPS 回读失败时不沿用绿色状态', async ({ page }) => {
  let acl = { revision: 2, enabled: false, sync_status: 'ready', users: [] };
  let qpsReadable = true;
  const writes = [];
  await page.route('**/api/topom/acl/**', route => {
    if (route.request().method() === 'GET') return route.fulfill({ json: acl });
    if (route.request().url().includes('/acl/sync/')) {
      writes.push('sync');
      acl.sync_status = 'ready';
      return route.fulfill({ json: acl });
    }
    writes.push(route.request().postDataJSON().expected_revision);
    acl = { ...acl, revision: 3, enabled: true, sync_status: 'proxy_sync_failed:p1' };
    return route.fulfill({ status: 500, json: { Cause: 'dashboard reported failure' } });
  });
  await page.route('**/api/topom/proxy/qps-limit/**', route => {
    if (route.request().method() === 'PUT') qpsReadable = false;
    return qpsReadable ? route.fulfill({ json: { revision: 1, sync_status: 'ready', limit: 1 } }) :
      route.fulfill({ status: 502 });
  });
  await page.goto(real + 'security');
  await page.getByRole('button', { name: '启用访问控制' }).click();
  await page.locator('.confirm-accept').click();
  await expect(page.locator('.acl-content')).toContainText('已保存的版本 #3');
  await page.getByRole('button', { name: '重新同步当前版本' }).click();
  await page.locator('.confirm-accept').click();
  await expect(page.locator('.page-header-row')).toContainText('已同步');
  expect(writes).toEqual([2, 'sync']);
  await page.locator('#security-tab-qps').click();
  await page.getByText('编辑限流').click();
  await page.locator('#qps-limit-input').fill('10');
  await page.getByText('保存并同步').click();
  await expect(page.locator('.drawer-error')).toContainText('回读失败');
  await expect(page.locator('.resource-drawer__footer .button-primary')).toBeDisabled();
  await expect(page.locator('.qps-limit-panel .metric-card').filter({ hasText: '同步状态' })).toContainText('同步状态未知');
  await expect(page.locator('.qps-limit-panel')).not.toContainText('已同步');
});

test('资源列表缓存过期重新取数，强制移除前节点恢复则中止', async ({ page }) => {
  let reads = 0;
  const token = 'sample';
  await page.clock.install();
  await page.route('**/topom?*', route => {
    reads++;
    const wrapper = reads === 2 ? { error: { Cause: 'connection refused · confidential' }, unixtime: 1716000000 } :
      { stats: { online: true, ops: { qps: reads } } };
    return route.fulfill({ json: { stats: { proxy: { models: [{ token }], stats: { sample: wrapper } } } } });
  });
  await page.goto(real + 'proxies');
  await expect(page.locator('td[data-key="status"]')).toHaveText('健康');
  await page.locator('.sidebar-navigation').getByRole('button', { name: 'Group 与 Server' }).click();
  await expect(page.locator('groups-page')).toBeVisible();
  await page.clock.fastForward(5500);
  await page.locator('.sidebar-navigation').getByRole('button', { name: 'Proxy 实例' }).click();
  await expect(page.locator('td[data-key="status"]')).toHaveText('错误');
  await page.locator('.table-link').click();
  await expect(page.locator('.resource-detail-page')).toContainText('连接被拒绝');
  await expect(page.locator('.resource-detail-page')).toContainText('2024-05');
  await expect(page.locator('.resource-detail-page')).not.toContainText('confidential');
  await page.getByRole('button', { name: /强制移除/ }).first().click();
  await page.locator('.confirm-accept').click();
  await expect(page.locator('.resource-detail-page')).toContainText('本次未执行');
  expect(reads).toBe(3);
});

test('真实模式与 Mock 隔离相同产品的任务记录，兼容原有产品链接', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('codis.console.rdb-analysis.codis-demo.job-id', '"real-job"'));
  await page.goto(mock + 'analysis');
  await expect(page.getByText('还没有 RDB 分析任务')).toBeVisible();
  await page.route('**/list', route => route.fulfill({ json: ['codis-demo'] }));
  await page.route('**/api/topom/rdb-analysis/**/real-job?*', route => route.fulfill({ json: { id: 'real-job', status: 'done' } }));
  await page.goto(origin + '/#codis-demo');
  await expect(page.locator('.overview-page')).toBeVisible();
  await page.getByRole('button', { name: 'RDB 数据分析' }).click();
  await expect(page.locator('[aria-label="当前分析任务"]')).toContainText('real-job');
});

test('1280px 常用列与操作同屏，额外列可展开收起', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 720 });
  for (const route of ['proxies', 'groups', 'sentinels', 'recovery']) {
    await page.goto(mock + route);
    const table = page.locator('codis-data-table').first();
    await expect(table.locator('tbody tr').first()).toBeVisible();
    await snap(page, route + '-1280');
    const scroll = table.locator('.data-table-scroll');
    expect(await scroll.evaluate(node => node.scrollWidth - node.clientWidth), route).toBeLessThanOrEqual(1);
    const width = await table.locator('thead th').count();
    await table.getByText('更多列').click();
    expect(await table.locator('thead th').count()).toBeGreaterThan(width);
    await table.getByText('精简列').click();
    await expect(table.locator('thead th')).toHaveCount(width);
  }
});

test('RDB 上传期间显示传输阶段，响应后切换到实际任务', async ({ page }) => {
  let release;
  const wait = new Promise(resolve => { release = resolve; });
  await page.route('**/api/topom/rdb-analysis/upload/**', async route => {
    await wait;
    await route.fulfill({ json: { id: 'uploaded' } });
  });
  await page.route('**/api/topom/rdb-analysis/*/uploaded?*', route => route.fulfill({
    json: { id: 'uploaded', status: 'done', file_size: 4096, bytes_read: 4096, objects_read: 1 }
  }));
  await page.goto(real + 'analysis');
  await page.getByRole('button', { name: '新建分析' }).first().click();
  await page.locator('#rdb-upload-file').setInputFiles({
    name: 'demo.rdb', mimeType: 'application/octet-stream', buffer: Buffer.alloc(4096)
  });
  await page.locator('.resource-drawer__footer .button-primary').click();
  try {
    await expect(page.getByLabel('文件上传进度')).toBeVisible();
    await expect(page.locator('#rdb-source-panel-upload [role=status]')).toContainText('上传');
  } finally {
    release();
  }
  await expect(page.locator('[aria-label="当前分析任务"]')).toContainText('uploaded');
  await expect(page.locator('[role=progressbar]')).toHaveAttribute('aria-valuenow', '100');
});

test('连续 300 轮刷新后采样窗口、曲线和表格仍正常，零值有效', async ({ page }) => {
  await page.goto(mock + 'proxies');
  await expect(page.locator('.table-link').first()).toBeVisible();
  const result = await page.evaluate(async () => {
    const injector = angular.element(document.body).injector();
    const store = injector.get('ClusterStore');
    const api = injector.get('Api');
    const queue = injector.get('$q');
    const product = 'codis-demo';
    let step = 0;
    api.stats = () => {
      const stats = {};
      const models = Array.from({ length: 12 }, (_, id) => {
        const token = 'node-' + id;
        stats[token] = { stats: { online: true, ops: { qps: id + step }, sessions: { alive: 0 } } };
        return { token };
      });
      return queue.resolve({ proxy: { models, stats } });
    };
    let previous;
    for (; step < 300; step++) {
      previous = store.history(product, 'proxy:node-0', 'qps');
      await store.refresh(product);
    }
    const samples = store.history(product, 'proxy:node-0', 'qps');
    return { size: samples.length, same: samples === previous, first: samples[0][1],
      last: samples[samples.length - 1][1], sessions: store.state(product).totals.sessions };
  });
  expect(result).toEqual({ size: 180, same: false, first: 120, last: 299, sessions: 0 });
  await expect(page.locator('tbody tr')).toHaveCount(10);
  await expect(page.locator('tbody tr').first().locator('.sparkline__line')).toHaveAttribute('d', /L100 /);
  await expect(page.locator('tbody tr').first().locator('[data-key=qps]')).toHaveText('299');
});
