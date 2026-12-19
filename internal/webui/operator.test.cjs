const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const { runInNewContext } = require('node:vm');

class Element {
  children = [];
  attributes = {};
  handlers = {};
  text = '';
  set textContent(value) { this.text = value; this.children = []; }
  get textContent() { return this.text + this.children.map(child => child.textContent ?? child).join(''); }
  set innerHTML(value) { this.textContent = value; }
  appendChild(child) { this.children.push(child); }
  append(child) { this.appendChild(child); }
  setAttribute(key, value) { this.attributes[key] = value; }
  addEventListener(key, handler) { this.handlers[key] = handler; }
}

function fixture(session = null) {
  const timers = [], sockets = [], dom = new Map(), chunks = [];
  const document = {
    createElement: () => new Element(), querySelectorAll: () => [],
    getElementById(id) { if (!dom.has(id)) dom.set(id, new Element()); return dom.get(id); },
  };
  class WebSocket {
    static OPEN = 1;
    readyState = 1;
    requests = [];
    constructor() { sockets.push(this); }
    send(raw) { this.requests.push(JSON.parse(raw)); }
    frame(frame) { return this.onmessage({ data: JSON.stringify(frame) }); }
    event(event, payload) { return this.frame({ type: 'event', event, payload }); }
    reply(req, payload, ok = true) { return this.frame({ type: 'response', id: req.id, ok, [ok ? 'payload' : 'error']: payload }); }
    close() { this.readyState = 3; this.onclose(); }
    request(method) { const req = this.requests.findLast(req => req.method === method); assert.ok(req, method); return req; }
  }
  const read = name => readFileSync(join(__dirname, 'src/js', name + '.js'), 'utf8');
  const context = { document, localStorage: { getItem: key => key === 'metiq_session' ? session : null, setItem() {} },
    AbortController, WebSocket, navigator: {}, location: { protocol: 'https:', host: 'fixture.invalid' },
    setTimeout: (fn, delay) => timers.push({ fn, delay }), chunks };
  const stubs = `
    const setConnected = ok => { connected = !!ok; };
    addMsg = text => msgs.append(text);
    renderHistoryEntry = entry => addMsg(entry.text);
    const appendChunk = text => chunks.push('append:' + text);
    const replaceStreaming = text => chunks.push('replace:' + text);
    const setRunActive = () => {}, finalizeStreaming = () => {}, showThinking = () => {}, hideThinking = () => {};
    const updateRunControls = () => {}, closeSidebarOnMobile = () => {}, handleTerminalDisconnect = () => {};
    const showNextApproval = () => {}, showNextQuestion = () => {};
    loadCommandCatalog = () => {};
    const reconcilePendingApprovals = () => callMethod('approval.list', {});
    const reconcilePendingQuestions = () => callMethod('question.list', {});
    // Inventory is unrelated to these protocol fixtures.
    loadSidebar = () => {};
    globalThis.ui = { connect, switchSession, loadSessionHistory, openManagementView,
      renderCanvasContent, pending: id => !!pendingResolvers[id], ready: () => connected };
  `;
  runInNewContext(['state', 'chat', 'operator-views', 'views', 'gateway-client', 'sidebar'].map(read).join('\n') + stubs + '\n})();', context);
  return { ui: context.ui, chunks, sockets, timers, msgs: dom.get('messages') };
}

async function hello(socket, extraMethods = [], events = [], scopes = ['operator.read'], chatHistoryDelta = false) {
  await socket.event('connect.challenge', { nonce: 'fixture' });
  const connect = socket.request('connect');
  assert.equal(connect.params.minProtocol, 4);
  assert.equal(connect.params.maxProtocol, 4);
  await socket.reply(connect, { protocol: 4, auth: { scopes }, features: {
    chatHistoryDelta, events: ['chat', ...events], methodDescriptors: [{ name: 'chat.history', scope: 'operator.read' }, ...extraMethods],
  } });
  const subscription = socket.request('events.subscribe');
  assert.deepEqual(subscription.params.events, ['chat']);
  return subscription;
}

