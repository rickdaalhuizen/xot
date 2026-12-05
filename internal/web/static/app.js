const $ = (id) => document.getElementById(id);
const VIEWS = ['chat', 'schedules', 'memory', 'status', 'settings'];
const SETTINGS_GROUPS = ['model', 'limits', 'telegram', 'outlook', 'gmail'];
const CREDENTIALS = {
  openai_key: { name: 'openai', host: (form) => new URL(form.elements.openai_base_url.value.trim()).hostname },
  telegram_key: { name: 'telegram', host: () => 'api.telegram.org' },
  gmail_key: { name: 'gmail', host: () => 'imap.gmail.com' },
};
const ROW = /^\s*\|.*\|\s*$/;
const SEPARATOR = /^\s*\|(?:\s*:?-+:?\s*\|)+\s*$/;
const INLINE =/`([^`]+)`|\*\*(\S(?:.*?\S)?)\*\*|\*(\S(?:.*?\S)?)\*|\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g;

let loggedIn = false;
let settings = {};
let noticeTimer;

function node(tag, text = '') {
  const el = document.createElement(tag);
  el.textContent = text;
  return el;
}

function jsonBlock(pretty) {
  const pre = node('pre');
  let last = 0;
  for (const m of pretty.matchAll(/("(?:\\.|[^"\\])*")(\s*:)?|\b(?:true|false|null)\b|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g)) {
    pre.append(pretty.slice(last, m.index));
    const span = pre.appendChild(node('span', m[1] ? m[1] : m[0]));
    span.className = m[2] ? 'key' : m[1] ? 'str' : 'lit';
    if (m[2]) pre.append(m[2]);
    last = m.index + m[0].length;
  }
  pre.append(pretty.slice(last));
  return pre;
}

function notify(text, failed = false) {
  clearTimeout(noticeTimer);
  $('notice').textContent = text;
  $('notice').classList.toggle('failed', failed);
  if (text && !failed) noticeTimer = setTimeout(notify, 4000, '');
}

function report(error) {
  notify(error.message, true);
}

function toEnd() {
  scrollTo(0, document.documentElement.scrollHeight);
}

function showToLatest() {
  const nearEnd = innerHeight + scrollY >= document.documentElement.scrollHeight - 96;
  $('to-latest').hidden = $('chat').hidden || nearEnd;
}

addEventListener('scroll', showToLatest);
new ResizeObserver(showToLatest).observe($('thread'));
$('to-latest').addEventListener('click', toEnd);

function route() {
  const [hash, subview] = location.hash.slice(1).split('/');
  let view = 'login';
  if (loggedIn) view = VIEWS.includes(hash) ? hash : 'chat';
  for (const id of ['login', ...VIEWS]) $(id).hidden = id !== view;
  $('nav').hidden = !loggedIn;
  for (const link of document.querySelectorAll('#nav a')) {
    link.ariaCurrent = link.hash === `#${view}` ? 'page' : null;
  }
  const group = SETTINGS_GROUPS.includes(subview) ? subview : SETTINGS_GROUPS[0];
  for (const pane of document.querySelectorAll('.pane')) pane.hidden = pane.id !== `pane-${group}`;
  for (const link of document.querySelectorAll('#settings-nav a')) {
    link.ariaCurrent = link.hash === `#settings/${group}` ? 'page' : null;
  }
  notify('');
  if (view === 'chat') toEnd();
  else scrollTo(0, 0);
  if (view === 'status') loadStatus();
  if (view === 'schedules') loadSchedules().catch(report);
  if (view === 'memory') loadMemory().catch(report);
}

let memoryRequest = 0;
let memorySearchTimer;

async function loadMemory() {
  const query = $('memory-search').value.trim();
  const request = ++memoryRequest;
  const list = await api('GET', `/api/memory?q=${encodeURIComponent(query)}`);
  if (request !== memoryRequest) return;
  $('memory-empty').textContent = query ? 'No notes match.' : 'No notes yet. Add one above or ask xot in chat to remember something.';
  $('memory-empty').hidden = list.length > 0;
  const groups = Map.groupBy(list, (n) => n.path.split('/').slice(2, -1).join('/') || 'Notes');
  $('memory-list').replaceChildren(...[...groups].flatMap(([name, notes]) => {
    const rows = node('ul');
    rows.append(...notes.map(memoryRow));
    return [node('h2', name), rows];
  }));
}

