'use strict';

const $ = (id) => document.getElementById(id);
let invitation = null;
let state = null;

async function api(method, path, body) {
  const opts = { method, headers: {} };
  if (method !== 'GET') {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body ?? {});
  }
  const resp = await fetch('api/' + path, opts);
  if (resp.status === 401) {
    showGate('login');
    throw new Error('Log in again.');
  }
  if (!resp.ok) throw new Error((await resp.text()).trim() || resp.statusText);
  return resp.status === 204 ? null : resp.json();
}

function setupCode() {
  const m = location.hash.match(/setup=([0-9a-f]+)/);
  return m ? m[1] : null;
}

async function start() {
  const s = await api('GET', 'session');
  $('title').textContent = s.name;
  document.title = s.name + ' · Launchpad';
  if (setupCode()) return showGate('setup');
  if (s.state === 'ok') return showConsole();
  showGate(s.state);
}

function showGate(kind) {
  $('console').hidden = true;
  $('logout').hidden = true;
  $('gate').hidden = false;
  $('gate-error').textContent = '';
  const setup = kind === 'setup';
  const canSetup = setup && setupCode();
  $('gate-title').textContent = setup ? 'Set the console password' : 'Log in';
  $('gate-text').textContent = setup
    ? canSetup
      ? 'This password protects this page only, so guests on your network can\'t pair devices. The app doesn\'t need it.'
      : 'No password yet. Open the setup link from the launchpad\'s log, or run "minstrel-launchpad console" on the launchpad for a new one.'
    : 'Forgot it? Run "minstrel-launchpad console" on the launchpad for a link to set a new one.';
  $('gate-form').hidden = setup && !canSetup;
  $('confirm-row').hidden = !setup;
  $('confirm').required = setup;
  $('password').autocomplete = setup ? 'new-password' : 'current-password';
  $('gate-button').textContent = setup ? 'Set password' : 'Log in';
  $('gate-form').dataset.kind = setup ? 'setup' : 'login';
  $('password').focus();
}

$('gate-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const password = $('password').value;
  const err = $('gate-error');
  err.textContent = '';
  try {
    if (e.target.dataset.kind === 'setup') {
      if (password !== $('confirm').value) throw new Error('The passwords don\'t match.');
      await api('POST', 'setup', { code: setupCode(), password });
      history.replaceState(null, '', location.pathname);
    } else {
      await api('POST', 'login', { password });
    }
    $('password').value = $('confirm').value = '';
    showConsole();
  } catch (x) {
    err.textContent = x.message;
  }
});

$('logout').addEventListener('click', async () => {
  await api('POST', 'logout').catch(() => {});
  showGate('login');
});

async function showConsole() {
  $('gate').hidden = true;
  $('console').hidden = false;
  $('logout').hidden = false;
  await load();
}

async function load() {
  render(await api('GET', 'state'));
}

const dateFmt = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium' });
const timeFmt = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' });

function ago(iso) {
  if (!iso) return 'never';
  const s = (Date.now() - new Date(iso)) / 1000;
  if (s < 90) return 'just now';
  if (s < 3600) return Math.round(s / 60) + ' minutes ago';
  if (s < 86400 * 2) return Math.round(s / 3600) + ' hours ago';
  if (s < 86400 * 30) return Math.round(s / 86400) + ' days ago';
  return dateFmt.format(new Date(iso));
}

function until(iso) {
  const s = (new Date(iso) - Date.now()) / 1000;
  if (s < 3600) return 'in ' + Math.max(1, Math.round(s / 60)) + ' min';
  if (s < 86400 * 2) return 'in ' + Math.round(s / 3600) + ' hours';
  return 'in ' + Math.round(s / 86400) + ' days';
}

function cell(text, key, secondary) {
  const td = document.createElement('td');
  if (key) td.dataset.k = key;
  td.append(text);
  if (secondary) {
    const span = document.createElement('span');
    span.className = 'secondary';
    span.textContent = secondary;
    td.append(span);
  }
  return td;
}

function button(text, onClick) {
  const td = document.createElement('td');
  td.className = 'action';
  const b = document.createElement('button');
  b.className = 'danger';
  b.textContent = text;
  b.addEventListener('click', () => onClick(b));
  td.append(b);
  return td;
}

// A device's name from its id, for "invited by"; it may since be revoked.
function deviceName(s, id) {
  return s.devices.find((d) => d.id === id)?.name ?? 'a removed device';
}

// Permissions beyond listening, as codes: I (invite), W (write to media
// servers), S (some Subsonic account). Tapping them opens the dialog.
function permCodes(s, d) {
  const codes = [];
  if (d.share) codes.push(['I', 'can invite others']);
  if (d.write) codes.push(['W', 'can change playlists on media servers']);
  const granted = subsonicAccounts(s).filter(({ a }) => d.subsonic && a.id in d.subsonic);
  if (granted.length) {
    const writes = granted.filter(({ a }) => d.subsonic[a.id].write && !a.readOnly).length;
    codes.push(['S', granted.map(({ a }) => a.shown).join(', ') + (writes ? ' (' + writes + ' with playlist changes)' : '')]);
  }
  return codes;
}

