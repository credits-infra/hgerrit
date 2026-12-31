// Execution & Logs cards, collapsible Steps/Raw Log drawer, and live hydration.

import { apiBase, escapeHTML, fetchJSON, formatSignedScore, scoreTagClass } from './api.js';
import { state } from './state.js';
import {
  HYDRATE_ERROR_RETRY_MS,
  MAX_HYDRATE_RETRIES,
  RAW_LOG_TRUNC_NOTICE,
  allocRawVersion,
  applyHydrateSnapshotToStream,
  clearHydrateRetryTimer,
  formatStreamRawDisplay,
  getOrCreateRunStream as getOrCreateStreamEntry,
  shouldScheduleHydrateRetry
} from './stream-state.js';

let runDurationTimer = null;

export function formatRunDuration(run, nowMs = Date.now()) {
  const statusUpper = String(run?.status || '').toUpperCase();
  if (statusUpper === 'RUNNING' && run?.started_at) {
    const startedMs = Date.parse(run.started_at);
    if (!Number.isNaN(startedMs)) {
      return `${Math.floor(Math.max(0, nowMs - startedMs) / 1000)}s`;
    }
  }
  const durationMs = Math.max(0, Number(run?.duration_ms) || 0);
  return (durationMs / 1000).toFixed(1) + 's';
}

export function stopRunDurationTimer() {
  if (runDurationTimer !== null) {
    clearInterval(runDurationTimer);
    runDurationTimer = null;
  }
}

function getActiveRunningCards(container) {
  if (!container) return [];
  return [...container.querySelectorAll('.run-card[data-run-status="RUNNING"][data-started-at]')].filter((card) => {
    const startedAt = card.dataset.startedAt || '';
    return startedAt && !Number.isNaN(Date.parse(startedAt));
  });
}

function refreshRunningDurations() {
  const container = document.getElementById('runs-container');
  const cards = getActiveRunningCards(container);
  let active = 0;
  const nowMs = Date.now();
  for (const card of cards) {
    const tag = card.querySelector('.run-duration-tag');
    if (tag) {
      tag.textContent = formatRunDuration({ status: 'RUNNING', started_at: card.dataset.startedAt }, nowMs);
      active += 1;
    }
  }
  if (active === 0) {
    stopRunDurationTimer();
  }
}

function syncRunDurationTimer() {
  const container = document.getElementById('runs-container');
  if (getActiveRunningCards(container).length === 0) {
    stopRunDurationTimer();
    return;
  }
  if (runDurationTimer === null) {
    runDurationTimer = setInterval(refreshRunningDurations, 1000);
  }
}

export function getOrCreateRunStream(key) {
  return getOrCreateStreamEntry(state.runStreams, key);
}

function stepStatusBadgeClass(stStatus) {
  if (stStatus === 'error') return 'tag tag-error';
  if (stStatus === 'running') return 'tag tag-info';
  return 'tag tag-success';
}

function createStepDetailsElement(key, st) {
  const det = document.createElement('details');
  det.className = 'step-item' + (st.status === 'error' ? ' error' : '');
  det.dataset.stepId = st.id;
  const stepKey = `${key}::${st.id}`;
  det.open = state.expandedSteps.has(stepKey);

  const sum = document.createElement('summary');
  sum.className = 'step-summary';

  const statusTag = document.createElement('span');
  statusTag.className = stepStatusBadgeClass(st.status);
  statusTag.textContent = String(st.status || 'done').toUpperCase();

  const kindTag = document.createElement('span');
  kindTag.className = 'tag';
  kindTag.textContent = st.kind || 'step';

  const titleSpan = document.createElement('span');
  titleSpan.className = 'step-summary-title';
  titleSpan.textContent = st.title || st.id;

  sum.appendChild(statusTag);
  sum.appendChild(kindTag);
  sum.appendChild(titleSpan);

  if (st.duration_ms > 0) {
    const durTag = document.createElement('span');
    durTag.className = 'tag';
    durTag.textContent = (st.duration_ms / 1000).toFixed(2) + 's';
    sum.appendChild(durTag);
  }

  det.appendChild(sum);
  const body = document.createElement('pre');
  body.className = 'step-body';
  body.textContent = st.content || st.summary || '(no detail)';
  det.appendChild(body);

  det.addEventListener('toggle', () => {
    if (det.open) {
      state.expandedSteps.add(stepKey);
    } else {
      state.expandedSteps.delete(stepKey);
    }
  });
  return det;
}