function memoryRow(n) {
  const item = node('li');
  const details = item.appendChild(node('details'));
  const summary = details.appendChild(node('summary'));
  summary.append(node('code', n.path.split('/').at(-1)), node('span', n.body));
  const updated = new Date(n.updated_at_unix_ms).toLocaleString([], { dateStyle: 'medium', timeStyle: 'short' });
  details.append(node('p', n.body), node('small', `${n.path}, ${n.source}, ${updated}`));
  const edit = details.appendChild(node('button', 'Edit'));
  edit.type = 'button';
  edit.addEventListener('click', () => {
    const form = $('memory-form');
    form.elements.path.value = n.path;
    form.elements.body.value = n.body;
    form.elements.body.focus();
    form.scrollIntoView();
  });
  details.append(button('Delete', async () => {
    await api('POST', `/api/memory/${n.id}/delete`);
    await loadMemory();
  }));
  return item;
}

$('memory-form').addEventListener('submit', async (event) => {
  event.preventDefault();
  const form = event.target;
  try {
    await api('POST', '/api/memory', { path: form.elements.path.value.trim(), body: form.elements.body.value });
    form.reset();
    notify('Note saved.');
    await loadMemory();
  } catch (error) {
    report(error);
  }
});

$('memory-search').addEventListener('input', () => {
  clearTimeout(memorySearchTimer);
  memorySearchTimer = setTimeout(() => loadMemory().catch(report), 200);
});

async function loadSchedules() {
  const list = await api('GET', '/api/schedules');
  $('schedules-empty').hidden = list.length > 0;
  $('schedule-list').replaceChildren(...list.map((s) => {
    const item = node('li');
    const next = new Date(s.next_run_at_unix_ms).toLocaleString([], { dateStyle: 'medium', timeStyle: 'short' });
    item.append(node('p', s.goal), node('code', s.cron), ` ${s.time_zone}, next ${next}`);
    if (s.skipped_count) item.append(` (skipped ${s.skipped_count})`);
    if (s.paused_at_unix_ms) item.append(node('p', 'Paused after 3 failed runs.'));
    const actions = item.appendChild(node('div'));
    if (s.paused_at_unix_ms) {
      actions.append(iconButton('Resume schedule', 'M5 5v14M9 5v14l10-7z', async () => {
        await api('POST', `/api/schedules/${s.id}/resume`);
        await loadSchedules();
      }));
    }
    actions.append(
      iconButton('Run now', 'M8 5v14l11-7z', async () => {
        await api('POST', `/api/schedules/${s.id}/run`);
        location.hash = 'chat';
        await loadThread();
      }),
      iconButton('Cancel schedule', 'M6 6l12 12M18 6L6 18', async () => {
        await api('POST', `/api/schedules/${s.id}/cancel`);
        item.remove();
        $('schedules-empty').hidden = $('schedule-list').children.length > 0;
      }),
    );
    return item;
  }));
}