function permCell(s, d) {
  const td = cell('', 'Permissions');
  const codes = permCodes(s, d);
  const b = el('button', {
    type: 'button', className: 'ghost small perm-codes',
    title: codes.length ? codes.map(([, t]) => t).join('; ') : 'no permissions beyond browsing and playing',
    textContent: codes.length ? codes.map(([c]) => c).join('·') : 'None',
  });
  b.setAttribute('aria-label', 'Permissions: ' + b.title + '. Change');
  b.addEventListener('click', () => openPermissions(s, d));
  td.append(b);
  return td;
}

// The permissions dialog edits a copy; Confirm saves it in one request,
// Cancel (or Escape) drops it.
let permEditing = null;

function openPermissions(s, d) {
  permEditing = { id: d.id, subsonic: structuredClone(d.subsonic || {}) };
  $('perm-device').textContent = d.label ? d.label + ' · ' + d.name : d.name;
  $('perm-share').checked = !!d.share;
  $('perm-write').checked = !!d.write;
  $('perm-error').textContent = '';
  const accounts = subsonicAccounts(s);
  $('perm-subsonic').hidden = accounts.length === 0;
  const list = $('perm-accounts');
  list.replaceChildren();
  for (const { a } of accounts) {
    const use = el('input', { type: 'checkbox', checked: a.id in permEditing.subsonic });
    const write = el('input', { type: 'checkbox', checked: !!permEditing.subsonic[a.id]?.write });
    const open = a.default === 'remote' ? 'everyone' : (a.default === 'lan' || a.announce) ? 'everyone at home' : '';
    const writeRow = el('label', { className: 'check indent' }, write,
      ' ' + (a.readOnly ? 'can change playlists and favorites (the account is read-only)' : 'can change playlists and favorites'));
    const sync = () => {
      write.disabled = !use.checked || a.readOnly;
      if (!use.checked) write.checked = false;
      writeRow.classList.toggle('muted', write.disabled);
    };
    use.addEventListener('change', sync);
    sync();
    list.append(el('div', { className: 'perm-account' },
      el('label', { className: 'check' }, use, ' ' + a.shown + (open ? ' (also open to ' + open + ')' : '')),
      writeRow));
    list.lastChild.dataset.account = a.id;
    list.lastChild._inputs = { use, write };
  }
  $('perm-dialog').showModal();
}

$('perm-cancel').addEventListener('click', () => $('perm-dialog').close());
$('perm-dialog').addEventListener('close', () => { permEditing = null; });
$('perm-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  if (!permEditing) return;
  const subsonic = {};
  for (const row of $('perm-accounts').children) {
    const { use, write } = row._inputs;
    if (!use.checked) continue;
    subsonic[row.dataset.account] = { ...(permEditing.subsonic[row.dataset.account] || {}) };
    if (write.checked && !write.disabled) subsonic[row.dataset.account].write = true;
    else delete subsonic[row.dataset.account].write;
  }
  const body = { share: $('perm-share').checked, write: $('perm-write').checked };
  if (!$('perm-subsonic').hidden) body.subsonic = subsonic;
  $('perm-confirm').disabled = true;
  try {
    await api('PUT', 'devices/' + permEditing.id, body);
    $('perm-dialog').close();
    load();
  } catch (x) {
    $('perm-error').textContent = x.message;
  } finally {
    $('perm-confirm').disabled = false;
  }
});

// Whose device this is. Devices report their own name at pairing and
// several report the same one ("Android phone"), so the label leads and
// the reported name goes underneath.
function nameCell(s, d) {
  const td = cell(d.label || d.name, null, [
    d.label && d.label !== d.name ? d.name : '',
    d.invitedBy ? 'invited by ' + deviceName(s, d.invitedBy) : '',
    'id ' + d.id,
  ].filter(Boolean).join(' \u00b7 '));
  const b = document.createElement('button');
  b.className = 'ghost small';
  b.textContent = d.label ? 'Rename' : 'Say whose';
  b.addEventListener('click', () => editLabel(td, d));
  td.append(' ', b);
  return td;
}

// Swaps the cell for a field. Enter or leaving it saves, Escape puts it
// back, and an empty value clears the label.
function editLabel(td, d) {
  const input = document.createElement('input');
  input.type = 'text';
  input.value = d.label || '';
  input.placeholder = 'Whose is it?';
  input.setAttribute('aria-label', 'Whose device this is');
  let done = false;
  const save = async () => {
    if (done) return;
    done = true;
    const label = input.value.trim();
    if (label !== (d.label || '')) {
      await api('PUT', 'devices/' + d.id, { label }).catch(alertError);
    }
    load();
  };
  input.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') save();
    if (e.key === 'Escape') { done = true; load(); }
  });
  input.addEventListener('blur', save);
  td.replaceChildren(input);
  input.focus();
  input.select();
}

