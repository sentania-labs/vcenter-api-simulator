// The read cards and questions for the shared rightsizing task.
import { html, raw, badge, btn, card, join, link, lbtn, list, num, plural, table } from './lib.js';

const roles = [
  ['idle', 'Idle', 'CPU well under 100 MHz, almost no disk or network I/O.'],
  ['poweredOff', 'Powered off', 'Built powered off and left off.'],
  ['oversized', 'Oversized', '8 vCPU and 32 GiB, using a few percent of it.'],
  ['undersized', 'Undersized', 'CPU flat out with ready time; memory full and swapping.'],
  ['oldSnapshots', 'Old snapshots', 'One snapshot, dated days before the simulator started.'],
];
const pinRoles = [...roles.map(([key, name]) => key === 'oldSnapshots' ? ['oldSnapshot', 'Old snapshot'] : [key, name]), ['normal', 'Normal (no role)']];
const pinNames = Object.fromEntries(pinRoles);
const currentRole = (role) => !role ? 'VM no longer exists' : role === 'normal' ? 'No role' : pinNames[role];
const countKey = (key) => key === 'oldSnapshots' ? 'oldSnapshot' : key;
const total = (shares) => roles.reduce((sum, [key]) => sum + (shares[key] || 0), 0);
const range = (age) => `${num(age.min)} to ${num(age.max)} days`;
const countLabel = 'VMs with this role';
const pinCountNote = (n) => n ? html`<p class="m-small" style="margin-top:4px">Counts include ${num(n)} pinned VMs.</p>` : '';

function sharesTable(shares, counts, vms) {
  const cols = [{ h: 'Role', k: 'role' }, { h: 'Share of VMs', k: 'share', cls: 'num' }];
  if (counts) cols.push({ h: countLabel, k: 'count', cls: 'num' });
  const rows = roles.map(([key, name]) => ({ role: name, share: html`<b>${shares[key] || 0}%</b>`, count: counts && html`<b>${num(counts[countKey(key)])}</b>` }));
  rows.push({ _cls: 'rs-sum', role: 'Total', share: html`<b>${total(shares)}%</b> of 100`, count: counts && html`<b>${num(vms - (counts.normal || 0))}</b> of ${num(vms)}` });
  return html`<div class="rs-ro">${table(cols, rows)}</div>`;
}

export function defaultsCard(ctx, d) {
  const following = d.rows.filter((c) => c.followRightsizing);
  const vms = following.reduce((sum, c) => sum + c.vms, 0);
  return card('Rightsizing defaults', html`<p class="m-small" style="margin-bottom:8px">The share of VMs each cluster gives a lasting role that capacity tools look for. A cluster follows these until you give it its own shares on its page.</p>
    ${sharesTable(d.rightsizingDefaults || {})}
    <dl class="m-kv rs-kv"><dt>Old snapshots</dt><dd>dated ${range(d.rightsizingAge)} back</dd>
      <dt>Followed by</dt><dd>${following.length ? `${plural(following.length, 'cluster')} (${plural(vms, 'VM')}): ${list(following.map((c) => `${c.name} in ${c.dc}`))}` : 'No cluster. Every cluster has its own shares.'}</dd></dl>
    <div class="m-row" style="margin-top:10px">${lbtn('Change the defaults', '/clusters/rightsizing')} ${link('Edit as YAML', '/config')}</div>`, ctx.mark('rightsizing', 'defaults') ? badge('ok', 'Just changed') : '');
}

export function rightsizingCard(ctx, c) {
  const r = c.rightsizing, shares = r.shares || {}, normal = r.counts.normal || 0;
  const go = html`${lbtn('Change rightsizing', `/cluster/${c.key}/rightsizing`)} ${link('Edit as YAML', '/config')}`;
  const aside = html`${ctx.mark('rightsizing', c.key) ? html`${badge('ok', 'Just changed')} ` : ''}${r.follow ? badge('', 'Follows the defaults') : badge('accent', 'Its own shares')}`;
  if (!total(shares) && !r.pins.length) {
    return card('Rightsizing', html`<div class="m-empty"><h3>No VM here has a rightsizing role</h3><p>${r.follow ? 'The defaults give every role 0%' : 'This cluster has its own shares, all 0%'}, and no VM is pinned, so all ${plural(c.vms, 'VM')} carry the usual load. Give a role a share to have VMs a capacity tool flags as idle, oversized and so on.</p>${go}</div>`, aside);
  }
  return card('Rightsizing', html`<p class="m-small" style="margin-bottom:8px">${r.follow ? html`Follows the ${link('defaults', '/clusters')}` : 'Its own shares'}. A share of the VMs is given a lasting role that capacity tools look for; each VM keeps its role across restarts.</p>
    ${sharesTable(shares, r.counts, c.vms)}
    ${pinCountNote(r.pins.filter((vm) => vm.role).length)}
    <dl class="m-kv rs-kv"><dt>Old snapshots</dt><dd>dated ${range(r.age)} back</dd>
      <dt>Pinned VMs</dt><dd>${r.pins.length ? join(r.pins.map((vm) => html`<code>${vm.name}</code> ${pinNames[vm.pin].toLowerCase()}${vm.role ? '' : ' (VM no longer exists)'}`), ', ') : 'None'}</dd>
      <dt>Without a role</dt><dd>${normal ? `${plural(normal, 'VM')}, carrying a normal load. Activity may power them off and back them up.` : c.vms ? html`None. ${badge('warn', 'Activity skips this cluster')} Activity never powers off or backs up a VM with a role.` : 'None. This cluster has no VMs.'}</dd></dl>
    <div class="m-row" style="margin-top:10px">${go}</div>`, aside);
}