test('session switches cancel stale history and replay buffered v4 replacement events once', async () => {
  const f = fixture();
  f.ui.connect();
  const s = f.sockets[0];
  await s.reply(await hello(s), {});
  f.ui.switchSession('a');
  const oldA = s.request('chat.history');
  f.ui.switchSession('b');
  const oldB = s.request('chat.history');
  f.ui.switchSession('a');
  const a = s.request('chat.history');
  assert.equal(f.ui.pending(oldA.id), false);
  assert.equal(f.ui.pending(oldB.id), false);
  const delta = { sessionKey: 'a', runId: 'r', seq: 1, state: 'delta', replace: true, deltaText: 'draft' };
  await s.event('chat', delta);
  await s.event('chat', delta);
  assert.deepEqual(f.chunks, []);
  await s.reply(a, { messages: [{ text: 'history A' }] });
  await s.reply(oldA, { entries: [{ text: 'stale A' }] });
  await s.reply(oldB, { entries: [{ text: 'stale B' }] });
  assert.equal(f.msgs.textContent, 'history A');
  assert.deepEqual(f.chunks, ['replace:draft']);
});

test('reconnect backs off until v4 subscription ack and resumes history without approval scope', async () => {
  const f = fixture('selected');
  f.ui.connect();
  f.sockets[0].close();
  assert.equal(f.timers[0].delay, 1500);
  f.timers[0].fn();
  f.sockets[1].close();
  assert.equal(f.timers[1].delay, 3000);
  f.timers[1].fn();
  const s = f.sockets[2];
  const sub = await hello(s, [{ name: 'approval.list', scope: 'operator.approvals' }]);
  assert.equal(f.ui.ready(), false);
  assert.ok(!s.requests.some(r => r.method === 'chat.history'));
  await s.event('chat', { sessionKey: 'selected', runId: 'r', seq: 0, state: 'delta', deltaText: 'during setup' });
  await s.reply(sub, {});
  assert.equal(f.ui.ready(), true);
  assert.ok(!s.requests.some(r => r.method === 'approval.list'));
  const history = s.request('chat.history');
  assert.equal(history.params.session_id, 'selected');
  await s.reply(history, { entries: [{ text: 'resumed' }] });
  assert.equal(f.msgs.textContent, 'resumed');
  assert.deepEqual(f.chunks, ['append:during setup']);
  s.close();
  assert.equal(f.timers[2].delay, 1500);
});

test('history resumes with a cursor on the same session and replaces an invalidated snapshot', async () => {
  const f = fixture('selected');
  f.ui.connect();
  const first = f.sockets[0];
  await first.reply(await hello(first, [], [], ['operator.read'], true), {});
  const stateRevision = { pendingInputs: 'p', inFlightRun: 'r' };
  await first.reply(first.request('chat.history'), { kind: 'full', messages: [{ text: 'old' }], deltaCursor: 'a', stateRevision, inFlightRun: null });
  first.close();
  f.timers[0].fn();
  const second = f.sockets[1];
  await second.reply(await hello(second, [], [], ['operator.read'], true), {});
  const resume = second.request('chat.history');
  assert.equal(resume.params.cursor, 'a');
  assert.deepEqual(resume.params.knownState, stateRevision);
  await second.reply(resume, { kind: 'delta', messages: [{ text: 'new' }], deltaCursor: 'b', stateRevision });
  assert.equal(f.msgs.textContent, 'oldnew');
  f.ui.loadSessionHistory('selected');
  await second.reply(second.request('chat.history'), { kind: 'full', messages: [{ text: 'replacement' }] });
  assert.equal(f.msgs.textContent, 'replacement');
  f.ui.switchSession('other');
  assert.equal(second.request('chat.history').params.cursor, undefined);
});

