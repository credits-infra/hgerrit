// Home table, search filters, detail header, votes matrix, threads, and override dialog.

import {
  apiBase,
  escapeHTML,
  fetchJSON,
  formatRelTime,
  scoreTagClass,
  stateTagClass,
  writeHeaders
} from './api.js';
import { state } from './state.js';

// Client-side search filter supporting status:, repo:, is:open, is:closed, actor:, and fuzzy text.
export function matchesSearch(item, queryStr) {
  const q = (queryStr || '').trim();
  if (!q) return true;
  const tokens = q.split(/\s+/);
  const stateLower = (item.state || '').toLowerCase();
  const repoLower = (item.repo_name || '').toLowerCase();
  const titleLower = (item.title || '').toLowerCase();
  const idLower = (item.change_id || '').toLowerCase();
  const actors = (item.actors || []).map((a) => a.toLowerCase());

  for (const rawTok of tokens) {
    const tok = rawTok.toLowerCase();
    if (tok.startsWith('status:')) {
      const want = tok.slice(7);
      if (!stateLower.includes(want)) return false;
    } else if (tok.startsWith('repo:')) {
      const want = tok.slice(5);
      if (!repoLower.includes(want)) return false;
    } else if (tok.startsWith('actor:')) {
      const want = tok.slice(6);
      if (!actors.some((a) => a.includes(want))) return false;
    } else if (tok === 'is:open') {
      if (stateLower === 'lgtm' || stateLower === 'closed') return false;
    } else if (tok === 'is:closed') {
      if (stateLower !== 'lgtm' && stateLower !== 'closed') return false;
    } else {
      if (!titleLower.includes(tok) && !idLower.includes(tok) && !repoLower.includes(tok)) {
        return false;
      }
    }
  }
  return true;
}

export function renderChangesTable() {
  const tbody = document.getElementById('changes-body');
  const filtered = state.aggregatedChanges.filter((c) => matchesSearch(c, state.searchQuery));
  document.getElementById('changes-count').textContent = String(filtered.length);

  if (filtered.length === 0) {
    tbody.innerHTML = '<tr><td colspan="7" style="color: var(--color-text-secondary);">No matching changes found.</td></tr>';
    return;
  }

  tbody.innerHTML = filtered.map((c) => {
    const isNH = c.state === 'NEEDS_HUMAN';
    const statusLabel = c.state === 'IN_REVIEW' ? `${c.state} (${c.votes_received}/${c.quorum})` : c.state;
    const vBadge = c.verified_score > 0
      ? '<span class="tag tag-success">+1</span>'
      : c.verified_score < 0
        ? '<span class="tag tag-error">-1</span>'
        : '<span class="tag">-</span>';
    const crNum = Number.parseInt(c.cr_summary, 10);
    const crBadge = c.cr_summary
      ? `<span class="${scoreTagClass(Number.isNaN(crNum) ? 0 : crNum)}">${escapeHTML(c.cr_summary)}</span>`
      : '<span class="tag">-</span>';
    const hash = `#/repo/${encodeURIComponent(c.repo_id)}/change/${encodeURIComponent(c.change_id)}`;

    return `<tr class="change-row ${isNH ? 'needs-human-row' : ''}" data-href="${hash}">
      <td data-label="Subject / ID">
        <a class="subject-link" href="${hash}">${escapeHTML(c.title)}</a>
        <span class="mono" style="color: var(--color-text-secondary); margin-left: 6px;">${escapeHTML(c.change_id)}</span>
      </td>
      <td data-label="Repo" class="mono">${escapeHTML(c.repo_name)}</td>
      <td data-label="Status"><span class="${stateTagClass(c.state)}">${escapeHTML(statusLabel)}</span></td>
      <td data-label="PS" class="mono">ps${c.current_ps}</td>
      <td data-label="V">${vBadge}</td>
      <td data-label="CR">${crBadge}</td>
      <td data-label="Updated">${escapeHTML(formatRelTime(c.updated_at))}</td>
    </tr>`;
  }).join('');

  tbody.querySelectorAll('tr.change-row').forEach((row) => {
    row.addEventListener('click', (e) => {
      if (e.target.closest('a')) return;
      window.location.hash = row.dataset.href;
    });
  });
}