function shareError(value) {
  if (/^-/.test(value)) return 'A share cannot be below 0%.';
  if (/^\d*[.,]\d+$/.test(value)) return 'A whole percent only, for example 15.';
  if (!/^\d+$/.test(value)) return 'Type a whole number from 0 to 100.';
  return +value > 100 ? 'At most 100%.' : '';
}

function ageError(value) {
  if (!value) return 'Type a number of days from 1 to 3,650.';
  if (/^\d*[.,]\d+$/.test(value)) return 'Whole days only.';
  return !/^\d+$/.test(value) || +value < 1 || +value > 3650 ? 'From 1 to 3,650 days.' : '';
}

export function readRightsizing(F, O) {
  const values = F.follow ? O.defaults : F, errors = {}, shares = {};
  for (const [key] of roles) {
    const value = String(values[key] ?? '').trim(), error = shareError(value);
    if (error) errors[key] = error;
    shares[key] = error ? 0 : +value;
  }
  const sum = total(shares);
  if (!Object.keys(errors).length && sum > 100) errors.total = `The shares add up to ${sum}%. Together they can be 100% at most, so take ${sum - 100} off one or more.`;
  for (const key of ['min', 'max']) {
    const error = ageError(String(values[key] ?? '').trim());
    if (error) errors[key] = error;
  }
  if (!errors.min && !errors.max && +values.min > +values.max) errors.min = `The youngest is older than the oldest. Make it ${num(values.max)} days or less, or raise the oldest.`;
  const stale = O.pins?.find((vm) => !vm.role && F.pins?.[vm.number]);
  if (stale) errors.pins = `${stale.name} no longer exists in this cluster. Remove its pin to save.`;
  return { shares, sum, age: { min: +values.min, max: +values.max }, errors };
}

export function changeRightsizing(F, O, action, number) {
  if (action === 'rsFollow') {
    F.follow = !F.follow;
    return;
  }
  const pins = { ...F.pins };
  if (action === 'rsUnpin') {
    delete pins[number];
  } else {
    const vm = O.vms.find((v) => String(v.number) === String(number));
    if (!vm || pins[vm.number] || !Object.hasOwn(pinNames, F._pinRole)) return;
    pins[vm.number] = F._pinRole;
  }
  F.pins = pins;
}

const hint = (key, message) => message ? html`<span class="lat-hint lat-hint--bad" id="e-${key}" role="alert">${message}</span>` : '';
const input = (key, label, F, errors) => html`<input class="lat-input ${errors[key] ? 'bad' : ''}" id="f-${key}" data-f="${key}" value="${F[key]}" inputmode="numeric" autocomplete="off" aria-label="${label}" ${errors[key] ? html`aria-invalid="true" aria-describedby="e-${key}"` : ''}>`;

function pinsTable(F, O, error) {
  const pins = F.pins || {}, pinned = [...O.vms, ...O.pins.filter((vm) => !vm.role)].filter((vm) => pins[vm.number]);
  const free = O.vms.filter((vm) => !pins[vm.number]);
  if (!free.some((vm) => vm.number === +F._pinVM)) F._pinVM = free[0]?.number ?? '';
  F._pinRole ??= 'undersized';
  const rows = pinned.map((vm) => ({
    vm: html`<code>${vm.name}</code>`, pin: pinNames[pins[vm.number]], role: currentRole(vm.role),
    act: btn('Remove', 'rsUnpin', '', { n: vm.number, 'aria-label': `Remove pin on ${vm.name}` }),
  }));
  return html`${rows.length ? table([{ h: 'VM', k: 'vm' }, { h: 'Pinned to', k: 'pin' }, { h: 'Role now', k: 'role' }, { h: '', k: 'act', cls: 'act' }], rows)
    : html`<p class="m-muted" style="font-size:13.5px">No VM is pinned. A pin sets one VM to a role, or to no role, whatever the shares say.</p>`}
    ${hint('pins', error)}
    ${free.length ? html`<div class="rs-pinadd"><div><label for="f-pinVM">VM</label><select class="lat-select" id="f-pinVM" data-f="_pinVM">${free.map((vm) => html`<option value="${vm.number}" ${vm.number === +F._pinVM ? raw('selected') : ''}>${vm.name} (${currentRole(vm.role).toLowerCase()} now)</option>`)}</select></div>
      <div><label for="f-pinRole">Pin it to</label><select class="lat-select" id="f-pinRole" data-f="_pinRole">${pinRoles.map(([key, name]) => html`<option value="${key}" ${F._pinRole === key ? raw('selected') : ''}>${name}</option>`)}</select></div>
      ${btn('Add pin', 'rsPin')}</div>` : html`<p class="m-small">${O.vms.length ? 'Every VM in this cluster is pinned.' : 'There are no VMs to pin in this cluster.'}</p>`}`;
}

