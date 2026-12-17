// Configuration as YAML: the whole saved configuration as one document in
// the scenario file format, a second editor for what the forms change. The
// simulator checks the document (POST /api/task/config/preview), says what
// applying it would do, and applies it like any other change
// (POST /api/task/config), right away or later today.
import { api, named, unanswered, answered, html, raw, btn, link, lbtn, rich, num, plural, timeText } from './lib.js';
import { whenBox } from './task.js';

const lines = (text) => text.split('\n').length;
// a size in MiB, as the simulator says it: "1 MiB", "1.27 MiB"
export const mib = (n) => `${String(+(n / 1048576).toFixed(2))} MiB`;
// what to say about a file over the limit: in bytes, so one just over it
// does not read as the same size as the limit
export const tooLarge = (name, size, limit) => `**That file is too large.** ${name} is ${num(size)} bytes, ${plural(size - limit, 'byte')} more than this page takes (${mib(limit)}, ${num(limit)} bytes).`;
// rev changes whenever the page, not the person typing, sets the text: the
// shell keeps the editor element across redraws only while rev is the same
let rev = 0;

// the problems the simulator found, sorted by line
const problemsOf = (plan) => (plan && plan.extra && plan.extra.problems) || [];
const validOf = (plan) => !!(plan && plan.extra && plan.extra.valid);
const dangerOf = (plan) => validOf(plan) && plan.extra.danger > 0;

export function gutter(F) {
  const bad = new Set(problemsOf(F.checked).map((p) => p.line));
  const n = lines(F.text);
  let out = '';
  for (let i = 1; i <= n; i++) out += (i > 1 ? '\n' : '') + (bad.has(i) ? `<b>${i}</b>` : String(i));
  return raw(out);
}

export function status(F) {
  if (!F.checked) return F.text === F.base ? html`<span class="st" id="y-st">The current configuration.</span>` : html`<span class="st" id="y-st">Changed, not checked yet.</span>`;
  const n = problemsOf(F.checked).length;
  if (n) return html`<span class="st bad" id="y-st" role="status">${plural(n, 'problem')}. Nothing can be applied until ${n === 1 ? 'it is' : 'they are'} fixed.</span>`;
  return html`<span class="st ok" id="y-st" role="status">Valid.</span>`;
}

export function summary(F) {
  const p = F.checked;
  if (!p) return html`<p class="m-muted">${F.text === F.base ? 'Nothing has changed yet. Edit the document, or upload a file, and press Validate to see what will happen.' : 'The document has changed. Press Validate to check it and see what will happen.'}</p>`;
  const n = problemsOf(p).length;
  if (n) return html`<p class="m-muted">Fix the ${n === 1 ? 'problem' : plural(n, 'problem')} listed under the editor, then press Validate again.</p>`;
  if (p.idle) return html`<p class="m-muted">${p.idle}</p>`;
  const banner = dangerOf(p) ? html`<div class="lat-banner lat-banner--bad" role="alert"><b>This removes inventory.</b> Hosts, VMs or datastores a tool can see will be deleted. You will be asked to confirm.</div>`
    : p.extra.rebuild > 0 ? html`<div class="lat-banner lat-banner--warn" role="status"><b>This rebuilds inventory.</b> Objects are made again with new ids.</div>` : '';
  return html`${banner}<ul>${(p.sum || []).map((i) => html`<li class="${i.note ? 'note' : ''}">${rich(i.t)}</li>`)}</ul>`;
}

export function goButtons(F) {
  const later = F.when === 'later' && F.at;
  const danger = dangerOf(F.checked) && F.checked.extra && F.text === F.checkedText;
  return html`<button type="button" class="lat-btn ${danger ? 'lat-btn--danger' : 'lat-btn--primary'}" data-act="yApply" id="go" ${F._busy ? raw('disabled') : ''}>${F._busy ? 'Working…' : (danger ? 'Apply and remove…' : 'Apply this configuration') + (later ? ` at ${timeText(F.at)}` : '')}</button>${btn('Discard my edits', 'yDiscard', '', { disabled: F.text === F.base })}${lbtn('Cancel', '/home')}`;
}