async function api(method, path, body) {
  const response = await fetch(path, {
    method,
    headers: body === undefined ? {} : { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (response.status === 401) {
    loggedIn = false;
    route();
    throw new Error(path === '/api/login' ? 'That token does not match the one xot printed.' : 'Log in to continue.');
  }
  if (!response.ok) {
    throw new Error(`${response.status}: ${await response.text()}`);
  }
  return response.status === 204 ? null : response.json();
}

function duration(seconds) {
  if (seconds < 3600) return `${Math.floor(seconds / 60)} min`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)} h ${Math.floor((seconds % 3600) / 60)} min`;
  return `${Math.floor(seconds / 86400)} d ${Math.floor((seconds % 86400) / 3600)} h`;
}

const usd = (micros) => `$${(micros / 1e6).toFixed(micros < 1e4 ? 4 : 2)}`;
const mb = (bytes) => `${(bytes / 1048576).toFixed(1)} MB`;

async function loadStatus() {
  const error = $('status-error');
  error.hidden = true;
  try {
    const [text, s] = await Promise.all([
      fetch('/status').then((r) => (r.ok ? r.text() : Promise.reject(new Error(`${r.status}: status failed`)))),
      api('GET', '/api/stats'),
    ]);
    const done = s.run_state_counts.succeeded ?? 0;
    const all = Object.values(s.run_state_counts).reduce((a, b) => a + b, 0);
    const figures = [
      ['Uptime', duration(s.uptime_seconds)],
      ['Peak memory', mb(s.peak_rss_bytes)],
      ['Database', mb(s.db_bytes)],
      ['CPU time', `${s.cpu_seconds.toFixed(1)} s`],
      ['Spent this month', usd(s.month_cost_usd_micros)],
      ['Tokens this month', s.month_tokens.toLocaleString()],
      ['Runs succeeded', `${done} of ${all}`],
    ];
    $('figures').replaceChildren(...figures.map(([k, v]) => {
      const row = node('div');
      row.append(node('dt', k), node('dd', v));
      return row;
    }));
    $('report').textContent = text;
  } catch (e) {
    error.textContent = `Status did not load: ${e.message}. Check that xot is still running.`;
    error.hidden = false;
  }
}

function inline(parent, text) {
  let end = 0;
  for (const match of text.matchAll(INLINE)) {
    const [whole, code, bold, italic, label, href] = match;
    parent.append(text.slice(end, match.index));
    end = match.index + whole.length;
    if (code) parent.append(node('code', code));
    else if (bold) inline(parent.appendChild(node('strong')), bold);
    else if (italic) inline(parent.appendChild(node('em')), italic);
    else {
      const link = parent.appendChild(node('a', label));
      link.href = href;
      link.target = '_blank';
      link.rel = 'noreferrer';
    }
  }
  parent.append(text.slice(end));
}

function markdown(text) {
  const blocks = [];
  const add = (tag) => blocks[blocks.push(node(tag)) - 1];
  let open = null;
  let code = null;
  const lines = text.split('\n');
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const heading = line.match(/^#{1,6} +(.+)/);
    const item = line.match(/^\s*(?:[-*+]|(\d+)[.)]) +(.+)/);
    const fence = line.trimStart().match(/^```(\w*)/);
    const quote = line.match(/^> ?(.*)/);
    if (fence) {
      if (code) code = null;
      else {
        const box = add('div');
        box.className = 'code';
        box.appendChild(node('div')).append(node('span', fence[1] || 'text'), copyButton());
        code = box.appendChild(node('pre')).appendChild(node('code'));
      }
      open = null;
    } else if (code) {
      code.append(`${line}\n`);
    } else if (ROW.test(line) && SEPARATOR.test(lines[i + 1] ?? '')) {
      const table = add('div').appendChild(node('table'));
      table.parentNode.className = 'table';
      const cells = (row) => row.trim().replace(/^\||\|$/g, '').split('|');
      const head = table.appendChild(node('thead')).appendChild(node('tr'));
      for (const cell of cells(line)) inline(head.appendChild(node('th')), cell.trim());
      const body = table.appendChild(node('tbody'));
      for (i += 2; i < lines.length && ROW.test(lines[i]); i++) {
        const tr = body.appendChild(node('tr'));
        for (const cell of cells(lines[i])) inline(tr.appendChild(node('td')), cell.trim());
      }
      i--;
      open = null;
    } else if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(line)) {
      add('hr');
      open = null;
    } else if (quote) {
      if (open?.tagName === 'BLOCKQUOTE') open.append('\n');
      else open = add('blockquote');
      inline(open, quote[1]);
    } else if (heading) {
      inline(add('h3'), heading[1]);
      open = null;
    } else if (item) {
      const tag = item[1] ? 'OL' : 'UL';
      if (open?.tagName !== tag) {
        open = add(tag);
        if (item[1]) open.start = item[1];
      }
      inline(open.appendChild(node('li')), item[2]);
    } else if (!line.trim()) {
      open = null;
    } else {
      if (open?.tagName === 'P') open.append('\n');
      else open = add('p');
      inline(open, line);
    }
  }
  return blocks;
}

function copyButton() {
  const el = node('button', 'Copy');
  el.type = 'button';
  el.className = 'copy';
  return el;
}

function copyText(text) {
  if (navigator.clipboard) return navigator.clipboard.writeText(text);
  const area = node('textarea');
  area.value = text;
  document.body.append(area);
  area.select();
  const ok = document.execCommand('copy');
  area.remove();
  return ok ? Promise.resolve() : Promise.reject(new Error('Copy is not supported here.'));
}

$('thread').addEventListener('click', (event) => {
  const el = event.target.closest('.copy');
  if (!el) return;
  const code = el.closest('.code');
  const text = code ? code.querySelector('code').textContent : el.closest('.assistant').dataset.raw;
  copyText(text).then(() => {
    el.textContent = 'Copied';
    setTimeout(() => { el.textContent = 'Copy'; }, 1500);
  }, report);
});

function bubble(role, text) {
  const el = node('div');
  el.className = role;
  if (role === 'user') el.textContent = text;
  else {
    el.dataset.raw = text;
    el.append(...markdown(text));
    if (text) el.append(copyButton());
  }
  $('thread').append(el);
  $('clear-chat').hidden = false;
  return el;
}