function runStatusMeta(statusUpper) {
  if (statusUpper === 'RUNNING') {
    return {
      cardClass: 'run-card running',
      tagClass: 'tag tag-info run-status-tag',
      dotClass: 'running',
      actLabel: 'Current running:',
      defaultActText: 'Waiting for output...'
    };
  }
  if (statusUpper === 'FAILED') {
    return {
      cardClass: 'run-card failed',
      tagClass: 'tag tag-error run-status-tag',
      dotClass: 'error',
      actLabel: 'Last activity:',
      defaultActText: 'Run failed (expand to inspect log)'
    };
  }
  return {
    cardClass: 'run-card',
    tagClass: 'tag tag-success run-status-tag',
    dotClass: 'done',
    actLabel: 'Last activity:',
    defaultActText: 'Completed'
  };
}

function createRunCardShell(r, key, statusUpper, cardClass) {
  const card = document.createElement('div');
  card.className = cardClass;
  card.dataset.runKey = key;
  card.dataset.runStatus = statusUpper;
  card.dataset.psNum = String(r.ps_num);
  card.dataset.actor = r.actor;
  card.dataset.startedAt = r.started_at || '';
  return card;
}

function createVerifiedRunCard(r, key, statusUpper, durSec) {
  const card = createRunCardShell(r, key, statusUpper, 'run-card');
  card.innerHTML = `
    <div class="run-head">
      <div class="run-meta">
        <span class="tag tag-success">Verified +1 (${durSec})</span>
        <span class="mono">PS${r.ps_num}</span>
      </div>
      <details data-ps="${r.ps_num}" data-actor="${escapeHTML(r.actor)}">
        <summary>Raw Log</summary>
        <pre class="log-pre">Loading...</pre>
      </details>
    </div>`;
  card.querySelectorAll('details').forEach((det) => {
    det.addEventListener('toggle', () => {
      if (det.open) {
        loadRawLog(det.dataset.ps, det.dataset.actor, det.querySelector('pre'), false);
      }
    });
  });
  return card;
}

function createExpandableRunCard(r, key, statusUpper, durSec, votes, threads) {
  const meta = runStatusMeta(statusUpper);
  const card = createRunCardShell(r, key, statusUpper, meta.cardClass);
  const vote = votes.find((v) => v.ps_num === r.ps_num && v.actor === r.actor);
  const threadCount = threads.filter((t) => t.ps_num === r.ps_num && t.author === r.actor).length;
  const stream = getOrCreateRunStream(key);
  const isExpanded = state.expandedRuns.has(key);
  const scoreBadge = vote ? `<span class="${scoreTagClass(vote.score)}">${formatSignedScore(vote.score)}</span>` : '';
  const statusLabel = statusUpper === 'FAILED' ? 'FAILED' : (statusUpper === 'RUNNING' ? 'RUNNING' : escapeHTML(statusUpper));

  card.innerHTML = `
    <div class="run-head">
      <div class="run-meta">
        <strong class="mono">${escapeHTML(r.actor)}</strong>
        <span class="mono">PS${r.ps_num}</span>
        <span class="${meta.tagClass}">${statusLabel}</span>
        ${scoreBadge}
        <span class="tag run-duration-tag">${durSec}</span>
        ${r.driver !== 'verified' ? `<span class="tag">${threadCount} ${threadCount === 1 ? 'thread' : 'threads'}</span>` : ''}
      </div>
      <button type="button" class="btn btn-sm run-toggle-btn" aria-expanded="${isExpanded ? 'true' : 'false'}">${isExpanded ? 'Collapse' : 'Expand'}</button>
    </div>`;

  const totalSteps = Math.max(stream.stepCount || 0, stream.stepOrder.length);
  const bar = document.createElement('div');
  bar.className = 'run-activity-bar';
  bar.innerHTML = `
    <span class="activity-dot ${meta.dotClass}"></span>
    <span class="activity-label">${meta.actLabel}</span>
    <span class="run-activity-text"></span>
    <span class="tag step-count-tag">${totalSteps > 0 ? `${totalSteps} steps` : 'log'}</span>`;
  bar.querySelector('.run-activity-text').textContent = stream.currentActivity || meta.defaultActText;
  card.appendChild(bar);

  const drawer = document.createElement('div');
  drawer.className = 'run-drawer';
  drawer.hidden = !isExpanded;
  card.appendChild(drawer);

  const toggleBtn = card.querySelector('.run-toggle-btn');
  toggleBtn.addEventListener('click', () => {
    const nextExpanded = !state.expandedRuns.has(key);
    if (nextExpanded) {
      state.expandedRuns.add(key);
    } else {
      state.expandedRuns.delete(key);
    }
    drawer.hidden = !nextExpanded;
    toggleBtn.textContent = nextExpanded ? 'Collapse' : 'Expand';
    toggleBtn.setAttribute('aria-expanded', nextExpanded ? 'true' : 'false');
    if (nextExpanded) {
      renderRunDrawer(card, key, r.ps_num, r.actor);
      if (!stream.hydrated) {
        hydrateRunStream(r.ps_num, r.actor, key);
      }
    }
  });

  if (isExpanded) {
    renderRunDrawer(card, key, r.ps_num, r.actor);
    if (!stream.hydrated) {
      hydrateRunStream(r.ps_num, r.actor, key);
    }
  } else if (statusUpper === 'RUNNING' && !stream.hydrated) {
    hydrateRunStream(r.ps_num, r.actor, key);
  }

  return card;
}

