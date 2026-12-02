import { permissionPicker } from './permission-picker.mjs';

export function editPermissionsButton(grant, account, onSaved) {
  const trigger = document.createElement('button');
  trigger.type = 'button';
  trigger.className = 'quiet-action pp-edit';
  trigger.textContent = 'Edit permissions';
  trigger.setAttribute('aria-label', 'Edit permissions for ' + grant.assistant.name + ' on ' + account.label);
  trigger.addEventListener('click', () => openEditor(trigger, grant, account, onSaved));
  return trigger;
}

function openEditor(trigger, grant, account, onSaved) {
  const query = new URLSearchParams({ app_id: account.app_id, connection_id: account.connection_id });
  const url = '/api/grants/' + encodeURIComponent(grant.id) + '/permissions?' + query;
  const dialog = document.createElement('dialog');
  dialog.className = 'pp-editor';
  dialog.setAttribute('aria-label', 'Edit permissions');
  dialog.innerHTML = `
    <header><h2>Edit permissions</h2><p></p></header>
    <div class="pp-editor-body"></div>
    <footer><p role="status"></p><div>
      <button type="button" data-cancel>Cancel</button>
      <button type="button" data-reload hidden>Reload choices</button>
      <button type="button" data-save disabled>Save changes</button>
    </div></footer>`;
  dialog.querySelector('header p').textContent = grant.assistant.name + ' · ' + account.label;
  const body = dialog.querySelector('.pp-editor-body');
  const status = dialog.querySelector('[role="status"]');
  const save = dialog.querySelector('[data-save]');
  const reload = dialog.querySelector('[data-reload]');
  const cancel = dialog.querySelector('[data-cancel]');
  let picker, previous, saving = false;
  function update() {
    const next = picker.selected();
    const changed = next.length !== previous.length || next.some(id => !previous.includes(id));
    save.disabled = saving || !changed || picker.missing().length > 0;
    status.textContent = changed && !next.length ? 'Saving will remove all access to this account.' : '';
  }
  function errorState(response) {
    save.disabled = true;
    if (picker) picker.field.disabled = true;
    if (response?.status === 401) {
      status.textContent = 'Your session ended. Sign in again to edit permissions.';
    } else if (response?.status === 404) {
      status.textContent = 'This account is no longer part of this authorization.';
    } else {
      reload.hidden = false;
      status.textContent = response?.status === 409
        ? 'Permissions changed elsewhere. Reload the current choices before editing.'
        : 'Couldn’t confirm the current permissions. Reload the choices to try again.';
    }
  }
  async function load() {
    reload.hidden = true;
    save.disabled = true;
    status.textContent = 'Loading permissions…';
    try {
      const response = await fetch(url, { cache: 'no-store', signal: AbortSignal.timeout(12000) });
      if (!dialog.open) return;
      if (!response.ok) return errorState(response);
      const data = await response.json();
      previous = data.permissions;
      picker = permissionPicker({ ...account, ...data }, update, previous);
      body.replaceChildren(picker.field);
      update();
    } catch { errorState(); }
  }
  save.addEventListener('click', async () => {
    if (save.disabled || saving) return;
    const next = picker.selected();
    saving = true;
    save.disabled = cancel.disabled = picker.field.disabled = true;
    status.textContent = 'Saving permissions…';
    let response;
    try {
      response = await fetch(url, {
        method: 'PATCH', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ previous_permissions: previous, permissions: next }),
        signal: AbortSignal.timeout(12000)
      });
    } catch { /* Reload to reconcile an uncertain save. */ }
    saving = false;
    cancel.disabled = false;
    if (!response?.ok) return errorState(response);
    dialog.close();
    await onSaved();
  });
  dialog.addEventListener('cancel', event => { if (saving) event.preventDefault(); });
  cancel.addEventListener('click', () => dialog.close());
  reload.addEventListener('click', load);
  dialog.addEventListener('close', () => { dialog.remove(); trigger.focus(); }, { once: true });
  document.body.append(dialog);
  dialog.showModal();
  load();
}
