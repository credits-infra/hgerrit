// HTTP, routing, escaping, badge styling, and formatting helpers.

import { state } from './state.js';

const params = new URLSearchParams(window.location.search);
const token = params.get('token') || '';

export function escapeHTML(str) {
  return String(str || '').replace(/[&<>"']/g, (c) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'
  }[c]));
}

export function stateTagClass(st) {
  if (st === 'LGTM') return 'tag tag-success';
  if (st === 'NEEDS_HUMAN' || st === 'EXECUTOR_FIXING') return 'tag tag-error';
  if (st === 'CODE_ORCHESTRATOR_TRIAGE') return 'tag tag-warning';
  return 'tag tag-info';
}

export function scoreTagClass(score) {
  if (score >= 1) return 'tag tag-success';
  if (score <= -2) return 'tag tag-error';
  return 'tag tag-warning';
}

export function formatSignedScore(score) {
  return score > 0 ? '+' + score : String(score);
}

export function formatRelTime(isoStr) {
  if (!isoStr) return '-';
  const ts = Date.parse(isoStr);
  if (Number.isNaN(ts)) return isoStr;
  const diffSec = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  if (diffSec < 60) return diffSec + 's ago';
  if (diffSec < 3600) return Math.floor(diffSec / 60) + 'm ago';
  if (diffSec < 86400) return Math.floor(diffSec / 3600) + 'h ago';
  return Math.floor(diffSec / 86400) + 'd ago';
}

export async function fetchJSON(url, opts = {}) {
  const res = await fetch(url, { credentials: 'same-origin', ...opts });
  const data = await res.json();
  if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
  return data;
}

export function writeHeaders() {
  const headers = { 'Content-Type': 'application/json' };
  if (token) headers['X-HGerrit-Token'] = token;
  return headers;
}

export function apiBase() {
  return `/api/repos/${encodeURIComponent(state.activeRepoID)}/changes/${encodeURIComponent(state.activeChangeID)}`;
}

export function parseHashRoute() {
  const hash = window.location.hash || '';
  const m = hash.match(/^#\/repo\/([^/]+)\/change\/([^/]+)$/);
  if (m) {
    return { repoID: decodeURIComponent(m[1]), changeID: decodeURIComponent(m[2]) };
  }
  if (hash) return null;
  const qRepo = params.get('repo') || '';
  const qChange = params.get('change') || '';
  if (qRepo && qChange) {
    return { repoID: qRepo, changeID: qChange };
  }
  return null;
}

export function clearStatusBanner() {
  const banner = document.getElementById('status-banner');
  banner.className = 'banner tag-success';
  delete banner.dataset.source;
  document.getElementById('status-banner-text').textContent = '';
}

export function clearErrorBanner() {
  const banner = document.getElementById('status-banner');
  if (banner.classList.contains('tag-error') && banner.dataset.source === 'load') {
    clearStatusBanner();
  }
}

export function showAppError(err, source = 'load') {
  const msg = 'Error: ' + (err?.message || String(err));
  const banner = document.getElementById('status-banner');
  banner.className = 'banner tag-error show';
  banner.dataset.source = source;
  document.getElementById('status-banner-text').textContent = msg;

  if (source !== 'load') return;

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

export function setViewMode(isDetail, canWrite = false) {
  const showOverride = isDetail && Boolean(canWrite);
  document.body.classList.toggle('home-mode', !isDetail);
  document.body.classList.toggle('has-override-bar', showOverride);
  document.getElementById('page-title').hidden = isDetail;
  document.getElementById('home-view').hidden = isDetail;
  document.getElementById('home-controls').hidden = isDetail;
  document.getElementById('detail-view').hidden = !isDetail;
  document.getElementById('detail-controls').hidden = !isDetail;
  document.getElementById('override-bar').hidden = !showOverride;
  document.getElementById('back-home-btn').hidden = !isDetail;
  document.getElementById('change-id-badge').hidden = !isDetail;
  document.getElementById('state-badge').hidden = !isDetail;
  document.getElementById('round-badge').hidden = !isDetail;
  document.getElementById('repo-badge').hidden = !isDetail;
}
