const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const path = require('node:path');
const { test } = require('node:test');
const { runInNewContext } = require('node:vm');

const source = readFileSync(path.join(__dirname, '../internal/cpa/panel.go'), 'utf8');
const [, script] = source.match(/<script>([\s\S]+?)<\/script>/);
const statePath = '/v0/management/qwenwork/api/state';

function storage(values) {
  const items = new Map(Object.entries(values));
  return {
    getItem: key => items.get(key) ?? null,
    setItem: (key, value) => items.set(key, value),
    removeItem: key => items.delete(key),
  };
}

async function openPanel({ local = {}, session = {}, respond = () => [200, {}] } = {}) {
  const elements = new Map();
  const handlers = new Map();
  const requests = [];
  const headers = [];
  const sessionStorage = storage(session);
  const localStorage = storage(local);
  function element(id) {
    if (!elements.has(id)) {
      elements.set(id, {
        style: {},
        textContent: '',
        value: '',
        addEventListener: (event, handler) => handlers.set(id + ':' + event, handler),
      });
    }
    return elements.get(id);
  }
  await runInNewContext(script, {
    document: { getElementById: element },
    localStorage,
    sessionStorage,
    fetch: async (url, options) => {
      const auth = options.headers.Authorization;
      requests.push([url, auth]);
      headers.push(options.headers);
      const [status, data] = respond(auth);
      return { status, ok: status >= 200 && status < 300, json: async () => data };
    },
  });
  return {
    element,
    requests,
    headers,
    localStorage,
    sessionStorage,
    async submit(value) {
      element('key').value = value;
      await handlers.get('auth:submit')({ preventDefault() {} });
    },
  };
}

test('uses the nested management key injected by the host', async () => {
  const panel = await openPanel({
    local: { 'cli-proxy-auth': '{"state":{"managementKey":"host-test-key"},"version":0}' },
  });
  assert.deepEqual(panel.requests, [[statePath, 'Bearer host-test-key']]);
  assert.equal(panel.element('status').textContent, '正常');
});

test('sends the management key in both supported headers', async () => {
  const panel = await openPanel({
    local: { 'cli-proxy-auth': '{"state":{"managementKey":"host-test-key"},"version":0}' },
  });
  assert.equal(panel.headers[0]['X-Management-Key'], 'host-test-key');
  assert.equal(panel.headers[0].Authorization, 'Bearer host-test-key');
});

test('reads a legacy key when the host entry has no usable credential', async () => {
  const panel = await openPanel({
    local: { 'cli-proxy-auth': '{"state":{}}' },
    session: { managementKey: 'legacy-test-key' },
  });
  assert.deepEqual(panel.requests, [[statePath, 'Bearer legacy-test-key']]);
});

test('prompts without sending a request when stored auth has no key', async () => {
  const panel = await openPanel({ local: { 'cli-proxy-auth': '{"state":' } });
  assert.deepEqual(panel.requests, []);
  assert.equal(panel.element('auth').style.display, 'block');
  assert.equal(panel.element('status').textContent, '需要管理密钥');
});

test('manual entry overrides a rejected host key and renders balances', async () => {
  const panel = await openPanel({
    local: { 'cli-proxy-auth': '{"state":{"managementKey":"expired-test-key"}}' },
    respond: auth => auth === 'Bearer manual-test-key'
      ? [200, { quota: 75.5, monthly: 0, monthlyShare: 0, longterm: 75.5, longtermShare: 100, daily: null }]
      : [401],
  });

  assert.equal(panel.element('auth').style.display, 'block');
  assert.equal(panel.element('status').textContent, '管理密钥无效');
  await panel.submit('another-expired-test-key');
  assert.equal(panel.sessionStorage.getItem('qwenwork.managementKey'), null);
  assert.equal(panel.localStorage.getItem('qwenwork.managementKey'), null);

  await panel.submit('  manual-test-key  ');
  assert.deepEqual(panel.requests, [
    [statePath, 'Bearer expired-test-key'],
    [statePath, 'Bearer another-expired-test-key'],
    [statePath, 'Bearer manual-test-key'],
  ]);
  assert.equal(panel.element('auth').style.display, 'none');
  assert.equal(panel.element('key').value, '');
  assert.equal(panel.element('quota').textContent, '75.5');
  assert.equal(panel.element('monthly').textContent, '0');
  assert.equal(panel.element('monthlyShare').textContent, '剩余约 0%');
  assert.equal(panel.element('longShare').textContent, '剩余约 100%');
  assert.equal(panel.element('daily').textContent, '—');
  assert.equal(panel.element('status').textContent, '正常');
  assert.equal(panel.localStorage.getItem('qwenwork.managementKey'), 'manual-test-key');
});

test('treats a forbidden response as a rejected management key', async () => {
  const panel = await openPanel({
    local: { managementKey: 'test-key' },
    respond: () => [403],
  });
  assert.equal(panel.element('auth').style.display, 'block');
  assert.equal(panel.element('status').textContent, '管理密钥无效');
});

test('reports HTTP errors before attempting to render quota data', async () => {
  const panel = await openPanel({
    local: { managementKey: 'test-key' },
    respond: () => [500],
  });
  assert.equal(panel.element('status').textContent, '请求失败：HTTP 500');
  assert.equal(panel.element('quota').textContent, '');
});

test('surfaces the plugin error reported by the state endpoint', async () => {
  const panel = await openPanel({
    local: { managementKey: 'test-key' },
    respond: () => [200, { error: '凭据不可用: 已找到 1 个千问办公凭据，但全部已停用或不可用' }],
  });
  assert.equal(panel.element('status').textContent, '错误：凭据不可用: 已找到 1 个千问办公凭据，但全部已停用或不可用');
});