// How far from home a device may download video. A film is about a
// gigabyte an hour: direct spends the home connection, the satellite
// spends a relay the owner pays for. Music is unaffected either way.
const videoChoices = [
  ['', 'Home network only'],
  ['direct', 'Also from outside'],
  ['satellite', 'Also via satellite'],
];

// Devices invited through this one, however far down.
function subShares(s, id) {
  const byParent = new Map();
  for (const d of s.devices) {
    if (!byParent.has(d.invitedBy)) byParent.set(d.invitedBy, []);
    byParent.get(d.invitedBy).push(d.id);
  }
  const out = [];
  const queue = [...(byParent.get(id) || [])];
  while (queue.length) {
    const next = queue.shift();
    out.push(next);
    queue.push(...(byParent.get(next) || []));
  }
  return out;
}

function videoCell(s, d) {
  const td = cell('', 'Video');
  const sel = document.createElement('select');
  sel.className = 'small';
  sel.setAttribute('aria-label', 'How far from home ' + (d.label || d.name) + ' may fetch video');
  for (const [value, text] of videoChoices) {
    const o = document.createElement('option');
    o.value = value;
    o.textContent = text;
    o.selected = (d.video || '') === value;
    sel.append(o);
  }
  // Only shown where it can mean something: a device nobody was invited
  // through has no sub-shares to apply it to.
  const kids = subShares(s, d.id);
  let also = null;
  if (kids.length > 0) {
    const label = document.createElement('label');
    label.className = 'secondary inline-check';
    also = document.createElement('input');
    also.type = 'checkbox';
    label.append(also, document.createTextNode(
      ' and the ' + kids.length + (kids.length === 1 ? ' device' : ' devices') + ' invited through it'));
    td.append(sel, label);
  } else {
    td.append(sel);
  }
  sel.addEventListener('change', async () => {
    sel.disabled = true;
    await api('PUT', 'devices/' + d.id, { video: sel.value, recursive: !!(also && also.checked) })
      .catch(alertError);
    load();
  });
  return td;
}

function fill(tbody, empty, rows) {
  $(tbody).replaceChildren(...rows);
  $(empty).hidden = rows.length > 0;
  $(tbody).closest('table').hidden = rows.length === 0;
}

function isLAN(ip) {
  return /^(10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|127\.|169\.254\.|f[cd]|fe80:|::1$)/i.test(ip || '');
}

function render(s) {
  state = s;
  $('title').textContent = s.name;
  $('subtitle').textContent = 'minstrel-launchpad ' + s.version;
  $('build').textContent = s.build || '';
  $('fingerprint').textContent = s.fingerprint;
  for (const el of document.querySelectorAll('.port')) el.textContent = s.port;
  $('lan').textContent = s.lan.length ? s.lan.join(', ') : 'no home-network address (check the network)';
  const v6 = s.ipv6 || [];
  $('ipv6-row').hidden = v6.length === 0;
  $('ipv6').textContent = v6.join(', ');

  // Unsaved edits stay until saved.
  if (!$('name').dataset.dirty) $('name').value = s.name;
  $('name').disabled = $('name-save').disabled = s.nameLocked;
  $('name-locked').hidden = !s.nameLocked;
  if (!$('public').dataset.dirty) $('public').value = s.public.join('\n');
  $('public').disabled = $('public-save').disabled = s.publicLocked;
  $('public-locked').hidden = !s.publicLocked;
  renderSatellite(s);
  if (!$('manual').dataset.dirty) $('manual').value = s.manual.join('\n');
  $('manual').disabled = $('servers-save').disabled = s.serversLocked;
  $('servers-locked').hidden = !s.serversLocked;

  fill('invitations', 'no-invitations', s.invitations.map((inv) => {
    const tr = document.createElement('tr');
    tr.append(
      cell(inv.label || 'Anyone', null, [
        inv.share ? 'can invite others' : '',
        inv.invitedBy ? 'from ' + deviceName(s, inv.invitedBy) : '',
      ].filter(Boolean).join(' · ')),
      cell(dateFmt.format(new Date(inv.created)), 'Created'),
      cell(until(inv.expires), 'Expires'),
      button('Cancel', async (b) => {
        b.disabled = true;
        await api('DELETE', 'invitations/' + inv.id).catch(alertError);
        if (invitation?.id === inv.id) hideInvitation();
        load();
      }),
    );
    return tr;
  }));
  if (invitation && !s.invitations.some((i) => i.id === invitation.id)) hideInvitation();

  fill('devices', 'no-devices', s.devices.map((d) => {
    const tr = document.createElement('tr');
    const from = d.lastAddr ? (isLAN(d.lastAddr) ? 'home network' : 'outside') : '';
    tr.append(
      nameCell(s, d),
      permCell(s, d),
      videoCell(s, d),
      cell(dateFmt.format(new Date(d.created)), 'Paired'),
      cell(ago(d.lastSeen), 'Last access', d.lastSeen ? timeFmt.format(new Date(d.lastSeen)) : ''),
      cell(d.lastAddr || '—', 'From', from),
      button('Revoke', async (b) => {
        if (!confirmInline(b, 'Revoke?')) return;
        b.disabled = true;
        await api('DELETE', 'devices/' + d.id).catch(alertError);
        load();
      }),
    );
    return tr;
  }));

  renderSubsonic(s);
  renderTranscoding(s.transcode || {});

  fill('servers', 'no-servers', s.servers.map((srv) => {
    const tr = document.createElement('tr');
    let addr = srv.location;
    try { addr = new URL(srv.location).host; } catch { /* keep as is */ }
    tr.append(
      cell(srv.name, null, srv.manual ? 'added by hand' : ''),
      cell([srv.manufacturer, srv.model].filter(Boolean).join(' ') || '—', 'Model'),
      cell(addr, 'Address'),
    );
    return tr;
  }));
}

