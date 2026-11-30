import qrcode from './qrcode.mjs';

const el = (id) => document.getElementById(id);
const message = (text) => {
  el('notice').textContent = text;
};
const endpoint = location.origin + '/mcp';
el('endpoint').textContent = endpoint;
const oauthRequest = new URLSearchParams(location.search).get('request');
const consenting = location.pathname === '/consent' && /^[a-f0-9]{64}$/.test(oauthRequest || '');
let attempt = null;
let timer;

async function api(path, method = 'GET', data) {
  const r = await fetch(path, {
    method,
    cache: 'no-store',
    headers: data ? { 'Content-Type': 'application/json' } : {},
    body: data ? JSON.stringify(data) : undefined,
  });
  if (r.status === 204) return null;
  if (!r.ok) {
    if (r.status === 401) {
      attempt = null;
      clearTimeout(timer);
      show('login');
    }
    const details = await r.json().catch(() => ({}));
    if (details.error === 'check_linked_devices')
      throw Error('Open Linked devices on your phone and remove the device to finish unlinking.');
    throw Error(
      r.status === 403
        ? 'Access denied. Check your operator key or permissions.'
        : 'Request failed (' + r.status + '). Refresh and try again.',
    );
  }
  return r.json();
}

function show(id) {
  for (const section of ['login', 'workspace', 'consent']) el(section).hidden = section !== id;
  el('logout').hidden = id === 'login';
}

function on(id, event, action) {
  el(id).addEventListener(event, async (e) => {
    e.preventDefault();
    const control = e.submitter || e.currentTarget;
    control.disabled = true;
    try {
      message('');
      await action();
    } catch (error) {
      message(error.message);
    } finally {
      control.disabled = false;
    }
  });
}

function item(parent, text, action, handler) {
  const row = document.createElement('li');
  row.append(document.createTextNode(text));
  if (action) {
    const button = document.createElement('button');
    button.textContent = action;
    button.onclick = async () => {
      if (!confirm(action + '? ' + text)) return;
      button.disabled = true;
      try {
        await handler();
        await workspace();
      } catch (error) {
        message(error.message);
        button.disabled = false;
      }
    };
    row.append(button);
  }
  parent.append(row);
}

async function renderAttempt(data) {
  clearTimeout(timer);
  attempt = data?.status === 'pending' ? data.attempt_id : null;
  el('pending').hidden = !attempt;
  el('pair').hidden = Boolean(attempt);
  if (!attempt) {
    el('qr').removeAttribute('src');
    if (data) {
      message('Pairing ' + data.status + '.');
      await workspace();
    }
    return;
  }
  const qr = qrcode(0, 'M');
  qr.addData(data.challenge.payload);
  qr.make();
  el('qr').src = qr.createDataURL(4, 16);
  const id = attempt;
  timer = setTimeout(async () => {
    try {
      const next = await api('/manage/pairings/' + id);
      if (attempt === id) await renderAttempt(next);
    } catch (error) {
      message(error.message);
    }
  }, 2000);
}

async function workspace() {
  show('workspace');
  const [accounts, grants, pending] = await Promise.all([
    api('/manage/connections'),
    api('/api/grants'),
    api('/manage/pairings/current'),
  ]);
  el('accounts').replaceChildren();
  el('grants').replaceChildren();
  for (const row of accounts.connections)
    item(el('accounts'), row.label + ' · ' + row.status, 'Unlink', () =>
      api('/manage/connections/' + encodeURIComponent(row.connection_id), 'DELETE'),
    );
  if (!accounts.connections.length) item(el('accounts'), 'No linked accounts.');
  for (const grant of grants.grants) {
    const names = grant.connections.map((c) => c.label + ' (' + c.permissions.join(', ') + ')');
    item(el('grants'), grant.assistant.name + ' · ' + names.join(', '), 'Revoke access', () =>
      api('/api/grants/' + encodeURIComponent(grant.id), 'DELETE'),
    );
  }
  if (!grants.grants.length) item(el('grants'), 'No assistant has access.');
  await renderAttempt(pending);
}

async function consent() {
  const data = await api('/api/consent?request=' + oauthRequest);
  show('consent');
  el('consent-title').textContent = 'Share accounts with ' + data.assistant.name;
  const holder = el('choices');
  holder.replaceChildren();
  for (const account of data.accounts) {
    const group = document.createElement('fieldset');
    const permissions = account.capabilities ?? (account.app_id === 'whatsapp' ? data.capabilities : []) ?? [];
    group.disabled = account.status === 'needs_pairing' || !permissions.length;
    group.dataset.app = account.app_id;
    group.dataset.connection = account.connection_id;
    const title = document.createElement('legend');
    title.textContent = account.status === 'needs_pairing' ? account.label + ' · Reconnect this account' : account.label;
    group.append(title);
    for (const permission of permissions) {
      const label = document.createElement('label');
      const input = document.createElement('input');
      input.type = 'checkbox';
      input.value = permission.id;
      label.append(
        input,
        document.createTextNode(' ' + permission.label + ' — ' + permission.description + (permission.requires?.length ? ' Also select ' + permission.requires.map(id => permissions.find(cap => cap.id === id).label).join(', ') + '.' : '')),
      );
      group.append(label);
    }
    if (!group.disabled && permissions.length > 1) {
      const selectAll = document.createElement('button');
      selectAll.type = 'button';
      selectAll.textContent = 'Select all available actions';
      selectAll.onclick = () => {
        for (const input of group.querySelectorAll('input')) input.checked = true;
      };
      title.after(selectAll);
    }
    holder.append(group);
  }
  if (!holder.querySelector('fieldset:not(:disabled)'))
    message('Link a supported account on the home page, then restart authorization in your assistant.');
}

async function decide(decision) {
  const connections = [];
  if (decision === 'allow') {
    for (const group of el('choices').querySelectorAll('fieldset:not(:disabled)')) {
      const permissions = [...group.querySelectorAll('input:checked')].map((input) => input.value);
      if (permissions.length)
        connections.push({
          app_id: group.dataset.app,
          connection_id: group.dataset.connection,
          permissions,
        });
    }
    if (!connections.length) throw Error('Select at least one account and permission to approve.');
  }
  const result = await api('/api/consent', 'POST', {
    request: oauthRequest,
    decision,
    connections,
  });
  location.assign(result.redirect);
}

async function start() {
  const response = await fetch('/owner/session', { cache: 'no-store' });
  if (response.status === 401) return show('login');
  if (!response.ok) throw Error('Unable to check your session.');
  if (consenting) return consent();
  return workspace();
}

on('login-form', 'submit', async () => {
  await api('/owner/sign-in', 'POST', { key: el('key').value });
  el('key').value = '';
  await start();
});
on('logout', 'click', async () => {
  await api('/owner/sign-out', 'POST');
  location.replace('/');
});
on('pair', 'submit', async () =>
  renderAttempt(await api('/manage/pairings', 'POST', { label: el('label').value })),
);
on('cancel', 'click', async () => {
  const id = attempt;
  attempt = null;
  clearTimeout(timer);
  await api('/manage/pairings/' + id, 'DELETE');
  await workspace();
});
on('consent-form', 'submit', () => decide('allow'));
on('deny', 'click', () => decide('deny'));
start().catch((error) => message(error.message));
