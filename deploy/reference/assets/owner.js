import { permissionPicker } from './permission-picker.mjs';
import { editPermissionsButton } from './grant-editor.mjs';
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

function item(parent, text, action, handler, secondAction, secondHandler) {
  const row = document.createElement('li');
  row.append(document.createTextNode(text));
  for (const [name, run] of [[action, handler], [secondAction, secondHandler]]) {
    if (!name) continue;
    const button = document.createElement('button');
    button.textContent = name;
    button.onclick = async () => {
      if (!confirm(name + '? ' + text)) return;
      button.disabled = true;
      try {
        await run();
        await workspace();
      } catch (error) {
        message(error.message);
        button.disabled = false;
      }
    };
    row.append(button);
  }
  parent.append(row);
  return row;
}

function historyLabel(history) {
  if (!history) return 'Pairing history setting unavailable';
  if (!history.catalogue) return 'Pairing history off';
  return history.text_days ? 'Chat list and ' + history.text_days + ' days of text' : 'Chat list only';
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
  el('pair-history').textContent = historyLabel(data.history);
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
  for (const row of accounts.connections) {
    const accountPath = '/manage/connections/' + encodeURIComponent(row.connection_id);
    item(el('accounts'), row.label + ' · ' + row.status + ' · ' + historyLabel(row.history),
      'Unlink', () => api(accountPath, 'DELETE'),
      row.history?.catalogue && 'Turn off and erase pairing history', () => api(accountPath + '/history', 'DELETE'));
  }
  if (!accounts.connections.length) item(el('accounts'), 'No linked accounts.');
  for (const grant of grants.grants) {
    const row = item(el('grants'), grant.assistant.name, 'Revoke access', () =>
      api('/api/grants/' + encodeURIComponent(grant.id), 'DELETE'));
    const list = document.createElement('ul');
    for (const account of grant.connections) {
      const current = item(list, account.label + ' · ' + (account.permissions.join(', ') || 'No permissions'));
      current.append(editPermissionsButton(grant, account, async () => {
        await workspace();
        message('Permissions saved.');
      }));
    }
    row.append(list);
  }
  if (!grants.grants.length) item(el('grants'), 'No assistant has access.');
  await renderAttempt(pending);
}

let pickers = [];
function selectedAccounts() {
  return pickers.map(({ account, picker }) => ({
    app_id: account.app_id, connection_id: account.connection_id, permissions: picker.selected()
  })).filter(account => account.permissions.length);
}
function updateApproval() {
  el('approve').disabled = !selectedAccounts().length || pickers.some(({picker}) => picker.missing().length);
}

async function consent() {
  const data = await api('/api/consent?request=' + oauthRequest);
  show('consent');
  el('consent-title').textContent = 'Share accounts with ' + data.assistant.name;
  const holder = el('choices');
  holder.replaceChildren();
  pickers = data.accounts.map(account => {
    const picker = permissionPicker({ ...account, capabilities: account.capabilities ?? data.capabilities }, updateApproval);
    holder.append(picker.field);
    return { account, picker };
  });
  updateApproval();
  if (!holder.querySelector('fieldset:not(:disabled)'))
    message('Link a supported account on the home page, then restart authorization in your assistant.');
}

async function decide(decision) {
  const connections = decision === 'allow' ? selectedAccounts() : [];
  if (decision === 'allow' && (!connections.length || pickers.some(({picker}) => picker.missing().length))) return;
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
function updateHistoryWindow() {
  const includeText = el('history-choice').value === 'text';
  el('history-window').hidden = !includeText;
  el('history-days').disabled = !includeText;
  if (!includeText) el('history-days').value = '30';
}
el('history-choice').addEventListener('change', updateHistoryWindow);
updateHistoryWindow();
on('pair', 'submit', async () => {
  const choice = el('history-choice').value;
  const history = { catalogue: choice !== 'off', text_days: choice === 'text' ? Number(el('history-days').value) : 0 };
  const pairing = await api('/manage/pairings', 'POST', { label: el('label').value, history });
  el('history-choice').value = 'off';
  updateHistoryWindow();
  await renderAttempt(pairing);
});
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