test('operator panels enforce scopes, project only secret references and suppress raw errors', async () => {
  const f = fixture();
  assert.match((await f.ui.openManagementView('providers'), f.msgs.textContent), /Gateway disconnected/);
  f.ui.connect();
  const s = f.sockets[0];
  await s.reply(await hello(s, [
    { name: 'models.authStatus', scope: 'operator.read' }, { name: 'secrets.store.list', scope: 'operator.admin' },
  ]), {});
  await s.reply(s.request('models.authStatus'), { providers: [] });
  assert.match(f.msgs.textContent, /Permission denied/);
  assert.ok(!s.requests.some(r => r.method === 'secrets.store.list'));
  s.close();
  f.timers[0].fn();
  const admin = f.sockets[1];
  await admin.reply(await hello(admin, [
    { name: 'models.authStatus', scope: 'operator.read' }, { name: 'secrets.store.list', scope: 'operator.admin' },
  ], [], ['operator.read', 'operator.admin']), {});
  await admin.reply(admin.request('models.authStatus'), { details: { code: 'METHOD_SCOPE_REQUIRED' }, message: 'resolved-private-value' }, false);
  await admin.reply(admin.request('secrets.store.list'), { entries: [{ name: 'MY_REF', kind: 'env', value: 'resolved-private-value' }] });
  assert.match(f.msgs.textContent, /MY_REF/);
  assert.match(f.msgs.textContent, /Permission denied/);
  assert.doesNotMatch(f.msgs.textContent, /resolved-private-value/);
  await f.ui.openManagementView('plugins');
  assert.match(f.msgs.textContent, /Unsupported by this gateway/);
});

test('diagnostics and MCP auth status render only their allowlisted fields', async () => {
  const f = fixture();
  f.ui.connect();
  const s = f.sockets[0];
  await s.reply(await hello(s, [
    { name: 'diagnostics.capabilities', scope: 'operator.read' }, { name: 'mcp.authStatus', scope: 'operator.read' },
  ]), {});
  const activity = f.ui.openManagementView('activity');
  await s.reply(s.request('diagnostics.capabilities'), {
    process: { platform: 'darwin', arch: 'arm64' }, capabilities: { cpuProfiling: { state: 'unavailable', reason: 'private-detail' } },
  });
  await activity;
  assert.match(f.msgs.textContent, /darwin.*arm64.*unavailable/);
  assert.doesNotMatch(f.msgs.textContent, /private-detail/);
  const providers = f.ui.openManagementView('providers');
  await s.reply(s.request('mcp.authStatus'), { servers: [{ serverName: 'docs', state: 'authorized', accessToken: 'private-token' }] });
  await providers;
  assert.match(f.msgs.textContent, /docs.*authorized/);
  assert.doesNotMatch(f.msgs.textContent, /private-token/);
});

test('route exit removes its subscriptions and rejects late replies; canvas is sandboxed', async () => {
  const f = fixture();
  f.ui.connect();
  const s = f.sockets[0];
  await s.reply(await hello(s, [{ name: 'canvas.list', scope: 'operator.read' }], ['canvas.update']), {});
  const canvas = f.ui.openManagementView('canvas');
  const sub = s.request('events.subscribe');
  assert.deepEqual(sub.params.events, ['canvas.update']);
  await s.reply(sub, {});
  const list = s.request('canvas.list');
  await f.ui.openManagementView('access');
  await s.reply(s.request('events.unsubscribe'), {});
  assert.deepEqual(s.request('events.unsubscribe').params.events, ['canvas.update']);
  assert.equal(f.ui.pending(list.id), false);
  await s.reply(list, { canvases: [{ id: 'stale' }] });
  await canvas;
  assert.doesNotMatch(f.msgs.textContent, /stale/);
  const row = new Element();
  f.ui.renderCanvasContent(row, { content_type: 'text/html', data: '<p>preview</p>' });
  assert.equal(row.children[0].attributes.sandbox, '');
  assert.match(row.children[0].srcdoc, /default-src 'none'/);
});