function size(bytes) {
  if (!bytes) return '0';
  const mb = bytes / (1024 * 1024);
  if (mb < 1) return Math.round(bytes / 1024) + ' kB';
  return (mb < 10 ? mb.toFixed(1) : Math.round(mb)) + ' MB';
}

function renderTranscoding(tc) {
  const state = $('tc-state');
  state.className = tc.available ? 'ok' : 'warn';
  state.textContent = tc.available
    ? 'Available' + (tc.ffmpegVersion ? ' \u2014 ' + tc.ffmpegVersion : '')
    : 'Not available' + (tc.reason ? ' \u2014 ' + tc.reason : '');

  const rows = [];
  const row = (k, v, sub) => {
    const tr = document.createElement('tr');
    tr.append(cell(k, null), cell(v, k, sub || ''));
    rows.push(tr);
  };
  if (tc.available) {
    if (tc.ffmpeg) row('ffmpeg', tc.ffmpeg);
    if (tc.profiles?.length) {
      row('Bitrates', tc.profiles.map((p) => p.replace('aac-', '') + 'k').join(', '),
        'AAC; the app picks one');
    }
    row('At once', String(tc.jobs), 'beyond that the original is sent');
    row('Kept', size(tc.usedBytes) + ' of ' + size(tc.cacheBytes),
      tc.files === 1 ? '1 track' : tc.files + ' tracks');
  }
  $('tc-details').replaceChildren(...rows);
  $('tc-table').hidden = rows.length === 0;
  $('tc-note').textContent = tc.available
    ? 'Set with -ffmpeg, -transcode-jobs and -transcode-cache (LAUNCHPAD_FFMPEG, '
      + 'LAUNCHPAD_TRANSCODE_JOBS, LAUNCHPAD_TRANSCODE_CACHE).'
    : tc.reason?.startsWith('turned off')
      ? 'Drop -ffmpeg off to turn it back on.'
      : 'Install ffmpeg and restart the launchpad, or point -ffmpeg (LAUNCHPAD_FFMPEG) at it.';
}

// Two-step buttons instead of browser dialogs: the first click asks.
function confirmInline(b, question) {
  if (b.dataset.armed) return true;
  const text = b.textContent;
  b.dataset.armed = '1';
  b.textContent = question;
  setTimeout(() => { delete b.dataset.armed; b.textContent = text; }, 4000);
  return false;
}

function alertError(x) {
  const el = $('invite-error');
  el.textContent = x.message;
}

function renderSatellite(s) {
  const sat = s.satellite || {};
  const joined = Boolean(sat.satellite);
  // The saved link isn't shown back: once used, its code is spent.
  if (!$('satellite').dataset.dirty) $('satellite').value = '';
  $('satellite').placeholder = joined ? 'Paste a new link to switch satellites'
    : 'minstrel-satellite://sat.example.org:443?c=…&fp=…';
  $('satellite').disabled = $('satellite-save').disabled = s.satelliteLocked;
  $('satellite-leave').hidden = !joined || s.satelliteLocked;
  $('satellite-locked').hidden = !s.satelliteLocked;
  let text = 'Not using a satellite.';
  if (joined) {
    if (sat.connected) {
      text = 'Connected to ' + sat.satellite + '. Away from home, the app can reach this home at ' + sat.host + '.';
    } else if (sat.stopped) {
      text = 'The satellite at ' + sat.satellite + ' refused this launchpad: ' + sat.error;
    } else if (sat.error) {
      text = 'Trying to reach ' + sat.satellite + ': ' + sat.error;
    } else {
      text = (sat.pending ? 'Joining ' : 'Connecting to ') + sat.satellite + '…';
    }
  }
  $('satellite-status').textContent = text;
}

