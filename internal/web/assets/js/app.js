// Application entrypoint: SSE wiring, navigation, search bindings, and bootstrap.

import { apiBase, fetchJSON, parseHashRoute, setViewMode } from './api.js';
import { loadDiff } from './diff.js';
import {
  getOrCreateRunStream,
  hydrateRunStream,
  reconcileRunCardAsRunning,
  renderRunDrawer,
  renderRuns,
  stopRunDurationTimer,
  updateRunCardFromStream
} from './runs.js';
import { state } from './state.js';
import {
  applyLogChunkToStream,
  clearHydrateRetryTimer,
  markStreamForTerminalCatchup
} from './stream-state.js';
import {
  renderChangesTable,
  renderDetailHeader,
  renderThreads,
  renderVotes,
  setupOverrideDialog
} from './views.js';

const GOOGLE_FONTS_URL = 'https://fonts.googleapis.com/css2?family=Google+Sans+Flex:opsz,wght@1..144,1..1000&family=Noto+Sans+SC:wght@400;500;600;700&display=swap';

function loadOptionalFonts() {
  if (document.querySelector('link[data-hgerrit-fonts]')) return;
  const link = document.createElement('link');
  link.rel = 'stylesheet';
  link.href = GOOGLE_FONTS_URL;
  link.referrerPolicy = 'no-referrer';
  link.dataset.hgerritFonts = '1';
  document.head.appendChild(link);
}

function clearStatusBanner() {
  const banner = document.getElementById('status-banner');
  banner.className = 'banner tag-success';
  document.getElementById('status-banner-text').textContent = '';
}

function clearErrorBanner() {
  const banner = document.getElementById('status-banner');
  if (banner.classList.contains('tag-error')) {
    clearStatusBanner();
  }
}

function showAppError(err) {
  const msg = 'Error: ' + (err?.message || String(err));
  const banner = document.getElementById('status-banner');
  banner.className = 'banner tag-error show';
  document.getElementById('status-banner-text').textContent = msg;

  const badge = document.getElementById('mode-badge');
  badge.className = 'tag tag-error';
  badge.textContent = 'ERROR';

  if (state.activeChangeID) {
    const detailTitle = document.getElementById('detail-title');
    if (detailTitle && !detailTitle.textContent.trim()) {
      detailTitle.textContent = msg;
    }
  } else {
    document.getElementById('page-title').textContent = msg;
  }
}

const announcer = document.createElement('div');
announcer.setAttribute('aria-live', 'polite');
announcer.className = 'visually-hidden';
document.body.appendChild(announcer);

async function loadHomeChanges() {
  const reqSeq = ++state.detailRequestSeq;
  const isCurrent = () => reqSeq === state.detailRequestSeq && state.activeChangeID === '';
  let data;
  try {
    data = await fetchJSON('/api/changes');
  } catch (err) {
    if (isCurrent()) showAppError(err);
    return;
  }
  if (!isCurrent()) return;
  state.aggregatedChanges = data.changes || [];
  state.canWrite = false;
  clearErrorBanner();
  document.getElementById('page-title').textContent = 'Changes';
  const badge = document.getElementById('mode-badge');
  badge.className = 'tag tag-info';
  badge.textContent = 'DAEMON · MULTI-REPO';
  setViewMode(false, false);
  renderChangesTable();
}

async function loadDetail(reloadDiff = false) {
  if (!state.activeRepoID || !state.activeChangeID) return;
  const reqSeq = ++state.detailRequestSeq;
  const reqRepo = state.activeRepoID;
  const reqChange = state.activeChangeID;
  const isCurrent = () => (
    reqSeq === state.detailRequestSeq &&
    reqRepo === state.activeRepoID &&
    reqChange === state.activeChangeID
  );
  setViewMode(true, state.canWrite);
  let payload;
  try {
    payload = await fetchJSON(apiBase());
  } catch (err) {
    if (isCurrent()) showAppError(err);
    return;
  }
  if (!isCurrent()) return;
  state.canWrite = Boolean(payload.can_write);
  setViewMode(true, state.canWrite);
  clearErrorBanner();
  const badge = document.getElementById('mode-badge');
  badge.className = 'tag tag-info';
  const detail = payload.detail;
  renderDetailHeader(detail, payload);
  renderVotes(detail, loadDetail);
  renderRuns(detail);
  renderThreads(detail);
  if (reloadDiff) {
    await loadDiff();
  }
}

function showCrossRepoAlert(repoID, repoName, changeID) {
  if (state.activeRepoID === repoID && state.activeChangeID === changeID) return;
  const banner = document.getElementById('cross-repo-banner');
  document.getElementById('cross-repo-text').textContent =
    `NEEDS_HUMAN escalation in ${repoName || repoID} (${changeID})`;
  document.getElementById('cross-repo-jump').href =
    `#/repo/${encodeURIComponent(repoID)}/change/${encodeURIComponent(changeID)}`;
  banner.classList.add('show');
}