export function rightsizingFields(F, O, plan) {
  const { shares, sum, age, errors: local } = readRightsizing(F, O), errors = { ...local, ...F._err };
  const isCluster = Boolean(F.cluster), vms = isCluster ? O.vms.length : O.vmCount;
  const counts = plan?.extra?.counts;
  const rows = roles.map(([key, name, description]) => {
    const error = errors[key], count = counts?.[countKey(key)] || 0;
    const changed = counts && count !== (O.counts[countKey(key)] || 0);
    const preview = !isCluster && !O.following ? 'none follow' : counts ? html`<b>${num(count)}</b> of ${num(vms)}` : '—';
    return html`<div class="c ${error ? 'has-err-row' : ''}"><div class="r">${name}</div><div class="w">${description}</div></div>
      <div class="c num ${error ? 'has-err-row' : ''}">${F.follow ? html`<span class="v">${shares[key]}%</span>` : html`<span class="rs-in">${input(key, `${name}, percent of VMs`, F, errors)}<span aria-hidden="true">%</span></span>`}</div>
      <div class="c num cnt ${error ? 'has-err-row' : ''} ${changed ? 'chg' : ''}"><span>${preview}</span></div>
      ${error ? html`<div class="c err">${hint(key, name + ': ' + error)}</div>` : ''}`;
  });
  const follow = html`<div class="rs-follow"><button type="button" class="m-switch ${F.follow ? 'on' : ''}" role="switch" aria-checked="${Boolean(F.follow)}" data-act="rsFollow" id="sw-follow"><i></i><span>Follow the defaults</span></button>
    <span class="m-small">${F.follow ? html`The shares and snapshot age below are the ${link('defaults', '/clusters')}. Turn this off to give ${O.name} its own; they replace the defaults as a group.` : 'This cluster has its own shares and snapshot age. Turn this on to follow the defaults again; your numbers here are dropped.'}</span></div>`;
  return html`<div class="rs-sec"><h3>${isCluster ? 'Share of VMs given each role' : 'Default share of VMs given each role'}</h3>
    ${isCluster ? follow : ''}
    <div class="rs-grid"><div class="h">Role</div><div class="h num">Share of VMs</div><div class="h num">${countLabel}</div>${rows}</div>
    <div class="rs-meter ${sum > 100 ? 'over' : ''}" aria-hidden="true">${roles.filter(([key]) => shares[key]).map(([key]) => html`<i style="width:${shares[key] * 100 / Math.max(100, sum)}%"></i>`)}</div>
    <div class="rs-total"><span><b>Total ${sum} of 100%</b></span><span class="left">${sum > 100 ? `${sum - 100}% too much` : `${100 - sum}% left${counts ? `: ${plural(counts.normal || 0, 'VM')} of ${num(vms)} without a role` : ''}`}</span></div>
    ${hint('total', errors.total)}
    ${isCluster ? pinCountNote(O.vms.filter((vm) => F.pins?.[vm.number]).length) : ''}
    <p class="m-small">${isCluster ? `Shares are whole percent of this cluster's VMs. With ${plural(vms, 'VM')} the counts are near the shares rather than exact, and changing one share can move VMs between that role and the ones below it.` : `Whole percent of each cluster's VMs. Counts cover the ${plural(O.following, 'cluster')} that follow the defaults.`}</p></div>
    <div class="rs-sec"><h3>${isCluster ? 'Old snapshot age' : 'Default old snapshot age'}</h3>
    ${F.follow ? html`<p class="m-small">From the defaults: dated <b>${range(age)}</b> back.</p>` : html`<div class="rs-age"><label for="f-min">Dated between</label>${input('min', 'Youngest, in days', F, errors)}<span>days and</span>${input('max', 'Oldest, in days', F, errors)}<span>days back</span></div>
      ${hint('min', errors.min)}${hint('max', errors.max && `Oldest: ${errors.max}`)}
      <span class="lat-hint">From 1 to 3,650 days.${isCluster ? ' Each old snapshot gets an age in this range, counted from when the simulator started.' : ''}</span>`}</div>
    ${isCluster ? html`<div class="rs-sec"><h3>Pinned VMs</h3>${pinsTable(F, O, errors.pins)}</div>` : ''}`;
}