function syncRawLogPre(pre, stream, force = false) {
  const verStr = String(stream.rawVersion);
  const epStr = String(stream.episode);
  if (!force && pre.dataset.rawVersion === verStr && pre.dataset.rawEpisode === epStr) {
    return;
  }
  pre.dataset.rawVersion = verStr;
  pre.dataset.rawEpisode = epStr;
  pre.textContent = formatStreamRawDisplay(stream, stream.hydrated ? '(empty log)' : 'Loading log...');
  pre.scrollTop = pre.scrollHeight;
}

export function renderRuns(detail) {
  const container = document.getElementById('runs-container');
  const runs = (detail.reviewer_runs || []).filter((r) => r.driver !== 'subagent');
  const votes = detail.votes || [];
  const threads = detail.threads || [];

  if (runs.length === 0) {
    stopRunDurationTimer();
    container.innerHTML = '<div class="muted">No subprocess runs recorded yet.</div>';
    return;
  }

  container.innerHTML = '';
  for (const r of runs) {
    const key = `${state.activeRepoID}:${state.activeChangeID}:${r.ps_num}:${r.actor}`;
    const statusUpper = String(r.status || '').toUpperCase();
    const durSec = formatRunDuration(r);
    const card = (r.driver === 'verified' && statusUpper === 'DONE')
      ? createVerifiedRunCard(r, key, statusUpper, durSec)
      : createExpandableRunCard(r, key, statusUpper, durSec, votes, threads);
    container.appendChild(card);
  }
  syncRunDurationTimer();
}

export function renderRunDrawer(card, key, psNum, actor) {
  const drawer = card.querySelector('.run-drawer');
  if (!drawer) return;
  const stream = getOrCreateRunStream(key);
  const mode = state.runViewModes.get(key) || (stream.stepOrder.length > 0 ? 'steps' : 'raw');

  drawer.innerHTML = `
    <div class="log-mode-tabs">
      <button type="button" class="btn btn-sm log-mode-tab ${mode === 'steps' ? 'active' : ''}" data-mode="steps">Steps</button>
      <button type="button" class="btn btn-sm log-mode-tab ${mode === 'raw' ? 'active' : ''}" data-mode="raw">Raw Log</button>
    </div>
    <div class="run-drawer-body"></div>`;

  drawer.querySelectorAll('.log-mode-tab').forEach((btn) => {
    btn.addEventListener('click', () => {
      state.runViewModes.set(key, btn.dataset.mode);
      renderRunDrawer(card, key, psNum, actor);
    });
  });

  const bodyEl = drawer.querySelector('.run-drawer-body');
  if (mode === 'raw') {
    const pre = document.createElement('pre');
    pre.className = 'log-pre';
    pre.dataset.liveKey = key;
    bodyEl.appendChild(pre);
    syncRawLogPre(pre, stream, true);
    return;
  }

  if (stream.stepOrder.length === 0) {
    const empty = document.createElement('div');
    empty.className = 'status-note';
    empty.textContent = stream.hydrated
      ? 'No structured steps detected; switch to Raw Log.'
      : 'Loading steps...';
    bodyEl.appendChild(empty);
    return;
  }

  const list = document.createElement('div');
  list.className = 'step-list';
  for (const id of stream.stepOrder) {
    const st = stream.stepsById.get(id);
    if (st) list.appendChild(createStepDetailsElement(key, st));
  }
  bodyEl.appendChild(list);
}

export function reconcileRunCardAsRunning(card) {
  if (!card) return;
  card.dataset.runStatus = 'RUNNING';
  card.dataset.startedAt = '';
  card.className = 'run-card running';
  const statusTag = card.querySelector('.run-status-tag');
  if (statusTag) {
    statusTag.className = 'tag tag-info run-status-tag';
    statusTag.textContent = 'RUNNING';
  }
  const durTag = card.querySelector('.run-duration-tag');
  if (durTag) durTag.textContent = '0.0s';
  const dotEl = card.querySelector('.activity-dot');
  if (dotEl) dotEl.className = 'activity-dot running';
  const labelEl = card.querySelector('.activity-label');
  if (labelEl) labelEl.textContent = 'Current running:';
  syncRunDurationTimer();
}