for (const id of ['name', 'public', 'manual', 'satellite']) {
  $(id).addEventListener('input', () => { $(id).dataset.dirty = '1'; });
}

async function saveSettings(form, body, errorId) {
  $(errorId).textContent = '';
  const btn = form.querySelector('button[type=submit]');
  btn.disabled = true;
  try {
    const s = await api('PUT', 'settings', body);
    delete form.querySelector('textarea, input').dataset.dirty;
    render(s);
    btn.textContent = 'Saved';
    setTimeout(() => { btn.textContent = 'Save'; }, 1500);
  } catch (x) {
    $(errorId).textContent = x.message;
  } finally {
    btn.disabled = false;
  }
}

const lines = (id) => $(id).value.split(/[\n,]/).map((l) => l.trim()).filter(Boolean);

$('name-form').addEventListener('submit', (e) => {
  e.preventDefault();
  saveSettings(e.target, { name: $('name').value }, 'name-error');
});

$('public-form').addEventListener('submit', (e) => {
  e.preventDefault();
  saveSettings(e.target, { public: lines('public') }, 'public-error');
});

$('satellite-form').addEventListener('submit', (e) => {
  e.preventDefault();
  const link = $('satellite').value.trim();
  if (!link) {
    $('satellite-error').textContent = 'Paste the invitation link first.';
    return;
  }
  saveSettings(e.target, { satellite: link }, 'satellite-error');
  // The link takes a moment to come up.
  setTimeout(() => load().catch(() => {}), 2500);
});

$('satellite-leave').addEventListener('click', () => {
  $('satellite').value = '';
  saveSettings($('satellite-form'), { satellite: '' }, 'satellite-error');
});

$('servers-form').addEventListener('submit', (e) => {
  e.preventDefault();
  saveSettings(e.target, { servers: lines('manual') }, 'servers-error');
});

$('refresh').addEventListener('click', async (e) => {
  e.target.disabled = true;
  await api('POST', 'servers/refresh').catch(() => {});
  setTimeout(async () => { await load().catch(() => {}); e.target.disabled = false; }, 4000);
});

for (const tab of document.querySelectorAll('.access-tab')) {
  tab.addEventListener('click', () => {
    for (const t of document.querySelectorAll('.access-tab')) {
      t.setAttribute('aria-selected', String(t === tab));
      $('tab-' + t.dataset.tab).hidden = t !== tab;
    }
  });
}

// The console's pages: General, Media servers, Paired devices. The page
// shown is kept in the address (#servers), so a reload stays on it.
function showPage(name) {
  const tabs = [...document.querySelectorAll('.page-tab')];
  if (!tabs.some((t) => t.dataset.page === name)) name = tabs[0].dataset.page;
  for (const t of tabs) {
    t.setAttribute('aria-selected', String(t.dataset.page === name));
    $('page-' + t.dataset.page).hidden = t.dataset.page !== name;
  }
}
for (const tab of document.querySelectorAll('.page-tab')) {
  tab.addEventListener('click', () => {
    history.replaceState(null, '', '#' + tab.dataset.page);
    showPage(tab.dataset.page);
  });
}
window.addEventListener('hashchange', () => showPage(location.hash.slice(1)));
showPage(location.hash.slice(1));

$('invite-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('invite-error').textContent = '';
  if (state && state.public.length === 0 && state.relays.length === 0 && $('valid').value !== '10m') {
    $('invite-error').textContent = 'No outside address is set, so this device will only connect at home.';
  }
  try {
    invitation = await api('POST', 'invitations', {
      label: $('label').value.trim(), valid: $('valid').value, share: $('share').checked,
      video: $('inv-video').value,
    });
    $('qr').src = invitation.qr;
    $('inv-for').textContent = invitation.label ? 'For ' + invitation.label : 'For any device';
    $('inv-expires').textContent = timeFmt.format(new Date(invitation.expires));
    $('inv-code').textContent = invitation.code;
    $('inv-link-row').hidden = true;
    $('invitation').hidden = false;
    $('label').value = '';
    $('share').checked = false;
    $('inv-video').value = '';
    load();
  } catch (x) {
    $('invite-error').textContent = x.message;
  }
});

function hideInvitation() {
  invitation = null;
  $('invitation').hidden = true;
  $('qr').removeAttribute('src');
  $('inv-link-row').hidden = true;
  $('inv-link').value = '';
}

$('done').addEventListener('click', hideInvitation);