export function problemList(F) {
  const probs = problemsOf(F.checked);
  if (!probs.length) return '';
  return html`<ul class="y-errs">${probs.map((e) => html`<li><span class="where">Line ${e.line}${e.key ? `, ${e.key}` : ''}</span><span>${e.msg}</span>${btn('Go to line', 'yLine', '', { l: e.line })}</li>`)}</ul>`;
}

// the parts of the page that follow the text, redrawn in place while typing
// so the editor itself is never replaced under the cursor
function refresh(ctx) {
  if (typeof document === 'undefined' || !document.getElementById) return;
  const F = ctx.F;
  const set = (id, h) => { const el = document.getElementById(id); if (el) el.innerHTML = String(h); };
  set('y-gut', gutter(F));
  set('sum', summary(F));
  set('y-errs', problemList(F));
  set('gowrap', goButtons(F));
  ctx.holdChanges?.(document.getElementById('gowrap'));
  const st = document.getElementById('y-st');
  if (st) st.outerHTML = String(status(F));
  sync();
}

function sync() {
  if (typeof document === 'undefined' || !document.getElementById) return;
  const t = document.getElementById('y-ta'), g = document.getElementById('y-gut');
  if (t && g) g.scrollTop = t.scrollTop;
}
if (typeof document !== 'undefined' && document.addEventListener) {
  document.addEventListener('scroll', (ev) => { if (ev.target && ev.target.id === 'y-ta') sync(); }, true);
}

// checks counts the checks asked for; anything that changes the text counts
// too. An answer is used only if nothing was asked or typed after its
// question: a late one would mark newer text as checked.
let checks = 0;

async function check(ctx) {
  const F = ctx.F, text = F.text, mine = ++checks;
  const plan = await api('/task/config/preview', { body: { params: { yaml: text, base: F.print } } });
  if (mine !== checks || ctx.F !== F || F.text !== text) return null;
  F.checked = plan;
  F.checkedText = text;
  return plan;
}