export function renderDetailHeader(detail, payload) {
  const ch = detail.change;
  document.getElementById('page-title').textContent = ch.title;
  document.getElementById('change-id-badge').textContent = ch.id;
  const st = document.getElementById('state-badge');
  st.textContent = ch.state;
  st.className = stateTagClass(ch.state);
  document.getElementById('round-badge').textContent = `Round ${ch.round}/${detail.max_rounds}`;

  const rb = document.getElementById('repo-badge');
  rb.textContent = payload.repo_name || state.activeRepoID;
  rb.hidden = false;
  document.getElementById('mode-badge').textContent = 'DAEMON (SSE)';

  const changeKey = `${state.activeRepoID}:${ch.id}`;
  const isSameChange = changeKey === state.lastHeaderChangeKey;
  const prevLatestPS = state.lastHeaderCurrentPS;
  state.lastHeaderChangeKey = changeKey;
  state.lastHeaderCurrentPS = ch.current_ps;

  const fromSel = document.getElementById('from-ps');
  const toSel = document.getElementById('to-ps');
  const prevFrom = isSameChange ? fromSel.value : '';
  const prevTo = isSameChange ? toSel.value : '';

  fromSel.innerHTML = '<option value="0">Base</option>';
  toSel.innerHTML = '';
  for (const ps of (detail.patchsets || [])) {
    fromSel.innerHTML += `<option value="${ps.ps_num}">PS${ps.ps_num}</option>`;
    toSel.innerHTML += `<option value="${ps.ps_num}">PS${ps.ps_num}</option>`;
  }
  fromSel.value = (prevFrom && [...fromSel.options].some((o) => o.value === prevFrom)) ? prevFrom : '0';
  const trackingLatest = isSameChange && prevTo && ch.current_ps > prevLatestPS && Number(prevTo) === prevLatestPS;
  if (trackingLatest && ch.current_ps > 0) {
    toSel.value = String(ch.current_ps);
  } else if (prevTo && [...toSel.options].some((o) => o.value === prevTo)) {
    toSel.value = prevTo;
  } else if (ch.current_ps > 0) {
    toSel.value = String(ch.current_ps);
  }
}

export function renderVotes(detail, onReloadDetail) {
  const tbody = document.getElementById('votes-body');
  const votes = detail.votes || [];
  const runs = detail.reviewer_runs || [];
  const currentPS = detail.change.current_ps;

  let html = '';
  for (const v of votes) {
    html += `<tr>
      <td class="mono">PS${v.ps_num}</td>
      <td class="mono">${escapeHTML(v.actor)}</td>
      <td>${escapeHTML(v.axis)}</td>
      <td><span class="${scoreTagClass(v.score)}">${v.score > 0 ? '+' + v.score : v.score}</span></td>
      <td>${escapeHTML(v.description)}</td>
      <td></td>
    </tr>`;
  }
  for (const r of runs) {
    const hasReviewVote = votes.some((v) => v.ps_num === r.ps_num && v.actor === r.actor && v.axis === 'Code-Review');
    if (r.ps_num === currentPS && r.driver !== 'verified' && !r.skipped && r.status !== 'DONE' && !hasReviewVote) {
      html += `<tr>
        <td class="mono">PS${r.ps_num}</td>
        <td class="mono">${escapeHTML(r.actor)}</td>
        <td>Code-Review</td>
        <td><span class="tag">${escapeHTML(r.status)}</span></td>
        <td>Awaiting vote</td>
        <td><button type="button" class="btn btn-sm skip-btn" data-actor="${escapeHTML(r.actor)}">Skip</button></td>
      </tr>`;
    }
  }
  tbody.innerHTML = html || '<tr><td colspan="6">No votes recorded yet.</td></tr>';
  tbody.querySelectorAll('.skip-btn').forEach((btn) => {
    btn.addEventListener('click', async () => {
      try {
        await fetchJSON(`${apiBase()}/reviewer-skip`, {
          method: 'POST',
          headers: writeHeaders(),
          body: JSON.stringify({ actor: btn.dataset.actor })
        });
        await onReloadDetail(false);
      } catch (err) {
        alert(err.message);
      }
    });
  });
}