$('download').addEventListener('click', () => {
  if (!invitation) return;
  const blob = new Blob([invitation.uri + '\n'], { type: 'application/x-minstrel-pairing' });
  const a = document.createElement('a');
  a.href = URL.createObjectURL(blob);
  a.download = invitation.file;
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 1000);
});

// navigator.clipboard exists only in a secure context, which this page
// usually isn't: it is served over plain HTTP on a home address. The old
// textarea trick still works there. Where even that is refused, the link
// is shown for copying by hand rather than the button doing nothing.
async function copyText(text) {
  if (window.isSecureContext && navigator.clipboard) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // Refused; try the fallback below.
    }
  }
  const ta = document.createElement('textarea');
  ta.value = text;
  ta.readOnly = true;
  ta.style.position = 'fixed';
  ta.style.top = '-1000px';
  document.body.append(ta);
  ta.select();
  let ok = false;
  try {
    ok = document.execCommand('copy');
  } catch {
    ok = false;
  }
  ta.remove();
  return ok;
}

$('copy').addEventListener('click', async (e) => {
  if (!invitation) return;
  const b = e.target;
  if (await copyText(invitation.uri)) {
    $('inv-link-row').hidden = true;
    b.textContent = 'Copied';
    setTimeout(() => { b.textContent = 'Copy link'; }, 1500);
    return;
  }
  $('inv-link').value = invitation.uri;
  $('inv-link-row').hidden = false;
  $('inv-link').focus();
  $('inv-link').select();
});

// Keep "last access" and the server list current while the page is open.
setInterval(() => { if (!$('console').hidden && !document.hidden) load().catch(() => {}); }, 30000);

start().catch((x) => { $('gate').hidden = false; $('gate-error').textContent = x.message; });

// ---- Subsonic servers ----

const accessChoices = [
  ['', 'Ticked devices only'],
  ['lan', 'All devices at home'],
  ['remote', 'All devices, anywhere'],
];

// Every account with its server, in order.
function subsonicAccounts(s) {
  return (s.subsonic || []).flatMap((srv) => srv.accounts.map((a) => ({ srv, a })));
}

// The whole list as the API takes it. Passwords are never sent back to the
// page; an account sent without one keeps the stored one.
function subsonicPayload(s, change) {
  const servers = (s.subsonic || []).map((srv) => ({
    id: srv.id, name: srv.name, url: srv.url,
    accounts: srv.accounts.map((a) => ({
      id: a.id, name: a.name || '', user: a.user, password: '',
      legacyAuth: !!a.legacyAuth, default: a.default || '', readOnly: !!a.readOnly, announce: !!a.announce,
    })),
  }));
  change(servers);
  return { servers };
}

async function saveSubsonic(change, errorEl) {
  if (errorEl) errorEl.textContent = '';
  try {
    render(await api('PUT', 'subsonic', subsonicPayload(state, change)));
    return true;
  } catch (x) {
    (errorEl || $('ss-error')).textContent = x.message;
    return false;
  }
}

function testResult(r) {
  if (!r.ok) return 'Failed: ' + r.error;
  const what = [r.type, r.serverVersion].filter(Boolean).join(' ');
  return 'Works' + (what ? ': ' + what : '') + (r.openSubsonic ? ' (OpenSubsonic)' : '') + '.';
}

function el(tag, props, ...kids) {
  const e = document.createElement(tag);
  Object.assign(e, props || {});
  e.append(...kids.filter((k) => k !== null && k !== undefined));
  return e;
}

function renderSubsonic(s) {
  $('bridge-off').hidden = s.bridge !== false;
  $('bridge-port-form').hidden = s.bridge === false;
  if (!$('bridge-port').dataset.dirty) $('bridge-port').value = s.bridgePort || '';
  $('bridge-port').disabled = $('bridge-port-save').disabled = !!s.bridgeLocked;
  $('bridge-port-locked').hidden = !s.bridgeLocked;
  const list = $('subsonic-list');
  const servers = s.subsonic || [];
  $('no-subsonic').hidden = servers.length > 0;
  list.replaceChildren(...servers.map((srv) => serverBlock(s, srv)));
}

