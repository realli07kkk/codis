'use strict';

var dashboard = angular.module('dashboard-fe', []);

dashboard.config(['$httpProvider', function ($httpProvider) {
    $httpProvider.defaults.useXDomain = true;
    delete $httpProvider.defaults.headers.common['X-Requested-With'];
}]);

dashboard.run(['$window', function ($window) {
    if ($window.Highcharts) {
        $window.Highcharts.setOptions({
            global: {useUTC: false},
            time: {useUTC: false},
            exporting: {enabled: false},
            credits: {enabled: false},
            lang: {
                thousandsSep: ',',
                noData: '暂无监控数据'
            }
        });
    }
}]);

function genXAuth(name) {
    return sha256('Codis-XAuth-[' + name + ']').substring(0, 32);
}

function slotPlanDigest(plan) {
    return sha256(Object.keys(plan).sort(function (a, b) { return a - b; })
        .map(function (id) { return id + '=' + plan[id] + '\n'; }).join(''));
}

// 到期时若页面不可见，恢复可见后只补一次。销毁页面时同时取消待执行的回调。
dashboard.factory('VisibleTimeout', ['$timeout', '$document', function ($timeout, $document) {
    function schedule(callback, delay) {
        var token = {};
        function run() {
            if ($document[0].hidden) {
                $document.on('visibilitychange', resume);
                return;
            }
            callback();
        }
        function resume() {
            if ($document[0].hidden) { return; }
            $document.off('visibilitychange', resume);
            token.timer = $timeout(run, 0);
        }
        token.resume = resume;
        token.timer = $timeout(run, delay);
        return token;
    }
    schedule.cancel = function (token) {
        if (!token) { return; }
        $document.off('visibilitychange', token.resume);
        $timeout.cancel(token.timer);
    };
    return schedule;
}]);

function isValidInput(value) {
    return value !== undefined && value !== null && String(value).trim() !== '' && value !== 'NA';
}

function humanSize(size) {
    if (size === undefined || size === null || size === '' || isNaN(Number(size))) {
        return '—';
    }
    var value = Number(size);
    var negative = value < 0;
    value = Math.abs(value);
    var units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
    var index = 0;
    while (value >= 1024 && index < units.length - 1) {
        value /= 1024;
        index++;
    }
    var digits = index === 0 ? 0 : (value >= 100 ? 1 : 2);
    return (negative ? '-' : '') + value.toFixed(digits) + ' ' + units[index];
}

function padInt2Str(value, size) {
    var text = String(value);
    while (text.length < size) {
        text = '0' + text;
    }
    return text;
}

dashboard.factory('Format', [function () {
    function number(value, digits) {
        if (value === undefined || value === null || value === '' || isNaN(Number(value))) {
            return '—';
        }
        var numeric = Number(value);
        return numeric.toLocaleString('zh-CN', {
            minimumFractionDigits: digits || 0,
            maximumFractionDigits: digits || 0
        });
    }

    function date(value, withSeconds) {
        if (!value) {
            return '—';
        }
        var parsed = angular.isDate(value) ? value : new Date(value);
        if (isNaN(parsed.getTime())) {
            return String(value);
        }
        var text = parsed.getFullYear() + '-' + padInt2Str(parsed.getMonth() + 1, 2) + '-' +
            padInt2Str(parsed.getDate(), 2) + ' ' + padInt2Str(parsed.getHours(), 2) + ':' +
            padInt2Str(parsed.getMinutes(), 2);
        return withSeconds ? text + ':' + padInt2Str(parsed.getSeconds(), 2) : text;
    }

    return {
        number: number,
        bytes: humanSize,
        date: date,
        time: function (value) { return date(value, true).slice(11); },
        percent: function (value) { return value === undefined || value === null ? '—' : number(value, 1) + '%'; },
        placeholder: '—'
    };
}]);

dashboard.factory('Preferences', ['$window', function ($window) {
    var prefix = new URLSearchParams($window.location.search).get('mock') === '1' ?
        'codis.mock.console.' : 'codis.console.';
    function read(key, fallback) {
        try {
            var raw = $window.localStorage.getItem(prefix + key);
            return raw === null ? angular.copy(fallback) : angular.fromJson(raw);
        } catch (ignore) {
            return angular.copy(fallback);
        }
    }
    function write(key, value) {
        try {
            $window.localStorage.setItem(prefix + key, angular.toJson(value));
        } catch (ignore) {
            // Storage can be unavailable in private or restricted browser contexts.
        }
        return value;
    }
    return {get: read, set: write};
}]);