function connectDaemonSSE() {
  if (state.sseSource) state.sseSource.close();
  state.sseSource = new EventSource('/api/events');
  state.sseSource.addEventListener('log', (e) => {
    const ge = JSON.parse(e.data);
    const ev = ge.event || {};
    if (ge.repo_id !== state.activeRepoID || ev.change_id !== state.activeChangeID) return;
    const key = `${ge.repo_id}:${ev.change_id}:${ev.patchset}:${ev.actor}`;
    const data = ev.data || {};
    const stream = getOrCreateRunStream(key);
    const res = applyLogChunkToStream(stream, data, key, state.expandedSteps);
    if (res.ignored) return;
    if (res.episodeReset) {
      const card = document.querySelector(`.run-card[data-run-key="${CSS.escape(key)}"]`);
      if (card) {
        reconcileRunCardAsRunning(card);
        if (state.expandedRuns.has(key)) {
          renderRunDrawer(card, key, ev.patchset, ev.actor);
        }
      }
      updateRunCardFromStream(key, null);
      loadDetail(false);
    } else {
      updateRunCardFromStream(key, data.updated_steps);
    }
    if (res.scheduleHydrate) {
      hydrateRunStream(ev.patchset, ev.actor, key);
    }
  });
  for (const evType of ['state', 'vote', 'thread', 'patchset', 'run_status']) {
    state.sseSource.addEventListener(evType, (e) => {
      const ge = JSON.parse(e.data);
      const ev = ge.event || {};
      if (evType === 'run_status') {
        const st = String(ev.data?.status || '').toUpperCase();
        const k = `${ge.repo_id}:${ev.change_id}:${ev.patchset}:${ev.actor}`;
        if (st === 'QUEUED' || st === 'RUNNING') {
          clearHydrateRetryTimer(state.runStreams.get(k));
          state.runStreams.delete(k);
          state.runViewModes.delete(k);
          const stepPrefix = `${k}::`;
          for (const sk of [...state.expandedSteps]) {
            if (sk.startsWith(stepPrefix)) state.expandedSteps.delete(sk);
          }
        } else if (ge.repo_id === state.activeRepoID && ev.change_id === state.activeChangeID) {
          const stream = state.runStreams.get(k);
          if (markStreamForTerminalCatchup(stream)) {
            hydrateRunStream(ev.patchset, ev.actor, k);
          }
        }
      }
      if (evType === 'state' && ev.data?.state === 'NEEDS_HUMAN') {
        showCrossRepoAlert(ge.repo_id, ge.repo_name, ev.change_id);
      }
      if (state.activeChangeID) {
        if (ge.repo_id === state.activeRepoID && ev.change_id === state.activeChangeID) {
          loadDetail(evType === 'patchset');
        }
      } else {
        loadHomeChanges();
      }
    });
  }
}

async function navigate() {
  const confirmDialog = document.getElementById('confirm-dialog');
  if (confirmDialog && confirmDialog.open) {
    confirmDialog.close('cancel');
  }
  clearStatusBanner();
  ++state.detailRequestSeq;
  ++state.diffRequestSeq;
  for (const s of state.runStreams.values()) clearHydrateRetryTimer(s);
  stopRunDurationTimer();
  state.runStreams.clear();
  state.expandedRuns.clear();
  state.expandedSteps.clear();
  state.runViewModes.clear();
  const route = parseHashRoute();
  if (route) {
    if (route.repoID !== state.activeRepoID || route.changeID !== state.activeChangeID) {
      state.canWrite = false;
      document.getElementById('detail-title').textContent = '';
    }
    state.activeRepoID = route.repoID;
    state.activeChangeID = route.changeID;
    await loadDetail(true);
  } else {
    state.canWrite = false;
    state.activeRepoID = '';
    state.activeChangeID = '';
    state.lastHeaderChangeKey = '';
    state.lastHeaderCurrentPS = 0;
    setViewMode(false, false);
    await loadHomeChanges();
  }
}

const searchEl = document.getElementById('search-input');
const chips = [...document.querySelectorAll('.chip')];
function applySearch(q, syncInput = true) {
  state.searchQuery = q;
  if (syncInput) searchEl.value = q;
  chips.forEach((chip) => {
    chip.classList.toggle('active', chip.dataset.query === q.trim());
  });
  renderChangesTable();
}
searchEl.addEventListener('input', () => applySearch(searchEl.value, false));
chips.forEach((chip) => {
  chip.addEventListener('click', () => applySearch(chip.dataset.query, true));
});

document.getElementById('back-home-btn').addEventListener('click', () => {
  window.location.hash = '#/';
});
document.getElementById('home-refresh-btn').addEventListener('click', () => {
  loadHomeChanges().catch(showAppError);
});
document.getElementById('from-ps').addEventListener('change', loadDiff);
document.getElementById('to-ps').addEventListener('change', loadDiff);
document.getElementById('refresh-btn').addEventListener('click', () => {
  loadDetail(true).catch(showAppError);
});
document.getElementById('cross-repo-dismiss').addEventListener('click', () => {
  document.getElementById('cross-repo-banner').classList.remove('show');
});

setupOverrideDialog(announcer, loadDetail);

async function boot() {
  window.addEventListener('hashchange', () => {
    navigate().catch(showAppError);
  });
  if (document.readyState === 'complete') {
    loadOptionalFonts();
  } else {
    window.addEventListener('load', loadOptionalFonts, { once: true });
  }
  connectDaemonSSE();
  await navigate();
}

boot().catch(showAppError);
