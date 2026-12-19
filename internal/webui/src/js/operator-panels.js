  // Each call below has a fixed method, explicit inputs, and a response projector.
  function panelButton(host, label, run) {
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'mini-btn';
    button.textContent = label;
    button.addEventListener('click', run);
    host.appendChild(button);
    return button;
  }

  async function panelCall(method, params, signal) {
    if (!gatewayMethodAdvertised(method)) throw { code: 'UNSUPPORTED' };
    return callMethod(method, params, signal);
  }

  function operatorForm(host, label, method, fields, params, render, current, signal, confirmation) {
    const inputs = fields.map(([key, title, required, tag]) => {
      const input = document.createElement(tag || 'input');
      input.setAttribute('aria-label', title);
      input.placeholder = title;
      host.appendChild(input);
      return [key, input, required];
    });
    const status = document.createElement('div');
    status.setAttribute('role', 'status');
    let last, busy = false, dirty = false;
    async function request(values) {
      if (!current() || busy) return;
      busy = button.disabled = true;
      status.textContent = 'Loading…';
      try {
        const reply = await panelCall(method, values, signal);
        if (!current()) return;
        status.textContent = '';
        render(status, reply || {}, values, request);
      } catch (err) {
        if (current()) status.textContent = operatorError(err);
      } finally {
        busy = button.disabled = false;
        if (dirty) { dirty = false; refresh(); }
      }
    }
    const button = panelButton(host, label, () => {
      if (!current() || busy) return;
      const values = {};
      for (const [key, input, required] of inputs) {
        const value = (input.value || '').trim();
        if (!value && required) { status.textContent = 'Required: ' + input.placeholder; return; }
        if (value) values[key] = value;
      }
      let wire;
      try { wire = params(values); } catch (err) { status.textContent = err.message; return; }
      if (confirmation && !window.confirm(confirmation)) return;
      last = wire;
      return request(wire);
    });
    host.appendChild(status);
    function refresh() {
      if (!current() || (!last && inputs.some(([, , required]) => required))) return;
      if (busy) { dirty = true; return; }
      return request(last || params({}));
    }
    return { refresh, selected: () => last };
  }

  function wireMillis(value) {
    const ms = Number(value);
    if (!/^\d+$/.test(value) || !Number.isSafeInteger(ms)) throw new Error('Enter a timestamp in milliseconds.');
    return ms;
  }

  let cronOperator;
  function showCronOperator(grid, token) {
    const current = () => isViewCurrent('cron', token);
    const history = operatorForm(addMgmtCard(grid, 'Cron run history'), 'Read run history',
      'cron.history', [['id', 'Job ID', true], ['runId', 'Run ID, or enter timestamp'], ['runAtMs', 'Run timestamp (ms)']],
      v => {
        if (!!v.runId === !!v.runAtMs) throw new Error('Enter one run selector.');
        return v.runId ? { id: v.id, runId: v.runId, limit: 50 } : { id: v.id, runAtMs: wireMillis(v.runAtMs), limit: 50 };
      },
      (host, res, values, request) => {
        addRows(host, Array.isArray(res.messages) ? res.messages : [], (row, msg) => {
          addKV(row, operatorFields(msg, ['role', 'timestamp', 'content']));
        });
        if (typeof res.nextCursor === 'string') {
          panelButton(host, 'Next page', () => request({ ...values, cursor: res.nextCursor }));
        }
      }, current);
    cronOperator = { current, history };
    operatorForm(addMgmtCard(grid, 'Acknowledge cron failure'), 'Acknowledge failure',
      'cron.acknowledgeFailure', [['id', 'Job ID', true], ['failedAtMs', 'Exact failure timestamp (ms)', true]],
      v => ({ id: v.id, failedAtMs: wireMillis(v.failedAtMs) }),
      (host, res) => { host.textContent = res.acknowledgedAtMs == null ? 'Failure no longer matches.' : 'Failure acknowledged.'; },
      current, undefined, 'Acknowledge this exact cron failure?');
  }

  // A capability URL is never displayed or used as HTML. Only accept the
  // gateway's same-origin lease path, not arbitrary links from an RPC result.
  function sessionLeasePath(path) {
    return typeof path === 'string' && /^\/__metiq__\/session-files\/[0-9a-f]{64}$/.test(path) ? path : null;
  }

  let chatOperator;
  function resetChatOperator() {
    const old = chatOperator;
    chatOperator = null;
    if (!old) return;
    old.release?.();
    old.controller.abort();
    $('chat-operator-body').textContent = '';
  }

  function mountChatOperator(sid) {
    const details = $('chat-operator');
    if (chatOperator?.sid === sid || !details.open || !connected) return;
    resetChatOperator();
    const host = $('chat-operator-body');
    const state = chatOperator = { sid, controller: new AbortController() };
    const signal = state.controller.signal;
    const current = () => chatOperator === state && mainView === 'chat' && sessionID === sid && connected;
    const card = label => addMgmtCard(host, label);
    const file = card('Session files');
    const fileFields = [['path', 'Workspace-relative file path', true], ['messageEntryId', 'Message entry ID (optional)']];
    const ref = v => ({ sessionKey: sid, ...v });
    operatorForm(file, 'Stat file', 'sessions.files.stat', fileFields,
      v => ({ sessionKey: sid, files: [v] }), (node, res) => {
        addRows(node, Array.isArray(res.files) ? res.files : [], (row, item) =>
          addKV(row, operatorFields(item, ['path', 'status', 'sizeBytes', 'mimeType'])));
      }, current, signal);
    operatorForm(file, 'Download file', 'sessions.files.download', fileFields, ref, (node, res) => {
      const path = sessionLeasePath(res.url);
      if (!path) { node.textContent = 'Download unavailable.'; return; }
      const link = document.createElement('a');
      link.href = path;
      link.download = '';
      link.referrerPolicy = 'no-referrer';
      link.textContent = 'Save authorized file';
      node.appendChild(link);
    }, current, signal);
    operatorForm(file, 'Preview supplied static HTML', 'sessions.files.preview',
      [...fileFields, ['html', 'Static HTML source for this path', true, 'textarea']],
      v => {
        state.release?.();
        return { ...ref(v), allowScripts: false };
      }, (node, res, { sessionKey, path, messageEntryId }) => {
        const src = sessionLeasePath(res.sandboxPath);
        if (res.status !== 'ready' || !src || typeof res.previewId !== 'string') {
          node.textContent = 'Static preview unavailable.';
          return;
        }
        const frame = document.createElement('iframe');
        frame.title = 'Static session file preview';
        frame.setAttribute('sandbox', '');
        frame.referrerPolicy = 'no-referrer';
        frame.src = src;
        node.appendChild(frame);
        state.release = () => {
          state.release = null;
          frame.remove();
          panelCall('sessions.files.preview.release', { sessionKey, path, messageEntryId, previewId: res.previewId }).catch(() => {});
        };
        panelButton(node, 'Close preview', () => { state.release?.(); node.textContent = 'Preview closed.'; });
      }, current, signal);

    const reactions = card('Session reactions');
    state.reactions = operatorForm(reactions, 'Refresh reactions', 'session.reactions.list', [],
      () => ({ sessionKey: sid }), (node, res) => {
        const rows = Object.entries(res.reactions || {}).flatMap(([messageId, items]) =>
          Array.isArray(items) ? items.map(item => ({ messageId, emoji: item?.emoji, count: item?.count })) : []);
        addRows(node, rows, (row, item) => addKV(row, operatorFields(item, ['messageId', 'emoji', 'count'])));
      }, current, signal);
    for (const remove of [false, true]) {
      operatorForm(reactions, remove ? 'Remove reaction' : 'Set reaction', 'session.reactions.set',
        [['messageId', 'Message ID', true], ['emoji', 'Emoji', true]],
        v => ({ sessionKey: sid, ...v, remove }),
        (node, res) => { node.textContent = 'Reaction updated.'; state.reactions.refresh(); }, current, signal);
    }

    const pending = card('My retired inputs');
    state.pending = operatorForm(pending, 'Refresh retired inputs', 'chat.pendingInputs.own', [],
      () => ({ sessionKey: sid }), (node, res, values, request) => {
        addRows(node, Array.isArray(res.pendingInputs?.items) ? res.pendingInputs.items : [], (row, item) => {
          addKV(row, operatorFields(item, ['id', 'acceptedAt', 'state']));
          if (typeof item.id !== 'string' || typeof res.sessionId !== 'string') return;
          panelButton(row, 'Recover into composer', async () => {
            if (!current()) return;
            try {
              const reply = await panelCall('chat.pendingInputs.own', { sessionKey: sid, inputId: item.id }, signal);
              if (current() && typeof reply?.text === 'string') {
                if (input.value && !window.confirm('Replace the current draft?')) return;
                input.value = reply.text;
                updateComposerState();
              }
            } catch (err) { if (current()) row.append(operatorError(err)); }
          });
          panelButton(row, 'Dismiss input', async () => {
            if (!current() || !window.confirm('Permanently dismiss this retired input?')) return;
            try {
              await panelCall('chat.pendingInputs.dismiss', { sessionKey: sid, sessionId: res.sessionId, inputIds: [item.id] }, signal);
              if (current()) state.pending.refresh();
            } catch (err) { if (current()) row.append(operatorError(err)); }
          });
        });
        if (Number.isSafeInteger(res.pendingInputs?.nextBefore)) {
          panelButton(node, 'Older inputs', () => request({ ...values, before: res.pendingInputs.nextBefore }));
        }
      }, current, signal);

    const steering = card('Active run steering');
    let target;
    state.steering = operatorForm(steering, 'Find active run', 'sessions.steerTarget', [],
      () => ({ sessionKey: sid }), (node, res) => {
        target = res.target;
        if (!target?.sessionId || !target.runId) { node.textContent = 'No active target.'; return; }
        addKV(node, operatorFields(target, ['runId']));
      }, current, signal);
    operatorForm(steering, 'Steer this run', 'sessions.steerActive', [['message', 'Steering message', true]],
      v => {
        if (!target?.sessionId || !target.runId) throw new Error('Find the active run first.');
        return { sessionKey: sid, sessionId: target.sessionId, runId: target.runId, idempotencyKey: crypto.randomUUID(), ...v };
      }, (node, res, values) => {
        node.textContent = res.status === 'accepted' ? 'Steering accepted.' : 'Steering rejected.';
        if (res.status === 'accepted' && res.inputId === values.idempotencyKey) {
          panelButton(node, 'Request immediate admission', async () => {
            if (!current()) return;
            try {
              const reply = await panelCall('chat.steerNow', {
                sessionKey: sid, sessionId: values.sessionId, runId: res.inputId,
              }, signal);
              if (current()) {
                const statuses = { settled: 'Input already settled.', interrupted: 'Active tools interrupted.',
                  idle: 'No active tool batch to interrupt.', blocked: 'Active tools cannot be interrupted.',
                  unavailable: 'Immediate steering unavailable.' };
                node.textContent = Object.hasOwn(statuses, reply?.status) ? statuses[reply.status] : 'Admission status unavailable.';
              }
            } catch (err) { if (current()) node.append(operatorError(err)); }
          });
        }
      }, current, signal);
    state.invalidateTarget = () => { target = null; };
    state.reactions.refresh();
    state.pending.refresh();
  }

  $('chat-operator').addEventListener('toggle', () => {
    if ($('chat-operator').open && mainView === 'chat' && sessionID) mountChatOperator(sessionID);
    else resetChatOperator();
  });

  function handleParityOperatorEvent(event, payload) {
    if (event === 'cron.result' && cronOperator?.current() && payload?.job_id === cronOperator.history.selected()?.id) {
      cronOperator.history.refresh();
    }
    const view = chatOperator;
    if (!view || mainView !== 'chat' || sessionID !== view.sid || payload?.sessionKey !== view.sid) return;
    if (event === 'session.reaction') view.reactions.refresh();
    if (event === 'chat' && ['final', 'error', 'aborted'].includes(payload.state)) {
      view.invalidateTarget();
      view.pending.refresh();
    }
  }