function serverBlock(s, srv) {
  const err = el('span', { className: 'error', role: 'alert' });
  const head = el('div', { className: 'bar' },
    el('h3', {}, srv.name, ' ', el('span', { className: 'muted small' }, srv.url)));
  const remove = el('button', { className: 'danger small', textContent: 'Remove server' });
  remove.addEventListener('click', async () => {
    if (!confirmInline(remove, 'Remove ' + srv.name + '?')) return;
    remove.disabled = true;
    await saveSubsonic((list) => list.splice(list.findIndex((x) => x.id === srv.id), 1), err);
  });
  head.append(remove);

  const rows = srv.accounts.map((a) => accountRow(srv, a, err));
  const th = (text, helpText) => el('th', {}, text, helpText ? help(text, helpText) : null);
  const table = el('table', { className: 'list subsonic-accounts' },
    el('thead', {}, el('tr', {},
      th('Account'),
      th('Who', 'Which paired devices see this account in the app. Devices you tick for it under Paired devices '
        + 'always do. "All devices at home" adds every paired device while it is on your home network; '
        + '"All devices, anywhere" adds every paired device wherever it is.'),
      th('Read-only', 'Nobody can change playlists through this account, whatever device they use. '
        + 'Leave it on unless you mean to let people edit playlists from the app.'),
      th('Announce', 'Also offer this account on your home network as an ordinary DLNA media server. Every DLNA '
        + 'app and player at home then finds it by itself, paired or not, and can browse and play it, '
        + 'as with any other media server there. Only read-only accounts can be announced. '
        + 'Away from home, only paired devices get in, through a launchpad. Like any DLNA server at home, '
        + 'it is also seen by every other launchpad on your network, which offers it to its own paired devices.'),
      th(''))),
    el('tbody', {}, ...rows));
  table.hidden = rows.length === 0;

  // Another login on the same server: its own media server in the app.
  const add = el('details', {}, el('summary', { textContent: 'Add an account on ' + srv.name }));
  const user = el('input', { required: true, autocomplete: 'off', spellcheck: false, autocapitalize: 'off' });
  const pass = el('input', { type: 'password', required: true, autocomplete: 'new-password' });
  const name = el('input', { maxLength: 40, autocomplete: 'off', placeholder: srv.name + ' (user)' });
  const form = el('form', { className: 'grid' },
    el('label', {}, 'User', user), el('label', {}, 'Password', pass),
    el('label', {}, 'Shown as ', el('span', { className: 'muted', textContent: '(optional)' }), name),
    el('div', { className: 'row' }, el('button', { type: 'submit', textContent: 'Add account' })));
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    await saveSubsonic((list) => list.find((x) => x.id === srv.id).accounts.push({
      id: '', name: name.value.trim(), user: user.value.trim(), password: pass.value,
      default: '', readOnly: true, announce: false,
    }), err);
  });
  add.append(form);

  const block = el('div', { className: 'subsonic-server' }, head);
  if (srv.warning) block.append(el('p', { className: 'note small', textContent: srv.warning }));
  block.append(table, add, err);
  return block;
}

function accountRow(srv, a, err) {
  const tr = document.createElement('tr');
  const update = (fn) => saveSubsonic((list) => fn(list.find((x) => x.id === srv.id).accounts.find((x) => x.id === a.id)), err);

  const who = el('select', { className: 'small' });
  who.setAttribute('aria-label', 'Who can use ' + a.shown);
  for (const [value, text] of accessChoices) {
    // Announced accounts are open at home anyway; "only ticked" can't apply.
    if (value === '' && a.announce) continue;
    who.append(el('option', { value, textContent: text, selected: (a.default || '') === value }));
  }
  if (a.announce && !a.default) who.value = 'lan';
  who.addEventListener('change', () => update((x) => { x.default = who.value; }));

  const ro = el('input', { type: 'checkbox', checked: !!a.readOnly });
  ro.setAttribute('aria-label', a.shown + ' is read-only');
  ro.addEventListener('change', () => update((x) => { x.readOnly = ro.checked; if (!ro.checked) x.announce = false; }));

  const ann = el('input', { type: 'checkbox', checked: !!a.announce, disabled: !a.readOnly });
  ann.setAttribute('aria-label', 'Announce ' + a.shown + ' on the home network');
  ann.title = a.readOnly ? 'Every DLNA app and player at home sees this account, paired or not'
    : 'Only read-only accounts can be announced';
  ann.addEventListener('change', () => update((x) => { x.announce = ann.checked; }));

  const result = el('span', { className: 'secondary' });
  const test = el('button', { className: 'ghost small', textContent: 'Test' });
  test.addEventListener('click', async () => {
    test.disabled = true;
    result.textContent = 'Testing…';
    try {
      result.textContent = testResult(await api('POST', 'subsonic/test', { url: srv.url, user: a.user, account: a.id, legacyAuth: !!a.legacyAuth }));
    } catch (x) { result.textContent = x.message; }
    test.disabled = false;
  });
  const pw = el('button', { className: 'ghost small', textContent: 'Change password' });
  pw.addEventListener('click', () => {
    const input = el('input', { type: 'password', autocomplete: 'new-password', placeholder: 'New password' });
    input.addEventListener('keydown', async (e) => {
      if (e.key === 'Escape') load();
      if (e.key === 'Enter' && input.value) await update((x) => { x.password = input.value; });
    });
    pw.replaceWith(input);
    input.focus();
  });
  const remove = el('button', { className: 'danger small', textContent: 'Remove' });
  remove.addEventListener('click', async () => {
    if (!confirmInline(remove, 'Remove?')) return;
    remove.disabled = true;
    await saveSubsonic((list) => {
      const accs = list.find((x) => x.id === srv.id).accounts;
      accs.splice(accs.findIndex((x) => x.id === a.id), 1);
    }, err);
  });

  const nameTd = cell(a.shown, null, 'user ' + a.user);
  nameTd.append(statusLine(a), el('div', { className: 'row-actions' }, test, ' ', pw, result));
  tr.append(nameTd,
    el('td', { className: 'small' }, who),
    el('td', {}, ro),
    el('td', {}, ann),
    el('td', { className: 'action' }, remove));
  return tr;
}