const screen = {
  // poll: the shell reloads the screen every few seconds unless someone is
  // typing or a box is open, so a clean editor follows a change made by a
  // timer or another screen (see load), and Download gives what is served
  title: 'Configuration as YAML', tab: 'home', poll: true,
  async load(ctx) {
    const form = await api('/task/config');
    const F = ctx.F;
    // an editor nobody has typed in follows the configuration, also when it
    // changed while the page was open (a scheduled change, Do it now)
    if (F.text === undefined || (F.text === F.base && F.print !== form.values.base)) {
      F.text = form.values.yaml; F.base = form.values.yaml; F.print = form.values.base;
      F.checked = null; F.from = ''; rev++;
    }
    return { form };
  },
  render(ctx, d) {
    const F = ctx.F, form = d.form;
    return html`<div class="m-page"><div class="m-crumb">${link('Home', '/home')} ${raw('&rsaquo;')} Configuration as YAML</div>
      <div class="m-head"><div><h1>Configuration as YAML</h1><p class="sub">${form.intro}</p></div>
        <div class="acts">${btn('Download', 'yDownload')}${btn('Upload a file…', 'yPick')}<input type="file" id="y-file" class="m-file" accept=".yaml,.yml,text/yaml,text/plain" tabindex="-1" aria-hidden="true"></div></div>
      <div class="lat-banner lat-banner--info"><b>This is also how a scenario file is applied.</b> A file given to the simulator with -scenario becomes the configuration the first time it starts, and again whenever that file changes. Any other time, a new file is applied here: upload it, read what will happen, and apply it, Right away or Later today.</div>
      <form class="m-task" novalidate><section class="lat-card">
        <div class="y-tools"><button type="button" class="lat-btn lat-btn--primary" data-act="yValidate" id="b-validate">Validate</button>${status(F)}${F.from ? html`<span class="m-small">Loaded from <code>${F.from}</code>. Nothing is applied until you press Apply.</span>` : ''}</div>
        <div class="y-ed"><div class="y-gut" id="y-gut" aria-hidden="true">${gutter(F)}</div><textarea class="y-ta" id="y-ta" data-keep="${rev}" spellcheck="false" autocomplete="off" autocapitalize="off" aria-label="The configuration as YAML" aria-describedby="y-help">${F.text}</textarea></div>
        <p class="m-small" id="y-help" style="margin-top:6px">Two spaces per level. Tab leaves the editor. To remove a cluster, list it under removed: and delete its own entry under clusters:, if it has one.</p>
        <p class="m-small" style="margin-top:4px">Sign-in accounts and the certificate are not in this document. The deployment sets them, and the ${link('Users', '/users')} and ${link('Security', '/security')} screens change them.</p>
        <div id="y-errs">${problemList(F)}</div></section>
      <section class="lat-card m-sum"><h2>What will happen</h2><div id="sum">${summary(F)}</div>${whenBox(ctx, F, form)}
        <div class="m-go" id="gowrap">${goButtons(F)}</div></section></form></div>`;
  },
  // HTML drops a textarea's first newline, so a document that starts with a
  // blank line would sit one line off its gutter and its problems: the text
  // is set through the element itself
  after(ctx) {
    const t = typeof document !== 'undefined' && document.getElementById ? document.getElementById('y-ta') : null;
    if (t && ctx && ctx.F && typeof ctx.F.text === 'string' && t.value !== ctx.F.text) t.value = ctx.F.text;
    sync();
  },
  input(ctx, el) {
    const F = ctx.F;
    if (el.id === 'y-ta') {
      F.text = el.value; F.checked = null; checks++;
      refresh(ctx);
      return;
    }
    const k = el.dataset.f;
    if (!k) return;
    F[k] = el.value;
    if (F._err) delete F._err.at;
    ctx.rerender();
  },
  change(ctx, el) {
    if (el.id !== 'y-file' || !el.files || !el.files[0]) return;
    const file = el.files[0], limit = ctx.data.form.options.limit;
    el.value = '';
    if (file.size > limit) {
      ctx.say('bad', tooLarge(file.name, file.size, limit));
      ctx.rerender();
      return;
    }
    const reader = new FileReader();
    reader.onload = async () => {
      const F = ctx.F;
      F.text = String(reader.result); F.from = file.name; F.checked = null; rev++;
      await screen.actions.yValidate(ctx);
    };
    reader.readAsText(file);
  },
  actions: {
    async yValidate(ctx) {
      const asked = checks + 1;
      let plan;
      try { plan = await check(ctx); } catch (e) {
        if (asked !== checks) return;
        ctx.say('bad', `**Not checked.** ${e.message}`);
      }
      // an answer to an earlier question, or to text changed since, is
      // dropped, and focus stays where the person is now
      if (plan === null) return;
      ctx.rerender();
      const b = document.getElementById('b-validate'); if (b) b.focus();
    },
    yLine(ctx, el) {
      const l = +el.dataset.l, t = document.getElementById('y-ta');
      if (!t) return;
      const all = t.value.split('\n');
      const start = all.slice(0, l - 1).reduce((a, x) => a + x.length + 1, 0);
      t.focus();
      t.setSelectionRange(start, start + (all[l - 1] || '').length);
      const lh = parseFloat(getComputedStyle(t).lineHeight) || 20;
      t.scrollTop = Math.max(0, (l - 5) * lh);
      sync();
    },
    yDiscard(ctx) {
      const F = ctx.F;
      F.text = F.base; F.checked = null; F.from = ''; rev++; checks++;
      ctx.rerender();
    },
    yPick() { const f = document.getElementById('y-file'); if (f) f.click(); },
    yDownload(ctx) {
      const a = document.createElement('a');
      a.href = URL.createObjectURL(new Blob([ctx.F.text], { type: 'text/yaml' }));
      a.download = 'vcsim-config.yaml';
      document.body.appendChild(a); a.click(); a.remove();
      setTimeout(() => URL.revokeObjectURL(a.href), 1000);
    },
    async yApply(ctx) {
      await apply(ctx);
    },
  },
};

