// The picker uses grouping metadata from the connector. Only leaf permission IDs reach the grant.
function element(tag, className, text) {
  const node = document.createElement(tag);
  node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function button(text, action) {
  const control = element('button', 'pp-command', text);
  control.type = 'button';
  control.addEventListener('click', action);
  return control;
}

let nextPanel = 0;

export function permissionPicker(account, onChange, initial = []) {
  const capabilities = account.capabilities ?? [];
  const chosen = new Set(capabilities.filter(cap => initial.includes(cap.id)).map(cap => cap.id));
  const field = element('fieldset', 'pp-account');
  field.disabled = account.status === 'needs_pairing' || !capabilities.length;
  const legend = element('legend', 'pp-legend');
  legend.append(element('strong', '', account.label), ' ', element('span', 'pp-provider', account.app_label || (account.app_id === 'whatsapp' ? 'WhatsApp' : account.app_id)));
  field.append(legend);
  const selected = () => field.disabled ? [] : capabilities.filter(cap => chosen.has(cap.id)).map(cap => cap.id);
  const byId = new Map(capabilities.map(cap => [cap.id, cap]));
  const missing = () => [...new Set(capabilities.filter(cap => chosen.has(cap.id)).flatMap(cap => cap.requires ?? []))].filter(id => !chosen.has(id));
  if (field.disabled) {
    field.append(element('p', 'pp-summary', account.status === 'needs_pairing' ? 'Pair this account to share it.' : 'No actions are available for this account.'));
    return { field, selected, missing };
  }

  const categories = new Map();
  for (const cap of capabilities) {
    const name = cap.group || 'Other permissions';
    if (!categories.has(name)) categories.set(name, []);
    categories.get(name).push(cap);
  }
  const count = element('span', 'pp-summary');
  count.setAttribute('role', 'status');
  const actions = element('div', 'pp-commands');
  const top = element('div', 'pp-toolbar');
  top.append(count, actions);
  field.append(top);
  let clearedNotice = '';
  function change(ids, enabled) {
    clearedNotice = '';
    if (enabled) {
      for (const id of ids) chosen.add(id);
    } else {
      const removed = new Set(ids);
      for (const id of ids) chosen.delete(id);
      const affected = [];
      let previous;
      do {
        previous = removed.size;
        for (const cap of capabilities) {
          if (chosen.has(cap.id) && cap.requires?.some(id => removed.has(id))) {
            chosen.delete(cap.id);
            removed.add(cap.id);
            affected.push(cap.label);
          }
        }
      } while (removed.size > previous);
      if (affected.length) clearedNotice = 'Also cleared ' + affected.length + ' dependent permission' + (affected.length === 1 ? '.' : 's.');
    }
    refresh();
  }

  function preset(ids) {
    clearedNotice = '';
    chosen.clear();
    for (const id of ids) if (byId.has(id)) chosen.add(id);
    refresh();
  }
  const reads = (account.read_only_permissions ?? []).filter(id => byId.has(id));
  if (reads.length && reads.length < capabilities.length) actions.append(button('Read only', () => preset(reads)));
  const selectAll = button('Select all', () => preset(byId.keys()));
  const clear = button('Clear', () => preset([]));
  actions.append(selectAll, clear);

  const views = [];
  for (const [name, members] of categories) {
    const section = element('div', 'pp-group');
    const header = element('div', 'pp-row');
    const hit = element('label', 'pp-check-hit');
    const master = element('input', 'pp-check');
    master.type = 'checkbox';
    master.setAttribute('aria-label', 'Select all in ' + name);
    hit.append(master);
    const toggle = element('button', 'pp-disclosure');
    toggle.type = 'button';
    const title = element('span', 'pp-title', name);
    const tally = element('span', 'pp-tally');
    toggle.append(title, tally, element('span', 'pp-chevron'));
    header.append(hit, toggle);
    const panel = element('div', 'pp-items');
    panel.id = 'pp-items-' + (++nextPanel);
    panel.hidden = capabilities.length > 5;
    toggle.setAttribute('aria-controls', panel.id);
    toggle.setAttribute('aria-expanded', String(!panel.hidden));
    toggle.addEventListener('click', () => {
      panel.hidden = !panel.hidden;
      toggle.setAttribute('aria-expanded', String(!panel.hidden));
    });
    master.addEventListener('change', () => {
      change(members.map(cap => cap.id), master.checked);
    });
    let lastEffect = null;
    const readIds = new Set(reads);
    const sorted = reads.length ? [...members].sort((a, b) => Number(readIds.has(b.id)) - Number(readIds.has(a.id))) : members;
    const showEffects = sorted.some(cap => readIds.has(cap.id)) && sorted.some(cap => !readIds.has(cap.id));
    const leaves = sorted.map(cap => {
      const effect = readIds.has(cap.id) ? 'Read access' : 'Actions that make changes';
      if (showEffects && effect !== lastEffect) panel.append(element('div', 'pp-effect', effect));
      lastEffect = effect;
      const label = element('label', 'pp-leaf');
      const input = element('input', 'pp-check');
      input.type = 'checkbox';
      input.value = cap.id;
      const copy = element('span', 'pp-copy');
      copy.append(element('strong', '', cap.label), element('small', '', cap.description));
      label.append(input, copy);
      input.addEventListener('change', () => {
        change([cap.id], input.checked);
      });
      panel.append(label);
      return input;
    });
    section.append(header, panel);
    field.append(section);
    views.push({ members, leaves, master, tally });
  }
  const dependencies = element('div', 'pp-dependencies');
  const reason = element('span', '');
  reason.setAttribute('role', 'status');
  const include = button('Include required permissions', () => {
    // Resolve the whole dependency chain, only after an explicit click.
    clearedNotice = '';
    const pending = missing();
    while (pending.length) {
      const id = pending.pop();
      if (chosen.has(id) || !byId.has(id)) continue;
      chosen.add(id);
      pending.push(...(byId.get(id).requires ?? []));
    }
    refresh();
  });
  dependencies.append(reason, include);
  field.append(dependencies);

  function refresh(notify = true) {
    for (const { members, leaves, master, tally } of views) {
      const total = members.length;
      let n = 0;
      for (const input of leaves) {
        input.checked = chosen.has(input.value);
        if (input.checked) n++;
      }
      master.checked = n === total;
      master.indeterminate = n > 0 && n < total;
      tally.textContent = n + ' / ' + total;
      tally.setAttribute('aria-label', n + ' of ' + total + ' selected');
    }
    count.textContent = chosen.size + ' of ' + capabilities.length + ' selected';
    const needed = missing();
    dependencies.hidden = !needed.length && !clearedNotice;
    include.hidden = !needed.length;
    reason.textContent = needed.length ? 'Your selection also needs ' + needed.map(id => byId.get(id)?.label ?? id).join(', ') + '.' : clearedNotice;
    clear.disabled = !chosen.size;
    selectAll.disabled = chosen.size === capabilities.length;
    if (notify) onChange();
  }
  refresh(false);
  return { field, selected, missing };
}