dashboard.factory('Activity', ['Preferences', function (Preferences) {
    function list(product, target) {
        var items = Preferences.get('activities', []);
        return items.filter(function (item) {
            return (!product || item.product === product) && (!target || item.target === target);
        });
    }
    function add(product, action, target, result) {
        var items = Preferences.get('activities', []);
        items.unshift({
            id: Date.now() + '-' + Math.random().toString(16).slice(2),
            product: product,
            action: action,
            target: target || '集群',
            result: result || 'success',
            time: new Date().toISOString()
        });
        Preferences.set('activities', items.slice(0, 120));
    }
    return {list: list, add: add};
}]);

dashboard.factory('Router', ['$window', '$rootScope', '$timeout', function ($window, $rootScope, $timeout) {
    var current = {product: '', page: 'overview', id: ''};
    var scrollPositions = {};
    var knownPages = {
        overview: true,
        proxies: true,
        groups: true,
        slots: true,
        sentinels: true,
        security: true,
        analysis: true,
        recovery: true,
        migration: true,
        'proxy-detail': true,
        'group-detail': true,
        'sentinel-detail': true
    };

    function decode(value) {
        try {
            return decodeURIComponent(value || '');
        } catch (ignore) {
            return value || '';
        }
    }

    function parse() {
        var hash = $window.location.hash || '';
        if (/^#[^/]/.test(hash) && hash.length > 1) {
            return {product: decode(hash.slice(1)), page: 'overview', id: ''};
        }
        var parts = hash.replace(/^#\/?/, '').split('/');
        var product = decode(parts.shift());
        var page = decode(parts.shift()) || 'overview';
        var id = decode(parts.join('/'));
        if (page === 'proxies' && id) {
            page = 'proxy-detail';
        } else if (page === 'groups' && id) {
            page = 'group-detail';
        } else if (page === 'sentinels' && id) {
            page = 'sentinel-detail';
        }
        if (!knownPages[page]) {
            page = 'overview';
            id = '';
        }
        return {product: product, page: page, id: id};
    }

    function publish() {
        var next = parse();
        if (current.product && (current.product !== next.product || current.page !== next.page || current.id !== next.id)) {
            scrollPositions[current.product + '/' + current.page + '/' + current.id] = $window.scrollY;
        }
        current = next;
        $rootScope.$applyAsync(function () {
            $rootScope.$broadcast('route:changed', angular.copy(current));
        });
        $timeout(function () {
            var key = current.product + '/' + current.page + '/' + current.id;
            $window.scrollTo(0, scrollPositions[key] || 0);
        }, 60);
    }

    function go(product, page, id) {
        var next = '#/' + encodeURIComponent(product || '') + '/' + encodeURIComponent(page || 'overview');
        if (id !== undefined && id !== null && id !== '') {
            next += '/' + encodeURIComponent(id);
        }
        if ($window.location.hash === next) {
            publish();
        } else {
            $window.location.hash = next;
        }
    }

    angular.element($window).on('hashchange', publish);
    current = parse();

    return {
        current: current,
        parse: parse,
        go: go,
        refresh: publish,
        basePage: function (page) {
            var detailPages = {
                'proxy-detail': 'proxies',
                'group-detail': 'groups',
                'sentinel-detail': 'sentinels'
            };
            return detailPages[page] || page || 'overview';
        }
    };
}]);

dashboard.factory('Api', ['$http', '$window', '$injector', '$q', '$rootScope', function ($http, $window, $injector, $q, $rootScope) {
    var params = new URLSearchParams($window.location.search);
    var mock = params.get('mock') === '1';

    var listing;
    function list() {
        if (!listing) {
            var result = mock ? $injector.get('MockApi').list() : request('GET', '', '/list');
            listing = result.finally(function () { listing = null; });
        }
        return listing;
    }

    function request(method, product, path, data, config) {
        if (mock) {
            return $injector.get('MockApi').request(method, product, path, data, config);
        }
        var resolved = path.replace('{xauth}', product ? genXAuth(product) : '');
        var url = resolved;
        if (product) {
            url += (url.indexOf('?') >= 0 ? '&' : '?') + 'forward=' + encodeURIComponent(product);
        }
        var options = angular.extend({}, config || {}, {
            method: method,
            url: url,
            data: data
        });
        return $http(options).then(function (response) {
            return response.data;
        }, function (response) {
            if (!product || response.status !== 403) { return $q.reject(response); }
            // FE 找不到转发目标时也返回 403，先核对最新发现列表。
            return list().then(function (products) {
                response.missingProduct = (products || []).indexOf(product) < 0;
                $rootScope.$broadcast('products:updated', products || []);
            }, function () { response.discoveryFailed = true; }).then(function () {
                return $q.reject(response);
            });
        });
    }

    function errorMessage(response) {
        if (!response) {
            return '请求失败，请稍后重试';
        }
        if (response.status === -1) {
            return '无法连接 Dashboard，请检查网络或服务状态';
        }
        if (response.missingProduct) { return '集群已移除或尚未注册，请刷新集群列表'; }
        if (response.discoveryFailed) { return '无法确认集群路由或访问权限，请刷新集群列表'; }
        if (response.status === 403) {
            return '当前账号没有访问此集群的权限';
        }
        var data = response.data;
        if (data) {
            if (typeof data === 'string') {
                if (/<\s*(!doctype|html|head|body|title)\b/i.test(data)) {
                    return 'Dashboard 或反向代理返回了不可解析的错误响应（HTTP ' + (response.status || 'unknown') + '）；请检查 Dashboard 日志和反向代理状态';
                }
                return data;
            }
            return data.Cause || data.cause || data.message || data.error || angular.toJson(data);
        }
        return '请求失败（HTTP ' + (response.status || 'unknown') + '）';
    }

    return {
        request: request,
        list: list,
        overview: function (product) {
            return request('GET', product, '/topom');
        },
        stats: function (product) {
            return request('GET', product, '/api/topom/stats/{xauth}');
        },
        segment: function (value) {
            return encodeURIComponent(value === undefined || value === null ? '' : String(value));
        },
        errorMessage: errorMessage,
        isForbidden: function (response) { return response && !response.missingProduct && !response.discoveryFailed && response.status === 403; },
        isMock: function () { return mock; },
        scenario: function () { return params.get('scenario') || 'normal'; }
    };
}]);

dashboard.factory('ClusterStore', ['Api', '$q', '$rootScope', function (Api, $q, $rootScope) {
    var cache = Object.create(null);
    var sequences = Object.create(null);
    var maxAge = 5000;
    var severity = {HEALTHY: 0, PENDING: 1, WARNING: 2, TIMEOUT: 3, ERROR: 4};

    function escalate(group, status) {
        if (severity[status] > severity[group.status]) { group.status = status; }
    }

    function observation(wrapper) {
        // 只展示故障分类，避免直接输出包含连接详情的后端错误。
        var reason = '';
        if (wrapper && wrapper.timeout) { reason = '采样超时，请检查节点负载和网络'; }
        else if (wrapper && wrapper.error) {
            var cause = String(wrapper.error.Cause || wrapper.error.cause || wrapper.error);
            if (/refused/i.test(cause)) { reason = '连接被拒绝，请检查节点服务和端口'; }
            else if (/timeout|deadline/i.test(cause)) { reason = '采样超时，请检查节点负载和网络'; }
            else if (/auth|permission/i.test(cause)) { reason = '认证或权限检查失败，请核对节点配置'; }
            else { reason = '采样失败，请检查 Dashboard 日志'; }
        } else if (!wrapper || !wrapper.stats) { reason = '尚未收到采样'; }
        return {reason: reason, sampledAt: wrapper && wrapper.unixtime > 0 ? new Date(wrapper.unixtime * 1000) : null};
    }

    function emptyState(product) {
        return {
            product: product,
            model: {},
            config: {},
            raw: {},
            proxies: [],
            groups: [],
            sentinels: [],
            slots: [],
            slotActions: [],
            slotAction: {},
            sentinelMasters: {},
            sentinelOutOfSync: false,
            totals: {
                qps: null,
                sessions: null,
                memory: null,
                keys: null,
                resources: 0,
                healthy: 0,
                issues: 0
            },
            issues: [],
            histories: {},
            loading: true,
            refreshing: false,
            error: null,
            forbidden: false,
            updatedAt: null
        };
    }

    function state(product) {
        if (!cache[product]) {
            cache[product] = emptyState(product);
            sequences[product] = sequences[product] || 0;
        }
        return cache[product];
    }

    function proxyStatus(wrapper) {
        if (!wrapper) { return 'PENDING'; }
        if (wrapper.timeout) { return 'TIMEOUT'; }
        if (wrapper.error) { return 'ERROR'; }
        return wrapper.stats && wrapper.stats.online ? 'HEALTHY' : 'PENDING';
    }

    function serverStatus(wrapper) {
        if (!wrapper) { return 'PENDING'; }
        if (wrapper.timeout) { return 'TIMEOUT'; }
        if (wrapper.error) { return 'ERROR'; }
        return wrapper.stats ? 'HEALTHY' : 'PENDING';
    }

    function numeric(value) {
        if (value === undefined || value === null || value === '' || isNaN(Number(value))) {
            return null;
        }
        return Number(value);
    }

    function dbKeys(stats) {
        var total = 0;
        var found = false;
        angular.forEach(stats || {}, function (value, key) {
            if (/^db\d+$/.test(key) && typeof value === 'string') {
                var match = value.match(/keys=(\d+)/);
                if (match) {
                    total += Number(match[1]);
                    found = true;
                }
            }
        });
        return found ? total : null;
    }

    function normalizeProxies(raw, target) {
        var models = raw.proxy && raw.proxy.models ? raw.proxy.models : [];
        var wrappers = raw.proxy && raw.proxy.stats ? raw.proxy.stats : {};
        var qps = 0;
        var sessions = 0;
        var hasQps = false;
        var hasSessions = false;
        var proxies = models.map(function (model) {
            var wrapper = wrappers[model.token];
            var stats = wrapper && !wrapper.error && !wrapper.timeout && wrapper.stats ? wrapper.stats : {};
            var ops = stats.ops || {};
            var sessionStats = stats.sessions || {};
            var currentQps = numeric(ops.qps);
            var alive = numeric(sessionStats.alive);
            if (currentQps !== null) {
                qps += currentQps;
                hasQps = true;
            }
            if (alive !== null) {
                sessions += alive;
                hasSessions = true;
            }
            return angular.extend({}, model, {
                name: model.token || model.proxy_addr,
                status: proxyStatus(wrapper),
                observation: observation(wrapper),
                qps: currentQps,
                sessions: alive,
                totalSessions: numeric(sessionStats.total),
                commands: numeric(ops.total),
                fails: numeric(ops.fails),
                redisErrors: ops.redis ? numeric(ops.redis.errors) : null,
                switched: !!(stats.sentinels && stats.sentinels.switched),
                primaryOnly: !!(stats.backend && stats.backend.primary_only),
                proxyLink: model.admin_addr ? model.admin_addr + '/proxy' : '',
                statsLink: model.admin_addr ? model.admin_addr + '/proxy/stats' : ''
            });
        });
        target.totals.qps = hasQps ? qps : null;
        target.totals.sessions = hasSessions ? sessions : null;
        return proxies;
    }

    function normalizeGroups(raw, target) {
        var models = raw.group && raw.group.models ? raw.group.models : [];
        var wrappers = raw.group && raw.group.stats ? raw.group.stats : {};
        var memory = 0;
        var keys = 0;
        var hasMemory = false;
        var hasKeys = false;
        var groups = models.map(function (model) {
            var promoting = model.promoting || {};
            var group = angular.extend({}, model, {
                name: 'Group-' + model.id,
                servers: [],
                runids: {},
                isPromoting: !!promoting.state,
                promotingIndex: promoting.index || 0,
                memory: null,
                keys: null,
                status: 'HEALTHY'
            });
            var groupMemory = 0;
            var groupKeys = 0;
            var hasGroupMemory = false;
            var hasGroupKeys = false;
            (model.servers || []).forEach(function (server, index) {
                var wrapper = wrappers[server.server];
                var stats = wrapper && !wrapper.error && !wrapper.timeout && wrapper.stats ? wrapper.stats : {};
                var usedMemory = numeric(stats.used_memory);
                var maxMemory = numeric(stats.maxmemory);
                var keyCount = dbKeys(stats);
                var master = stats.master_addr ? stats.master_addr + ':' + (stats.master_link_status || 'unknown') : 'NO:ONE';
                var valkeyVersion = stats.valkey_version || (wrapper && wrapper.valkey_version) || '';
                var redisVersion = stats.redis_version || (wrapper && wrapper.redis_version) || '';
                var version = valkeyVersion || redisVersion;
                var engine = version ? (valkeyVersion || stats.server_name === 'valkey' ? 'Valkey ' : 'Redis ') + version : '';
                var normalized = angular.extend({}, server, {
                    name: server.server,
                    status: serverStatus(wrapper),
                    observation: observation(wrapper),
                    memory: usedMemory,
                    maxMemory: maxMemory,
                    keys: keyCount,
                    master: master,
                    version: version,
                    engine: engine,
                    runId: stats.run_id || '',
                    isPrimary: index === 0,
                    masterHealthy: index === 0 ? master === 'NO:ONE' : master === model.servers[0].server + ':up',
                    canRemove: !promoting.state && (index !== 0 || model.servers.length <= 1),
                    canPromote: !promoting.state && index !== 0,
                    isPromoting: !!promoting.state && index === (promoting.index || 0),
                    actionState: server.action && server.action.state ? server.action.state : ''
                });
                if (stats.run_id) {
                    group.runids[stats.run_id] = server.server;
                }
                if (index === 0) {
                    if (usedMemory !== null) {
                        groupMemory = usedMemory;
                        memory += usedMemory;
                        hasMemory = true;
                        hasGroupMemory = true;
                    }
                    if (keyCount !== null) {
                        groupKeys = keyCount;
                        keys += keyCount;
                        hasKeys = true;
                        hasGroupKeys = true;
                    }
                }
                if (normalized.status === 'HEALTHY' && !normalized.masterHealthy) {
                    normalized.status = 'WARNING';
                    normalized.observation.reason = '复制关系或主从连接异常';
                }
                escalate(group, normalized.status);
                group.servers.push(normalized);
            });
            group.memory = hasGroupMemory ? groupMemory : null;
            group.keys = hasGroupKeys ? groupKeys : null;
            group.canRemove = group.servers.length === 0;
            return group;
        });
        target.totals.memory = hasMemory ? memory : null;
        target.totals.keys = hasKeys ? keys : null;
        return groups;
    }

    function normalizeSentinels(raw, groups, product, target) {
        var ha = raw.sentinels || {};
        var model = ha.model || {};
        var wrappers = ha.stats || {};
        var sentinels = (model.servers || []).map(function (address) {
            var wrapper = wrappers[address];
            var stats = wrapper && !wrapper.error && !wrapper.timeout && wrapper.stats ? wrapper.stats : {};
            var item = {
                name: address,
                server: address,
                status: serverStatus(wrapper),
                observation: observation(wrapper),
                masters: null,
                mastersDown: null,
                slaves: null,
                sentinels: null,
                averageSlaves: null,
                averageSentinels: null,
                runidError: ''
            };
            if (item.status === 'HEALTHY') {
                var masters = numeric(stats.sentinel_masters) || 0;
                var activeMasters = 0;
                var down = 0;
                var slaves = 0;
                var sentinelCount = 0;
                for (var index = 0; index < masters; index++) {
                    var record = stats['master' + index];
                    if (!record) { continue; }
                    var fields = {};
                    record.split(',').forEach(function (pair) {
                        var parts = pair.split('=');
                        if (parts.length === 2) { fields[parts[0]] = parts[1]; }
                    });
                    if (!fields.name || fields.name.lastIndexOf(product + '-') !== 0) { continue; }
                    activeMasters++;
                    if (fields.status !== 'ok') { down++; }
                    slaves += numeric(fields.slaves) || 0;
                    sentinelCount += numeric(fields.sentinels) || 0;
                }
                item.masters = activeMasters;
                item.mastersDown = down;
                item.slaves = slaves;
                item.sentinels = sentinelCount;
                item.averageSlaves = activeMasters ? slaves / activeMasters : 0;
                item.averageSentinels = activeMasters ? sentinelCount / activeMasters : 0;
                if (down > 0) { item.status = 'WARNING'; }
                if (wrapper.sentinel) {
                    groups.forEach(function (group) {
                        var observed = wrapper.sentinel[product + '-' + group.id] || {};
                        var runids = {};
                        if (observed.master) {
                            runids[observed.master.runid] = observed.master.ip + ':' + observed.master.port;
                        }
                        (observed.slaves || []).forEach(function (server) {
                            runids[server.runid] = server.ip + ':' + server.port;
                        });
                        angular.forEach(runids, function (addressValue, runid) {
                            if (group.runids[runid] === undefined) {
                                item.runidError = 'Group-' + group.id + ' 多出的节点 ' + addressValue;
                            }
                        });
                        angular.forEach(group.runids, function (addressValue, runid) {
                            if (runids[runid] === undefined) {
                                item.runidError = 'Group-' + group.id + ' 缺失的节点 ' + addressValue;
                            }
                        });
                    });
                }
                if (item.runidError) { item.status = 'WARNING'; }
            }
            return item;
        });
        target.sentinelMasters = ha.masters || {};
        target.sentinelOutOfSync = !!model.out_of_sync;
        return sentinels;
    }

    function applyHA(target) {
        target.groups.forEach(function (group) {
            var master = target.sentinels.length && target.sentinelMasters[group.id] || '';
            group.haMaster = master;
            group.haState = !master ? 'UNKNOWN' :
                (group.servers.length && group.servers[0].server === master ? 'OK' : 'CONFLICT');
            group.haWarning = master && !group.servers.some(function (server) {
                return server.server === master;
            }) ? master : '';
            group.servers.forEach(function (server) {
                server.haStatus = !master ? 'unknown' : server.server === master ?
                    (server.isPrimary ? 'master' : 'real-master') : (server.isPrimary ? 'not-master' : 'replica');
            });
            if (!group.servers.length) { escalate(group, 'PENDING'); }
            if (group.out_of_sync || (target.sentinels.length && group.haState !== 'OK')) {
                escalate(group, 'WARNING');
            }
        });
    }

    function appendHistory(previous, next, key, metric, value, time) {
        var id = key + ':' + metric;
        var points = (previous[id] || []).slice(-179);
        points.push([time, value === undefined ? null : value]);
        next[id] = points;
    }

    function coverage(target, key) {
        var isProxy = key === 'qps' || key === 'sessions';
        var rows = isProxy ? target.proxies : target.groups;
        var count = rows.filter(function (item) { return item[key] != null; }).length;
        return (!count ? '尚未采集 ' : count < rows.length ? '部分采样 ' : '已采集 ') + count + '/' + rows.length +
            (isProxy ? ' 个 Proxy' : ' 个 Group 的 Master');
    }

    function recordHistory(target) {
        var time = Date.now();
        // 重建索引，已移除资源的历史随上一份快照释放。
        var previous = target.histories;
        var next = Object.create(null);
        var sampled = target.proxies.filter(function (proxy) { return proxy.qps !== null; });
        var members = JSON.stringify(sampled.map(function (proxy) { return proxy.token; }).sort());
        target.comparableQps = sampled.length === target.proxies.length && members === target.qpsMembers &&
            target.proxyCount === target.proxies.length;
        if (members !== target.qpsMembers) { delete previous['cluster:qps']; }
        target.proxyCount = target.proxies.length;
        target.qpsMembers = members;
        ['qps', 'sessions', 'memory', 'keys'].forEach(function (metric) {
            appendHistory(previous, next, 'cluster', metric, target.totals[metric], time);
        });
        target.proxies.forEach(function (proxy) {
            appendHistory(previous, next, 'proxy:' + proxy.token, 'qps', proxy.qps, time);
            appendHistory(previous, next, 'proxy:' + proxy.token, 'sessions', proxy.sessions, time);
            appendHistory(previous, next, 'proxy:' + proxy.token, 'fails', proxy.fails, time);
        });
        target.groups.forEach(function (group) {
            appendHistory(previous, next, 'group:' + group.id, 'memory', group.memory, time);
            appendHistory(previous, next, 'group:' + group.id, 'keys', group.keys, time);
        });
        target.histories = next;
    }

    function normalize(product, raw, target) {
        target.raw = raw || {};
        target.proxies = normalizeProxies(raw || {}, target);
        target.groups = normalizeGroups(raw || {}, target);
        target.sentinels = normalizeSentinels(raw || {}, target.groups, product, target);
        applyHA(target);
        target.slots = raw.slots || [];
        target.slotAction = raw.slot_action || {};
        target.slotActions = target.slots.filter(function (slot) {
            return slot.action && slot.action.state;
        });
        target.issues = [];
        target.proxies.forEach(function (proxy) {
            if (proxy.status !== 'HEALTHY') {
                target.issues.push({type: 'proxy', id: proxy.token, name: proxy.token, status: proxy.status, description: proxy.observation.reason || 'Proxy 当前未上线'});
            }
        });
        target.groups.forEach(function (group) {
            if (group.out_of_sync || (target.sentinels.length && group.haState !== 'OK')) {
                var warnings = [];
                if (group.out_of_sync) { warnings.push('拓扑未同步'); }
                if (group.haState === 'CONFLICT') { warnings.push('HA 主节点冲突 · ' + group.haMaster); }
                if (target.sentinels.length && !group.haMaster) { warnings.push('HA 主节点未知'); }
                target.issues.push({type: 'group', id: group.id, name: group.name, status: 'WARNING', description: warnings.join(' · ')});
            }
            group.servers.forEach(function (server) {
                if (server.status !== 'HEALTHY') {
                    target.issues.push({type: 'group', id: group.id, name: server.server, status: server.status, description: group.name + ' · ' + server.observation.reason});
                }
            });
        });
        target.sentinels.forEach(function (sentinel) {
            if (sentinel.status !== 'HEALTHY') {
                target.issues.push({type: 'sentinel', id: sentinel.server, name: sentinel.server, status: sentinel.status, description: sentinel.observation.reason || sentinel.runidError || 'Sentinel 监控状态需要检查'});
            }
        });
        if (target.sentinelOutOfSync) {
            target.issues.push({type: 'sentinel', id: '', name: 'Sentinel', status: 'WARNING', description: 'HA 配置未同步'});
        }
        var all = target.proxies.concat(target.sentinels);
        target.groups.forEach(function (group) { all = all.concat(group.servers); });
        target.totals.resources = all.length;
        target.totals.healthy = all.filter(function (item) { return item.status === 'HEALTHY'; }).length;
        target.totals.unknown = all.filter(function (item) { return item.status === 'PENDING'; }).length;
        target.totals.unhealthy = all.length - target.totals.healthy - target.totals.unknown;
        target.totals.issues = target.issues.length;
        recordHistory(target);
        target.updatedAt = new Date();
        target.loading = false;
        target.refreshing = false;
        target.error = null;
        target.forbidden = false;
        $rootScope.$broadcast('cluster:updated', {product: product, state: target});
        return target;
    }

    function load(product, force) {
        var target = state(product);
        if (target.pending && !force) { return target.pending; }
        if (target.updatedAt && !force && !target.error && Date.now() - target.updatedAt.getTime() < maxAge) {
            return $q.when(target);
        }
        return fetchSnapshot(product, true);
    }

    function fetchSnapshot(product, full) {
        var target = state(product);
        var sequence = ++sequences[product];
        target.refreshing = !!target.updatedAt;
        target.loading = !target.updatedAt;
        var request = full ? Api.overview(product) : Api.stats(product);
        target.pending = request.then(function (data) {
            if (sequence !== sequences[product]) { return target; }
            if (full) {
                target.model = data.model || {};
                target.config = data.config || {};
            }
            return normalize(product, full ? data.stats || {} : data || {}, target);
        }).catch(function (response) {
            if (sequence === sequences[product]) {
                target.loading = false;
                target.refreshing = false;
                target.error = Api.errorMessage(response);
                target.forbidden = Api.isForbidden(response);
            }
            return $q.reject(response);
        }).finally(function () {
            if (sequence === sequences[product]) { target.pending = null; }
        });
        return target.pending;
    }

    function refresh(product) {
        return fetchSnapshot(product, !state(product).updatedAt);
    }

    // 资源刚被移除时旧行仍可能参与本轮脏检查，空序列也必须保持引用稳定。
    var noSamples = Object.freeze([]);
    function history(product, key, metric) {
        var target = state(product);
        return target.histories[key + ':' + metric] || noSamples;
    }

    return {
        state: state,
        load: load,
        refresh: refresh,
        history: history,
        coverage: coverage,
        clear: function (product) { sequences[product]++; delete cache[product]; }
    };
}]);