// apply sends the document. After the removal box has been answered yes it
// sends the very request the box was about (sent), marked confirmed, not one
// built again from the editor or the time, which may have moved on.
async function apply(ctx, sent) {
  const F = ctx.F;
  let body = sent;
  if (!body) {
    let plan;
    try { plan = await check(ctx); } catch (e) { ctx.say('bad', `**Not checked.** ${e.message}`); ctx.rerender(); return; }
    if (plan === null) return; // the text changed while it was checked: nothing is sent
    if (problemsOf(plan).length) {
      ctx.rerender();
      const b = document.querySelector('.y-errs .lat-btn'); if (b) b.focus();
      return;
    }
    if (plan.idle) {
      ctx.rerender();
      await ctx.dialog({ title: 'Nothing to apply', body: html`<p>The document is the same as the current configuration.</p>` });
      return;
    }
    body = { params: { yaml: F.text, base: F.print } };
    if (F.when === 'later') {
      if (!F.at) { F._err = { at: 'There is no time left today to pick. Choose Right away.' }; ctx.rerender(); return; }
      body.at = F.at;
    }
    // one name per change, kept until its answer arrives: a second press
    // after a lost answer does not apply or schedule the document twice
    named(F, body);
  }
  const later = !!body.at;
  F._busy = true; ctx.rerender(); ctx.refreshHome?.();
  let r;
  try { r = await api('/task/config', { body }); } catch (e) {
    F._busy = false;
    const told = unanswered(F, body, e);
    ctx.say('bad', e.status && e.status < 500 ? `**Not applied.** ${told}` : `**No answer.** ${told}`);
    ctx.rerender();
    return;
  }
  F._busy = false;
  answered(F);
  if (r.errors) {
    if (r.errors.at) F._err = { at: r.errors.at };
    else if (r.errors._) ctx.say('bad', `**Not applied.** ${r.errors._}`);
    ctx.rerender();
    return;
  }
  if (r.confirm) {
    ctx.rerender();
    const [lead, ...rest] = r.confirm.body;
    const items = rest.filter((t) => t.startsWith('• ')).map((t) => t.slice(2));
    const tail = rest.filter((t) => !t.startsWith('• '));
    const yes = await ctx.confirm({
      title: r.confirm.title, danger: true, ok: later ? `Remove at ${timeText(body.at)}` : r.confirm.ok,
      body: html`<p>${rich(lead)}</p><ul class="m-sum" style="margin:0 0 8px;padding-left:18px;display:grid;gap:5px">${items.map((t) => html`<li>${rich(t)}</li>`)}</ul>${tail.length ? tail.map((t) => html`<p>${rich(t)}</p>`) : html`<p>It happens as soon as you press the button.</p>`}`,
    });
    if (yes) await apply(ctx, { ...body, confirmed: true });
    return;
  }
  if (r.scheduled) {
    ctx.flash = { tone: 'info', text: `**Scheduled for ${timeText(r.scheduled.at)}.** Nothing has changed yet; you can do it now or cancel it from the bar above.`, route: '/config' };
  } else if (r.outcome) {
    ctx.flash = { tone: r.outcome.tone, text: `**${r.outcome.lead || 'Done.'}** ${r.outcome.done}`, route: '/config' };
  } else {
    ctx.flash = null;
  }
  // start again from the configuration as it is now
  for (const k of Object.keys(F)) delete F[k];
  await ctx.reload();
  window.scrollTo(0, 0);
}

export default { screen: () => screen };