const ENDED = {
  succeeded: '',
  failed: 'Run failed',
  interrupted: 'Run interrupted',
  expired: 'Approval expired',
  budget_exceeded: 'Budget reached',
  cancelled: 'Stopped',
};

function button(label, onClick) {
  const el = node('button', label);
  el.type = 'button';
  el.addEventListener('click', async () => {
    el.disabled = true;
    try {
      await onClick();
    } catch (error) {
      report(error);
      el.disabled = false;
    }
  });
  return el;
}

function iconButton(label, path, onClick) {
  const el = button('', onClick);
  el.setAttribute('aria-label', label);
  el.title = label;
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('aria-hidden', 'true');
  svg.append(document.createElementNS('http://www.w3.org/2000/svg', 'path'));
  svg.firstChild.setAttribute('d', path);
  el.append(svg);
  return el;
}

function follow(runId, el) {
  const source = new EventSource(`/api/runs/${runId}/events`);
  let text = '';
  let failure = '';
  let approval = null;
  let schedules = null;
  const toolNames = new Map();
  let waiting = false;
  let running = true;
  let frame = 0;
  const decide = (id, decision) => () => api('POST', `/api/approvals/${id}/decision`, { decision });
  const render = () => {
    frame = 0;
    const atEnd = innerHeight + scrollY >= document.documentElement.scrollHeight - 96;
    el.dataset.raw = text;
    el.replaceChildren(...markdown(text));
    if (schedules) el.appendChild(jsonBlock(schedules));
    if (running && !text && !waiting) {
      const svg = el.appendChild(document.createElementNS('http://www.w3.org/2000/svg', 'svg'));
      svg.setAttribute('viewBox', '0 0 24 6');
      svg.setAttribute('class', 'busy');
      svg.setAttribute('role', 'img');
      svg.setAttribute('aria-label', 'Working');
      for (let i = 0; i < 3; i++) {
        const dot = svg.appendChild(document.createElementNS('http://www.w3.org/2000/svg', 'circle'));
        dot.setAttribute('cx', 3 + 9 * i);
        dot.setAttribute('cy', 3);
        dot.setAttribute('r', 2.5);
        dot.style.setProperty('--i', i);
      }
    }
    if (approval) {
      const card = el.appendChild(node('div'));
      card.className = 'approval';
      card.append(node('p', `Approve ${approval.tool_name}?`), jsonBlock(JSON.stringify(approval.args, null, 2)));
      if (waiting) {
        const row = card.appendChild(node('div'));
        const approve = button('Approve', decide(approval.id, 'approve'));
        approve.className = 'primary';
        row.append(approve, button('Deny', decide(approval.id, 'deny')));
      }
    }
    if (failure) el.appendChild(node('p', failure)).className = 'failed';
    if (running) {
      const stop = el.appendChild(button('Stop', () => api('POST', `/api/runs/${runId}/cancel`)));
      stop.className = 'stop';
    } else if (text) {
      el.append(copyButton());
    }
    if (atEnd) toEnd();
  };
  const finish = (line) => {
    source.close();
    cancelAnimationFrame(frame);
    failure = line;
    waiting = false;
    running = false;
    el.ariaBusy = null;
    render();
  };
  el.ariaBusy = true;
  render();
  source.addEventListener('text_delta', (event) => {
    text += JSON.parse(event.data).text;
    frame ||= requestAnimationFrame(render);
  });
  source.addEventListener('tool_use', (event) => {
    const { id, name } = JSON.parse(event.data);
    toolNames.set(id, name);
  });
  source.addEventListener('tool_result', (event) => {
    const { tool_use_id: id, content, is_error: isError } = JSON.parse(event.data);
    if (toolNames.get(id) !== 'schedule_list' || isError) return;
    try {
      schedules = JSON.stringify(JSON.parse(content), null, 2);
    } catch (error) {
      report(error);
    }
    frame ||= requestAnimationFrame(render);
  });
  source.addEventListener('approval', (event) => {
    approval = JSON.parse(event.data);
    frame ||= requestAnimationFrame(render);
  });
  source.addEventListener('state', (event) => {
    const { state, error } = JSON.parse(event.data);
    waiting = state === 'awaiting_approval';
    if (state in ENDED) {
      const label = ENDED[state];
      finish(label && (error ? `${label}: ${error}` : `${label}.`));
    } else {
      frame ||= requestAnimationFrame(render);
    }
  });
  source.addEventListener('error', () => {
    if (source.readyState === EventSource.CLOSED) finish('Lost the connection to xot. Reload the page.');
  });
}