function renderThreadCard(t, isResolved) {
  const repliesHTML = (t.replies || []).map((rep) => `
    <div class="reply-box">
      <strong>${escapeHTML(rep.author)}</strong> (${escapeHTML(rep.role)}): ${escapeHTML(rep.body)}
      ${rep.counterexample ? `<div class="mono" style="color: #cf1322;">Counterexample: ${escapeHTML(rep.counterexample)}</div>` : ''}
    </div>
  `).join('');
  const triageNote = t.triage_decision
    ? `<div style="margin-top: 6px; font-size: 12px; color: var(--color-text-secondary);">Triage: <strong>${escapeHTML(t.triage_decision)}</strong> ${escapeHTML(t.triage_rationale)} ${t.triage_evidence ? '(Evidence: ' + escapeHTML(t.triage_evidence) + ')' : ''}</div>`
    : '';
  return `<article class="thread-item ${isResolved ? 'resolved' : 'unresolved'}">
    <div class="thread-head">
      <span class="mono">PS${t.ps_num} · ${escapeHTML(t.file_path)}:${t.line} · by ${escapeHTML(t.author)}</span>
      <span class="tag">${escapeHTML(t.status)}</span>
    </div>
    <div>${escapeHTML(t.body)}</div>
    ${triageNote}
    ${repliesHTML}
  </article>`;
}

export function renderThreads(detail) {
  const unresolvedEl = document.getElementById('unresolved-threads');
  const resolvedEl = document.getElementById('resolved-threads');
  const resolvedSummary = document.getElementById('resolved-summary');

  const unresolved = [];
  const resolved = [];
  for (const th of (detail.threads || [])) {
    if (th.status === 'RESOLVED' || th.status === 'WONTFIX') {
      resolved.push(th);
    } else {
      unresolved.push(th);
    }
  }

  unresolvedEl.innerHTML = unresolved.length
    ? unresolved.map((t) => renderThreadCard(t, false)).join('')
    : '<div style="color: var(--color-text-secondary);">No unresolved threads.</div>';
  resolvedSummary.textContent = `Resolved Threads (${resolved.length})`;
  resolvedEl.innerHTML = resolved.map((t) => renderThreadCard(t, true)).join('');
}

export function setupOverrideDialog(announcer, onReloadDetail) {
  const descInput = document.getElementById('override-desc');
  function syncDescAria(announce = false) {
    const invalid = !descInput.validity.valid;
    const interacted = descInput.matches(':user-invalid') || descInput.classList.contains('user-invalid-fallback');
    if (interacted && invalid) {
      descInput.setAttribute('aria-invalid', 'true');
      descInput.setAttribute('aria-describedby', descInput.dataset.error);
      if (announce) announcer.textContent = 'Human-Override description is required.';
    } else {
      descInput.setAttribute('aria-invalid', 'false');
      descInput.removeAttribute('aria-describedby');
      announcer.textContent = '';
    }
  }
  descInput.addEventListener('blur', () => {
    if (!CSS.supports('selector(:user-invalid)')) {
      descInput.classList.toggle('user-invalid-fallback', !descInput.validity.valid);
    }
    syncDescAria(true);
  });
  descInput.addEventListener('input', () => {
    if (descInput.classList.contains('user-invalid-fallback')) {
      descInput.classList.toggle('user-invalid-fallback', !descInput.validity.valid);
    }
    syncDescAria(false);
  });

  const dialog = document.getElementById('confirm-dialog');
  function openOverrideDialog(score) {
    if (!descInput.checkValidity()) {
      descInput.classList.add('user-invalid-fallback');
      syncDescAria(true);
      descInput.focus();
      return;
    }
    state.pendingScore = score;
    document.getElementById('confirm-body').textContent =
      `Submit Human-Override ${score > 0 ? '+1 (Force LGTM)' : '-1 (Force EXECUTOR_FIXING)'} with description: "${descInput.value.trim()}"?`;
    dialog.returnValue = '';
    dialog.showModal();
  }

  document.getElementById('btn-approve').addEventListener('click', () => openOverrideDialog(1));
  document.getElementById('btn-reject').addEventListener('click', () => openOverrideDialog(-1));

  dialog.addEventListener('close', async () => {
    const choice = dialog.returnValue;
    dialog.returnValue = '';
    if (choice !== 'confirm') return;
    try {
      const res = await fetchJSON(`${apiBase()}/override`, {
        method: 'POST',
        headers: writeHeaders(),
        body: JSON.stringify({
          score: state.pendingScore,
          description: descInput.value.trim()
        })
      });
      document.getElementById('status-banner-text').textContent = res.auto_close
        ? `Human-Override applied (state: ${res.change.state}). Arbitration server has exited.`
        : `Human-Override applied (state: ${res.change.state}).`;
      document.getElementById('status-banner').classList.add('show');
      descInput.value = '';
      descInput.classList.remove('user-invalid-fallback');
      syncDescAria(false);
      if (!res.auto_close) {
        await onReloadDetail(false);
      }
    } catch (err) {
      alert('Override failed: ' + err.message);
    }
  });
}
