  // Each panel declares its wire projection. Never render a raw RPC response:
  // secrets.store.list in particular includes resolved values for env entries.
  const operatorRoutes = {
    activity: ['Activity / logs / debug', ['cron.result', 'task', 'sessions.changed'], [
      ['Gateway status', 'status.get', null, ['version', 'uptime_ms']],
      ['Runtime diagnostics', 'diagnostics.capabilities', null, [
        'process.version', 'process.platform', 'process.arch', 'execution.profile',
        'capabilities.executableMemory.state', 'capabilities.codeGenerationFromStrings.state',
        'capabilities.interpreter.state', 'capabilities.debugger.state', 'capabilities.cpuProfiling.state',
        'capabilities.heapSampling.state', 'capabilities.heapSnapshot.state', 'nativeCompatibility.qualification',
      ]],
      ['Recent logs (snapshot)', 'logs.tail', 'lines', [], { limit: 50 }],
    ]],
    providers: ['Providers / secrets', ['config.updated'], [
      ['Provider status', 'models.authStatus', 'providers', ['provider', 'model', 'configured', 'authenticated', 'authMethod', 'source', 'enabled']],
      ['Stored secret references', 'secrets.store.list', 'entries', ['name', 'kind']],
      ['MCP OAuth status', 'mcp.authStatus', 'servers', ['serverName', 'state']],
    ]],
    plugins: ['Plugins', ['plugin.surface.changed'], [
      ['Installed plugins', 'plugins.list', 'plugins', ['id', 'name', 'enabled', 'loaded', 'version']],
    ]],
    worktrees: ['Worktrees', [], [
      ['Managed worktrees', 'worktrees.list', 'worktrees', ['name', 'branch', 'path', 'ownerKind', 'removedAt']],
    ]],
    canvas: ['Canvas', ['canvas.update'], [
      ['Agent canvases', 'canvas.list', 'canvases', ['id', 'content_type', 'updated_at']],
    ]],
    approvals: ['Approvals', ['exec.approval.requested', 'exec.approval.resolved'], [
      ['Exec approvals', 'approval.list', 'pending', ['id', 'status']],
      ['Plugin approvals (snapshot; use Refresh)', 'plugin.approval.list', 'approvals', ['id', 'status', 'pluginId']],
    ]],
    questions: ['Questions', ['question.requested', 'question.resolved'], [
      ['Questions', 'question.list', 'questions', ['id', 'status', 'prompt']],
    ]],
    devices: ['Devices', ['device.pair.changed'], [
      ['Pending devices', 'device.pair.list', 'pending', ['request_id', 'device_id', 'label']],
      ['Paired devices', 'device.pair.list', 'paired', ['id', 'device_id', 'label']],
    ]],
    search: ['Memory search / status', ['config.updated'], [
      ['Results', 'memory.search', 'results', ['topic', 'text', 'session_id']],
    ]],
    access: ['Connection / access', [], []],
    'skill-workshop': ['Skills library', [], [
      ['Library entries', 'skills.library.list', 'entries', ['skillId', 'slug', 'name', 'revision', 'shared', 'enabled']],
    ]],
    'memory-import': ['Memory import', [], []],
  };
  // These events have other connection-wide consumers.
  const sharedOperatorEvents = new Set(['cron.result', 'config.updated', 'exec.approval.requested', 'exec.approval.resolved', 'question.requested', 'question.resolved', 'task', 'sessions.changed']);
  let operatorView;

  function leaveOperatorView() {
    const old = operatorView;
    operatorView = null;
    if (!old) return;
    old.controller.abort();
    if (old.events.length && connected) callMethod('events.unsubscribe', { events: old.events }).catch(() => {});
  }

  function operatorError(error) {
    const code = error && (error.details && error.details.code || error.code);
    if (code === 'UNSUPPORTED' || code === 'METHOD_NOT_FOUND') return 'Unsupported by this gateway.';
    if (code === 'PERMISSION' || /^METHOD_.*_REQUIRED$/.test(code || '') ||
        /permission|missing scope|forbidden|unauthorized|not authorized/i.test(error && error.message || '')) return 'Permission denied.';
    return connected ? 'Request failed.' : 'Gateway disconnected.';
  }

  function operatorCall(method, params, signal) {
    if (!gatewayMethodAdvertised(method)) return Promise.reject({ code: 'UNSUPPORTED' });
    return callMethod(method, params, signal);
  }

  function operatorFields(record, fields) {
    return fields.flatMap(key => {
      const value = key.split('.').reduce((field, part) => field?.[part], record);
      return ['string', 'number', 'boolean'].includes(typeof value) ? [[key, value]] : [];
    });
  }

  function renderCanvasContent(row, canvas) {
    if (typeof canvas.data !== 'string') return;
    if (String(canvas.content_type || '').split(';')[0].trim().toLowerCase() !== 'text/html') {
      const pre = document.createElement('pre');
      pre.textContent = canvas.data;
      row.appendChild(pre);
      return;
    }
    const frame = document.createElement('iframe');
    frame.title = 'Canvas preview';
    frame.className = 'board-frame';
    frame.setAttribute('sandbox', '');
    frame.referrerPolicy = 'no-referrer';
    frame.srcdoc = `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'">${canvas.data}`;
    row.appendChild(frame);
  }

  function renderOperatorRow(view, row, method, record, fields) {
    if (method === 'logs.tail') { row.textContent = typeof record === 'string' ? record : ''; return; }
    addKV(row, operatorFields(record, fields));
    if (method !== 'canvas.list' || !record || typeof record.id !== 'string') return;
    const button = document.createElement('button');
    button.textContent = 'Preview';
    row.appendChild(button);
    button.addEventListener('click', async () => {
      button.disabled = true;
      try {
        const result = await operatorCall('canvas.get', { id: record.id }, view.controller.signal);
        if (view === operatorView && result && result.canvas) renderCanvasContent(row, result.canvas);
      } catch (error) {
        if (view === operatorView) { row.append(operatorError(error)); button.disabled = false; }
      }
    });
  }

  async function refreshOperatorView(view) {
    if (view !== operatorView) return;
    if (view.loading) { view.dirty = true; return; }
    view.loading = true;
    const replies = new Map();
    await Promise.all(view.panels.map(async ([, method, key, fields, params], index) => {
      const card = view.cards[index];
      if (method === 'memory.search') {
        if (!view.query) { card.textContent = 'Enter a memory search query.'; return; }
        params = { query: view.query, limit: 25 };
      }
      try {
        if (!replies.has(method)) replies.set(method, operatorCall(method, params || {}, view.controller.signal));
        const result = await replies.get(method);
        if (view !== operatorView) return;
        card.textContent = '';
        if (key === null) {
          const rows = operatorFields(result, fields);
          if (rows.length) addKV(card, rows);
          else card.textContent = 'No items';
          return;
        }
        const items = Array.isArray(result) ? result : result && (result[key] || (method === 'approval.list' ? result.approvals || result.items : null));
        addRows(card, Array.isArray(items) ? items : [], (row, record) => renderOperatorRow(view, row, method, record, fields));
      } catch (error) {
        if (view === operatorView) card.textContent = operatorError(error);
      }
    }));
    view.loading = false;
    if (view.dirty) { view.dirty = false; return refreshOperatorView(view); }
  }

  function handleOperatorEvent(event) {
    const view = operatorView;
    if (!view || !connected || !view.wanted.includes(event)) return;
    view.refreshDetails?.();
    if (view.activity) {
      const item = document.createElement('li');
      item.textContent = event;
      view.activity.prepend(item);
      if (view.activity.childElementCount > 50) view.activity.lastElementChild.remove();
    } else refreshOperatorView(view);
  }

  async function showOperatorView(name) {
    const [title, wanted, panels] = operatorRoutes[name];
    const { grid } = beginManagementView(title);
    const controls = addMgmtCard(grid, 'Gateway');
    if (!connected) { controls.append('Gateway disconnected.'); return; }
    if (name === 'access') {
      addKV(controls, [['Protocol', 4], ['State', 'Connected'], ['Granted scopes', [...gatewayScopes].join(', ') || 'None']]);
      return;
    }
    if (!panels.length) { controls.append('Unsupported by this gateway.'); return; }
    const view = operatorView = { wanted, panels, controller: new AbortController(), events: [], cards: [] };
    if (name === 'activity') {
      const activity = addMgmtCard(grid, 'Live activity (events since opening this view)');
      view.activity = document.createElement('ul');
      activity.appendChild(view.activity);
    }
    panels.forEach(([label]) => {
      const body = document.createElement('div');
      body.textContent = 'Loading…';
      addMgmtCard(grid, label).appendChild(body);
      view.cards.push(body);
    });
    if (name === 'search') {
      const status = operatorForm(addMgmtCard(grid, 'Memory status'), 'Check memory status',
        'memory.status', [['agentId', 'Agent ID (optional)']], v => v,
        (host, res) => addKV(host, operatorFields(res, ['agentId', 'providerId', 'status', 'version'])),
        () => view === operatorView, view.controller.signal);
      view.refreshDetails = status.refresh;
      status.refresh();
    }
    if (name === 'plugins') {
      const inspect = operatorForm(addMgmtCard(grid, 'Plugin inspection'), 'Inspect plugin',
        'plugins.inspect', [['pluginId', 'Installed plugin ID', true]], v => v,
        (host, res) => addKV(host, operatorFields(res, [
          'plugin.id', 'plugin.name', 'plugin.installed', 'plugin.enabled', 'plugin.version',
          'source.kind', 'trust.disposition',
        ])), () => view === operatorView, view.controller.signal);
      view.refreshDetails = inspect.refresh;
    }
    if (name === 'skill-workshop') {
      operatorForm(addMgmtCard(grid, 'Read skill revision'), 'Inspect revision', 'skills.library.read',
        [['skillId', 'Skill ID', true], ['revision', 'Revision (optional)']], v => v,
        (host, res) => addKV(host, operatorFields(res.entry || res, ['skillId', 'slug', 'name', 'revision', 'enabled'])),
        () => view === operatorView, view.controller.signal);
    }
    const button = document.createElement('button');
    if (name === 'search') {
      const query = document.createElement('input');
      query.setAttribute('aria-label', 'Memory search query');
      controls.appendChild(query);
      query.addEventListener('keydown', e => { if (e.key === 'Enter') button.click(); });
      button.textContent = 'Search';
      button.addEventListener('click', () => { view.query = query.value.trim(); refreshOperatorView(view); });
    } else {
      button.textContent = 'Refresh';
      button.addEventListener('click', () => refreshOperatorView(view));
    }
    controls.appendChild(button);
    const events = wanted.filter(event => gatewayEventAdvertised(event) && !sharedOperatorEvents.has(event));
    if (events.length) {
      view.events = events;
      try { await callMethod('events.subscribe', { events }, view.controller.signal); }
      catch (error) { if (view === operatorView) controls.append('Live updates unavailable. ' + operatorError(error)); }
    }
    return refreshOperatorView(view);
  }