export function updateRunCardFromStream(key, updatedSteps) {
  const card = document.querySelector(`.run-card[data-run-key="${CSS.escape(key)}"]`);
  if (!card) return;
  const stream = getOrCreateRunStream(key);
  const statusUpper = card.dataset.runStatus || '';

  const actEl = card.querySelector('.run-activity-text');
  if (actEl) {
    const fallback = statusUpper === 'RUNNING' ? 'Waiting for output...' : 'Completed';
    actEl.textContent = stream.currentActivity || fallback;
  }
  const countEl = card.querySelector('.step-count-tag');
  const totalSteps = Math.max(stream.stepCount || 0, stream.stepOrder.length);
  if (countEl) {
    countEl.textContent = totalSteps > 0 ? `${totalSteps} steps` : 'log';
  }

  if (!state.expandedRuns.has(key)) return;
  const mode = state.runViewModes.get(key) || (stream.stepOrder.length > 0 ? 'steps' : 'raw');
  if (mode === 'raw') {
    const pre = card.querySelector(`pre[data-live-key="${CSS.escape(key)}"]`);
    if (pre) syncRawLogPre(pre, stream, false);
    return;
  }

  const bodyEl = card.querySelector('.run-drawer-body');
  if (!bodyEl) return;
  const list = bodyEl.querySelector('.step-list');
  if (!list && stream.stepOrder.length > 0) {
    renderRunDrawer(card, key, card.dataset.psNum, card.dataset.actor);
    return;
  }
  if (!list || !Array.isArray(updatedSteps)) return;

  for (const st of updatedSteps) {
    if (!st || !st.id) continue;
    const existing = list.querySelector(`.step-item[data-step-id="${CSS.escape(st.id)}"]`);
    const nextEl = createStepDetailsElement(key, st);
    if (existing) {
      existing.replaceWith(nextEl);
    } else {
      list.appendChild(nextEl);
    }
  }
}

export async function hydrateRunStream(psNum, actor, key) {
  const stream = getOrCreateRunStream(key);
  if (stream.hydrating) return;
  clearHydrateRetryTimer(stream);
  const reqEpisode = stream.episode;
  let hadError = false;
  let snapBytes = 0;
  stream.hydrating = true;
  try {
    const data = await fetchJSON(`${apiBase()}/logs/${psNum}/${encodeURIComponent(actor)}`);
    if (state.runStreams.get(key) !== stream || stream.episode !== reqEpisode) return;
    const snapRes = applyHydrateSnapshotToStream(stream, data);
    snapBytes = snapRes.snapBytes;
    const card = document.querySelector(`.run-card[data-run-key="${CSS.escape(key)}"]`);
    if (card) {
      if (state.expandedRuns.has(key)) {
        renderRunDrawer(card, key, psNum, actor);
      }
      updateRunCardFromStream(key, null);
    }
  } catch (err) {
    hadError = true;
    if (state.runStreams.get(key) === stream && stream.episode === reqEpisode) {
      if (!stream.currentActivity) {
        stream.currentActivity = 'Failed to load log: ' + err.message;
      }
      updateRunCardFromStream(key, null);
    }
  } finally {
    if (stream.episode === reqEpisode) {
      stream.hydrating = false;
      if (state.runStreams.get(key) === stream && shouldScheduleHydrateRetry(stream, hadError, snapBytes)) {
        stream.hydrateRetries += 1;
        if (hadError) {
          const delayMs = HYDRATE_ERROR_RETRY_MS * stream.hydrateRetries;
          stream.hydrateRetryTimer = setTimeout(() => {
            stream.hydrateRetryTimer = null;
            if (state.runStreams.get(key) === stream && stream.episode === reqEpisode && !stream.hydrating) {
              hydrateRunStream(psNum, actor, key);
            }
          }, delayMs);
        } else {
          hydrateRunStream(psNum, actor, key);
        }
      } else if (
        state.runStreams.get(key) === stream &&
        stream.needsHydrate &&
        stream.rawBytes < stream.lastSSEBytes &&
        stream.hydrateRetries >= MAX_HYDRATE_RETRIES
      ) {
        stream.rawVersion = allocRawVersion();
        updateRunCardFromStream(key, null);
      }
    }
  }
}

export async function loadRawLog(psNum, actor, preEl, last30) {
  try {
    const data = await fetchJSON(`${apiBase()}/logs/${psNum}/${encodeURIComponent(actor)}`);
    let text = data.log || '(empty log)';
    if (last30 && data.log) {
      const lines = text.trimEnd().split('\n');
      if (lines.length > 30) text = lines.slice(-30).join('\n');
    } else if ((data.truncated || Number(data.log_offset) > 0) && data.log) {
      text = RAW_LOG_TRUNC_NOTICE + text;
    }
    preEl.textContent = text;
    preEl.scrollTop = preEl.scrollHeight;
  } catch (err) {
    preEl.textContent = 'Failed to load log: ' + err.message;
  }
}
