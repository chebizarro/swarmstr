const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const { runInNewContext } = require('node:vm');

class Element {
  children = [];
  tag = '';
  attributes = {};
  handlers = {};
  text = '';
  set textContent(value) { this.text = value; this.children = []; }
  get textContent() { return this.text + this.children.map(child => child.textContent ?? child).join(''); }
  set innerHTML(value) { this.textContent = value; }
  appendChild(child) { this.children.push(child); if (child instanceof Element) child.parent = this; }
  append(...children) { children.forEach(child => this.appendChild(child)); }
  remove() { this.parent.children = this.parent.children.filter(child => child !== this); }
  setAttribute(key, value) { this.attributes[key] = value; }
  addEventListener(key, handler) { this.handlers[key] = handler; }
}

function fixture(session = null) {
  const timers = [], sockets = [], dom = new Map(), chunks = [];
  const document = {
    createElement: tag => Object.assign(new Element(), { tag }), querySelectorAll: () => [],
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
    setTimeout: (fn, delay) => timers.push({ fn, delay }),
    window: { confirm: () => true }, crypto: { randomUUID: () => 'fixture-uuid' }, chunks };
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
  runInNewContext(['state', 'chat', 'operator-panels', 'operator-views', 'views', 'gateway-client', 'sidebar'].map(read).join('\n') + stubs + '\n})();', context);
  return { ui: context.ui, chunks, sockets, timers, msgs: dom.get('messages'), byID: document.getElementById };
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
  assert.deepEqual(subscription.params.events, ['chat', ...['cron.result', 'session.reaction'].filter(name => events.includes(name))]);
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

function descendants(root) {
  return [root, ...root.children.filter(child => child instanceof Element).flatMap(descendants)];
}
function enter(root, label, value, occurrence = 0) {
  const input = descendants(root).filter(el => el.attributes['aria-label'] === label)[occurrence];
  assert.ok(input, label);
  input.value = value;
}
function click(root, label) {
  const button = descendants(root).find(el => el.tag === 'button' && el.textContent === label);
  assert.ok(button, label);
  return button.handlers.click();
}
const method = (name, scope = 'operator.read') => ({ name, scope });
const denial = { details: { code: 'METHOD_SCOPE_REQUIRED' }, message: 'private-denial-detail' };

test('cron history pages an exact run, consumes matching cron events and acknowledges only an exact failure', async () => {
  const f = fixture();
  f.ui.connect();
  const s = f.sockets[0];
  await s.reply(await hello(s, [method('cron.history'), method('cron.acknowledgeFailure')], ['cron.result']), {});
  const route = f.ui.openManagementView('cron');
  for (const name of ['cron.list', 'cron.runs']) await s.reply(s.request(name), {});
  await route;
  enter(f.msgs, 'Job ID', 'job');
  enter(f.msgs, 'Run ID, or enter timestamp', 'run');
  const load = click(f.msgs, 'Read run history');
  const first = s.request('cron.history');
  assert.deepEqual(first.params, { id: 'job', runId: 'run', limit: 50 });
  await s.reply(first, { messages: [{ role: 'assistant', content: 'authorized transcript' }], nextCursor: 'page2' });
  await load;
  assert.match(f.msgs.textContent, /authorized transcript/);
  const more = click(f.msgs, 'Next page');
  assert.equal(s.request('cron.history').params.cursor, 'page2');
  await s.reply(s.request('cron.history'), denial, false);
  await more;
  assert.match(f.msgs.textContent, /Permission denied/);
  assert.doesNotMatch(f.msgs.textContent, /private-denial-detail/);
  const count = s.requests.length;
  await s.event('cron.result', { job_id: 'other' });
  assert.equal(s.requests.length, count);
  await s.event('cron.result', { job_id: 'job' });
  assert.equal(s.requests.length, count + 1);
  await s.reply(s.request('cron.history'), { messages: [] });
  enter(f.msgs, 'Job ID', 'job', 1);
  enter(f.msgs, 'Exact failure timestamp (ms)', '123', 0);
  const ack = click(f.msgs, 'Acknowledge failure');
  assert.deepEqual(s.request('cron.acknowledgeFailure').params, { id: 'job', failedAtMs: 123 });
  await s.reply(s.request('cron.acknowledgeFailure'), { acknowledgedAtMs: 124 });
  await ack;
  assert.match(f.msgs.textContent, /Failure acknowledged/);
  assert.equal(f.timers.length, 0);
});

test('memory status, library and plugin inspection project safe fields and render permission denials', async () => {
  const f = fixture();
  f.ui.connect();
  const s = f.sockets[0];
  await s.reply(await hello(s, ['memory.status', 'skills.library.list', 'skills.library.read', 'plugins.inspect'].map(name => method(name))), {});
  await f.ui.openManagementView('search');
  await s.reply(s.request('memory.status'), { providerId: 'local', status: 'ready', token: 'private-token' });
  assert.match(f.msgs.textContent, /local.*ready/);
  assert.doesNotMatch(f.msgs.textContent, /private-token/);
  enter(f.msgs, 'Agent ID (optional)', 'worker');
  const status = click(f.msgs, 'Check memory status');
  assert.deepEqual(s.request('memory.status').params, { agentId: 'worker' });
  await s.reply(s.request('memory.status'), denial, false);
  await status;
  assert.match(f.msgs.textContent, /Permission denied/);

  const library = f.ui.openManagementView('skill-workshop');
  await s.reply(s.request('skills.library.list'), { entries: [{ skillId: 'skill', slug: 'daily', files: 'private-files' }] });
  await library;
  assert.match(f.msgs.textContent, /skill.*daily/);
  enter(f.msgs, 'Skill ID', 'skill');
  const read = click(f.msgs, 'Inspect revision');
  assert.deepEqual(s.request('skills.library.read').params, { skillId: 'skill' });
  await s.reply(s.request('skills.library.read'), denial, false);
  await read;
  assert.match(f.msgs.textContent, /Permission denied/);
  assert.doesNotMatch(f.msgs.textContent, /private-files|private-denial-detail/);

  await f.ui.openManagementView('plugins');
  enter(f.msgs, 'Installed plugin ID', 'installed');
  const inspect = click(f.msgs, 'Inspect plugin');
  assert.deepEqual(s.request('plugins.inspect').params, { pluginId: 'installed' });
  await s.reply(s.request('plugins.inspect'), { plugin: { id: 'installed' }, trust: { disposition: 'clean' }, config: 'private-config' });
  await inspect;
  assert.match(f.msgs.textContent, /installed.*clean/);
  const denied = click(f.msgs, 'Inspect plugin');
  await s.reply(s.request('plugins.inspect'), denial, false);
  await denied;
  assert.match(f.msgs.textContent, /Permission denied/);
  assert.doesNotMatch(f.msgs.textContent, /private-config|private-denial-detail/);
});

async function openChatPanel(methods, events = [], scopes = ['operator.read']) {
  const f = fixture('s');
  f.ui.connect();
  const s = f.sockets[0];
  await s.reply(await hello(s, methods, events, scopes), {});
  f.byID('chat-operator').open = true;
  f.byID('chat-operator').handlers.toggle();
  await s.reply(s.request('chat.history'), {});
  return { f, s, host: f.byID('chat-operator-body') };
}

test('session file panel uses only safe leases, releases previews and sanitizes denials', async () => {
  const { f, s, host } = await openChatPanel(['stat', 'download', 'preview', 'preview.release'].map(name => method('sessions.files.' + name)));
  enter(host, 'Workspace-relative file path', 'page.html');
  const stat = click(host, 'Stat file');
  assert.deepEqual(s.request('sessions.files.stat').params, { sessionKey: 's', files: [{ path: 'page.html' }] });
  await s.reply(s.request('sessions.files.stat'), { files: [{ path: 'page.html', status: 'file', content: 'private-file' }] });
  await stat;
  assert.match(host.textContent, /pathpage.htmlstatusfile/);
  enter(host, 'Workspace-relative file path', 'page.html', 1);
  const downloaded = click(host, 'Download file');
  const path = '/__metiq__/session-files/' + 'a'.repeat(64);
  await s.reply(s.request('sessions.files.download'), { url: path, content: 'private-file' });
  await downloaded;
  assert.equal(descendants(host).find(el => el.tag === 'a').href, path);
  enter(host, 'Workspace-relative file path', 'page.html', 2);
  enter(host, 'Static HTML source for this path', '<p>supplied</p>');
  const preview = click(host, 'Preview supplied static HTML');
  assert.deepEqual(s.request('sessions.files.preview').params, { sessionKey: 's', path: 'page.html', html: '<p>supplied</p>', allowScripts: false });
  await s.reply(s.request('sessions.files.preview'), { status: 'ready', previewId: 'lease', sandboxPath: path, html: 'private-file' });
  await preview;
  const iframe = descendants(host).find(el => el.tag === 'iframe');
  assert.equal(iframe.src, path);
  assert.equal(iframe.attributes.sandbox, '');
  assert.equal(iframe.srcdoc, undefined);
  click(host, 'Close preview');
  assert.deepEqual(s.request('sessions.files.preview.release').params, { sessionKey: 's', path: 'page.html', previewId: 'lease' });
  await s.reply(s.request('sessions.files.preview.release'), {});
  const bad = click(host, 'Download file');
  await s.reply(s.request('sessions.files.download'), { url: 'https://other.invalid/secret' });
  await bad;
  assert.ok(!descendants(host).some(el => el.tag === 'a'));
  const denied = click(host, 'Download file');
  await s.reply(s.request('sessions.files.download'), denial, false);
  await denied;
  assert.match(host.textContent, /Permission denied/);
  assert.doesNotMatch(host.textContent, /private-file|private-denial-detail/);
  assert.equal(f.timers.length, 0);
});

test('session reactions and pending-input controls refresh only from matching events and user actions', async () => {
  const { f, s, host } = await openChatPanel([
    method('session.reactions.list'), method('session.reactions.set', 'operator.write'),
    method('chat.pendingInputs.own', 'operator.sessions.read'), method('chat.pendingInputs.dismiss', 'operator.write'),
    method('sessions.steerTarget', 'operator.write'), method('sessions.steerActive', 'operator.write'),
    method('chat.steerNow', 'operator.write'),
  ], ['session.reaction'], ['operator.read', 'operator.write']);
  const reacts = s.request('session.reactions.list');
  assert.deepEqual(reacts.params, { sessionKey: 's' });
  await s.reply(reacts, { reactions: { msg: [{ emoji: '👍', count: 2, identities: ['private-actor'] }] } });
  assert.match(host.textContent, /msg.*👍.*2/);
  await s.reply(s.request('chat.pendingInputs.own'), { sessionId: 'physical', pendingInputs: { items: [{ id: 'retired', state: 'cancelled', message: { content: 'private-draft' } }] } });
  assert.match(host.textContent, /retired.*cancelled/);
  assert.doesNotMatch(host.textContent, /private-actor|private-draft/);
  await s.event('session.reaction', { sessionKey: 'other' });
  assert.equal(s.request('session.reactions.list').id, reacts.id);
  await s.event('session.reaction', { sessionKey: 's' });
  assert.notEqual(s.request('session.reactions.list').id, reacts.id);
  await s.reply(s.request('session.reactions.list'), denial, false);
  assert.match(host.textContent, /Permission denied/);
  enter(host, 'Message ID', 'msg');
  enter(host, 'Emoji', '👍');
  const reaction = click(host, 'Set reaction');
  assert.deepEqual(s.request('session.reactions.set').params, { sessionKey: 's', messageId: 'msg', emoji: '👍', remove: false });
  await s.reply(s.request('session.reactions.set'), {});
  await reaction;
  await s.reply(s.request('session.reactions.list'), { reactions: {} });

  const recover = click(host, 'Recover into composer');
  assert.deepEqual(s.request('chat.pendingInputs.own').params, { sessionKey: 's', inputId: 'retired' });
  await s.reply(s.request('chat.pendingInputs.own'), { text: 'recovered draft' });
  await recover;
  assert.equal(f.byID('input').value, 'recovered draft');
  const dismiss = click(host, 'Dismiss input');
  assert.deepEqual(s.request('chat.pendingInputs.dismiss').params, { sessionKey: 's', sessionId: 'physical', inputIds: ['retired'] });
  await s.reply(s.request('chat.pendingInputs.dismiss'), denial, false);
  await dismiss;
  assert.match(host.textContent, /Permission denied/);
  assert.doesNotMatch(host.textContent, /private-denial-detail/);

  const find = click(host, 'Find active run');
  await s.reply(s.request('sessions.steerTarget'), { target: { sessionId: 'physical', runId: 'active' } });
  await find;
  enter(host, 'Steering message', 'direction');
  const steer = click(host, 'Steer this run');
  assert.deepEqual(s.request('sessions.steerActive').params, { sessionKey: 's', sessionId: 'physical', runId: 'active', idempotencyKey: 'fixture-uuid', message: 'direction' });
  await s.reply(s.request('sessions.steerActive'), { status: 'accepted', inputId: 'fixture-uuid' });
  await steer;
  const now = click(host, 'Request immediate admission');
  assert.deepEqual(s.request('chat.steerNow').params, { sessionKey: 's', sessionId: 'physical', runId: 'fixture-uuid' });
  await s.reply(s.request('chat.steerNow'), { status: 'settled' });
  await now;
  assert.match(host.textContent, /Input already settled/);
  const denied = click(host, 'Find active run');
  await s.reply(s.request('sessions.steerTarget'), denial, false);
  await denied;
  assert.match(host.textContent, /Permission denied/);
  assert.equal(f.timers.length, 0);
});