// A small "?" that shows an explanation when tapped or hovered, for
// headers too narrow to say it themselves. Tapping works on phones, where
// a title tooltip never appears.
function help(topic, text) {
  const b = el('button', { type: 'button', className: 'help', textContent: '?', title: text });
  b.setAttribute('aria-label', 'About ' + topic);
  b.setAttribute('aria-expanded', 'false');
  b.addEventListener('click', (e) => {
    e.stopPropagation();
    const open = document.querySelector('.help-pop');
    const mine = open && open.dataset.for === topic;
    closeHelp();
    if (mine) return;
    const pop = el('div', { className: 'help-pop', role: 'note', textContent: text });
    pop.dataset.for = topic;
    document.body.append(pop);
    const r = b.getBoundingClientRect();
    const w = Math.min(320, window.innerWidth - 32);
    pop.style.width = w + 'px';
    pop.style.left = Math.max(16, Math.min(r.left + window.scrollX - w / 2, window.scrollX + window.innerWidth - w - 16)) + 'px';
    pop.style.top = (r.bottom + window.scrollY + 6) + 'px';
    b.setAttribute('aria-expanded', 'true');
  });
  return b;
}

function closeHelp() {
  document.querySelector('.help-pop')?.remove();
  for (const b of document.querySelectorAll('.help[aria-expanded="true"]')) b.setAttribute('aria-expanded', 'false');
}
document.addEventListener('click', closeHelp);
document.addEventListener('keydown', (e) => { if (e.key === 'Escape') closeHelp(); });

// How the account's server answered last: shown under the account's name.
function statusLine(a) {
  const st = a.status;
  if (!st) return el('span', { className: 'secondary status' });
  if (!st.at) return el('span', { className: 'secondary status', textContent: 'Checking…' });
  if (!st.ok) {
    return el('span', { className: 'secondary status bad', textContent: 'Not working: ' + st.error + ' (' + ago(st.at) + ')' });
  }
  const parts = ['Working'];
  if (st.server) parts.push(st.server);
  if (st.songs) parts.push(st.songs.toLocaleString() + ' tracks');
  if (st.scanning) parts.push('scanning its library');
  if (a.announce) parts.push('announced at home');
  return el('span', { className: 'secondary status ok', textContent: parts.join(' · ') });
}


$('subsonic-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const ok = await saveSubsonic((list) => list.push({
    id: '', name: $('ss-name').value.trim(), url: $('ss-url').value.trim(),
    accounts: [{ id: '', name: '', user: $('ss-user').value.trim(), password: $('ss-password').value,
      default: '', readOnly: true, announce: false }],
  }), $('ss-error'));
  if (ok) {
    for (const id of ['ss-url', 'ss-name', 'ss-user', 'ss-password']) $(id).value = '';
    $('ss-result').textContent = '';
    $('subsonic-add').open = false;
  }
});

$('ss-test').addEventListener('click', async () => {
  $('ss-result').textContent = 'Testing…';
  try {
    $('ss-result').textContent = testResult(await api('POST', 'subsonic/test', {
      url: $('ss-url').value, user: $('ss-user').value, password: $('ss-password').value,
    }));
  } catch (x) { $('ss-result').textContent = x.message; }
});

$('bridge-port-help').append(help('Bridge port', 'Players and DLNA apps at home fetch Subsonic music from the '
  + 'launchpad on this port, and the launchpad passes the app\'s requests to it. Change it only if the port is '
  + 'taken, for instance by a second launchpad on the same machine. It answers the home network only: don\'t '
  + 'forward it on the router. Players still holding links to the old port need the track queued again.'));
$('bridge-port').addEventListener('input', () => { $('bridge-port').dataset.dirty = '1'; });
$('bridge-port-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('bridge-port-error').textContent = '';
  const btn = $('bridge-port-save');
  btn.disabled = true;
  try {
    const s = await api('PUT', 'subsonic/port', { port: Number($('bridge-port').value) });
    delete $('bridge-port').dataset.dirty;
    render(s);
    btn.textContent = 'Saved';
    setTimeout(() => { btn.textContent = 'Save'; }, 1500);
  } catch (x) {
    $('bridge-port-error').textContent = x.message;
  } finally {
    btn.disabled = !!state?.bridgeLocked;
  }
});