async function loadThread() {
  const messages = await api('GET', '/api/messages');
  const answered = new Set(messages.filter((m) => m.role === 'assistant').map((m) => m.run_id));
  $('thread').replaceChildren();
  for (const message of messages) {
    bubble(message.role, message.body);
    if (message.role === 'user' && !answered.has(message.run_id)) {
      follow(message.run_id, bubble('assistant', ''));
    }
  }
}

async function start() {
  await loadThread();
  settings = await api('GET', '/api/settings');
  for (const [key, value] of Object.entries(settings)) {
    const input = document.querySelector(`#settings [name="${key}"]`);
    if (input) input.value = value;
  }
  await showOutlook();
  loggedIn = true;
  route();
}

let outlookTimer;

async function showOutlook() {
  clearTimeout(outlookTimer);
  const st = await api('GET', '/api/outlook');
  const out = $('outlook-status');
  if (st.pending) {
    const link = document.createElement('a');
    link.href = st.verification_uri;
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
    link.textContent = 'Open the sign-in page';
    const code = document.createElement('code');
    code.textContent = st.user_code;
    const copy = document.createElement('button');
    copy.type = 'button';
    copy.textContent = 'Copy code';
    copy.onclick = () => copyText(st.user_code).then(() => { copy.textContent = 'Copied'; }, report);
    out.replaceChildren(link, ' and enter ', code, ' ', copy);
  } else {
    out.textContent = st.connected ? 'Connected.' : st.error || 'Not connected.';
  }
  if (st.pending) outlookTimer = setTimeout(() => showOutlook().catch(report), 3000);
}

function onSubmit(form, handler) {
  form.addEventListener('submit', async (event) => {
    event.preventDefault();
    const button = form.querySelector('button');
    if (button.disabled) return;
    const focused = document.activeElement === button;
    button.disabled = true;
    notify('');
    try {
      await handler(new FormData(form), form);
    } catch (error) {
      report(error);
    }
    button.disabled = false;
    if (focused) button.focus();
  });
}

onSubmit($('login'), async (fields, form) => {
  await api('POST', '/api/login', { token: fields.get('token').trim() });
  form.reset();
  await start();
});

onSubmit($('compose'), async (fields, form) => {
  const body = fields.get('body').trim();
  if (!body) return;
  const { run_id: runId } = await api('POST', '/api/messages', { body });
  form.reset();
  bubble('user', body);
  follow(runId, bubble('assistant', ''));
  toEnd();
});

$('clear-chat').addEventListener('click', async () => {
  if (!confirm('Clear this chat? Messages and run logs are deleted for good. Memory notes, schedules and spend totals stay.')) return;
  try {
    await api('POST', '/api/messages/clear');
  } catch (error) {
    report(error);
    return;
  }
  $('thread').replaceChildren();
  $('clear-chat').hidden = true;
});

$('message').addEventListener('keydown', (event) => {
  if (event.key === 'Enter' && !event.shiftKey && !event.isComposing && matchMedia('(hover: hover)').matches) {
    event.preventDefault();
    $('compose').requestSubmit();
  }
});

for (const form of document.querySelectorAll('.pane form:not(#outlook-connect)')) {
  onSubmit(form, async (fields) => {
    for (const [key, text] of fields) {
      const value = text.trim();
      if (key in CREDENTIALS || value === settings[key]) continue;
      await api('PUT', `/api/settings/${key}`, { value });
      settings[key] = value;
    }
    for (const [field, { name, host }] of Object.entries(CREDENTIALS)) {
      if (!fields.has(field)) continue;
      const secret = fields.get(field).trim();
      if (!secret) continue;
      await api('PUT', `/api/credentials/${name}`, { allowed_host: host(form), secret });
      form.elements[field].value = '';
    }
    notify('Saved.');
  });
}

const collapsedKey = 'xot-nav-collapsed';

function setCollapsed(collapsed) {
  $('nav').toggleAttribute('data-collapsed', collapsed);
  $('nav-toggle').ariaExpanded = String(!collapsed);
  $('nav-toggle').querySelector('.label').textContent = collapsed ? 'Expand' : 'Collapse';
}

setCollapsed(localStorage.getItem(collapsedKey) === '1');
$('nav-toggle').addEventListener('click', () => {
  const collapsed = !$('nav').hasAttribute('data-collapsed');
  localStorage.setItem(collapsedKey, collapsed ? '1' : '0');
  setCollapsed(collapsed);
});

onSubmit($('outlook-connect'), async () => {
  await api('POST', '/api/outlook/connect');
  await showOutlook();
});

window.addEventListener('hashchange', route);
start().catch((error) => {
  if ($('login').hidden) report(error);
});
