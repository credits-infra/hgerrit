// On-demand patchset diff loading and diff2html rendering.

import { apiBase, escapeHTML, fetchJSON } from './api.js';
import { state } from './state.js';

function effectiveDiffFormat() {
  if (window.matchMedia && window.matchMedia('(max-width: 960px)').matches) {
    return 'line-by-line';
  }
  return state.selectedDiffFormat;
}

function renderNotice(targetEl, message, className = 'diff-notice') {
  const div = document.createElement('div');
  div.className = className;
  div.textContent = message;
  targetEl.replaceChildren(div);
}

function renderDiffTextInto(targetEl, diffText, drawFileList) {
  if (!diffText) {
    renderNotice(targetEl, 'Empty diff (binary file or metadata-only change).');
    return;
  }
  if (window.Diff2HtmlUI) {
    targetEl.innerHTML = '';
    const ui = new window.Diff2HtmlUI(targetEl, diffText, {
      drawFileList: Boolean(drawFileList),
      matching: 'lines',
      outputFormat: effectiveDiffFormat(),
      highlight: true
    });
    ui.draw();
  } else {
    targetEl.innerHTML = `<pre class="log-pre">${escapeHTML(diffText)}</pre>`;
  }
}

export async function loadDiff() {
  const reqSeq = ++state.diffRequestSeq;
  const reqRepo = state.activeRepoID;
  const reqChange = state.activeChangeID;
  const isCurrentRequest = () => (
    reqSeq === state.diffRequestSeq &&
    reqRepo === state.activeRepoID &&
    reqChange === state.activeChangeID
  );
  const fromPS = document.getElementById('from-ps').value || '0';
  const toPS = document.getElementById('to-ps').value || '0';
  const container = document.getElementById('diff-container');
  renderNotice(container, 'Loading diff...', 'muted');
  let data;
  try {
    data = await fetchJSON(`${apiBase()}/diff?from=${fromPS}&to=${toPS}&stats_only=1`);
  } catch (err) {
    if (!isCurrentRequest()) return;
    renderNotice(container, `Failed to load diff: ${err.message}`, 'text-error');
    return;
  }
  if (!isCurrentRequest()) return;
  const stats = data.stats || [];
  if (stats.length === 0) {
    renderNotice(container, 'No diff available for selected patchsets.', 'muted');
    return;
  }

  let totalAdded = 0;
  let totalDeleted = 0;
  for (const st of stats) {
    totalAdded += st.added || 0;
    totalDeleted += st.deleted || 0;
  }

  const fileCardsHTML = stats.map((st) => {
    const statBadges = st.binary
      ? '<span class="tag">binary</span>'
      : `<span class="tag tag-success">+${st.added || 0}</span><span class="tag tag-error">-${st.deleted || 0}</span>`;
    return `<div class="diff-file-card" data-file="${escapeHTML(st.path)}">
      <div class="diff-file-header">
        <div class="diff-file-meta">
          <span class="diff-file-path">${escapeHTML(st.path)}</span>
          ${statBadges}
        </div>
        <button type="button" class="btn btn-sm toggle-file-diff-btn" aria-expanded="false">View Diff</button>
      </div>
      <div class="diff-render-box" hidden></div>
    </div>`;
  }).join('');

  container.innerHTML = `
    <div class="diff-toolbar">
      <div class="diff-file-meta">
        <span class="tag">${stats.length} files</span>
        <span class="tag tag-success">+${totalAdded}</span>
        <span class="tag tag-error">-${totalDeleted}</span>
      </div>
      <div class="controls">
        <button type="button" class="btn btn-sm diff-fmt-btn ${state.selectedDiffFormat === 'line-by-line' ? 'btn-primary' : ''}" data-fmt="line-by-line">Unified</button>
        <button type="button" class="btn btn-sm diff-fmt-btn hide-mobile ${state.selectedDiffFormat === 'side-by-side' ? 'btn-primary' : ''}" data-fmt="side-by-side">Side-by-Side</button>
        <button type="button" id="load-all-diff-btn" class="btn btn-sm">Load All Diffs</button>
      </div>
    </div>
    <div id="diff-file-list" class="diff-file-list">${fileCardsHTML}</div>
    <div id="diff-all-box" class="diff-render-box mt-md" hidden></div>
  `;

  const fileDiffCache = new Map();
  const inFlightDiffs = new Map();
  const ALL_DIFF_KEY = Symbol('all');

  async function fetchAndRenderDiff(box, cacheKey, url, loadingText, drawFileList, onCached) {
    const token = String((Number(box.dataset.openToken) || 0) + 1);
    box.dataset.openToken = token;
    const isActiveTarget = () => isCurrentRequest() && !box.hidden && box.dataset.openToken === token;
    renderNotice(box, loadingText);

    let promise = inFlightDiffs.get(cacheKey);
    const isOwner = !promise;
    if (isOwner) {
      promise = fetchJSON(url)
        .then((res) => ({ ok: true, text: res.diff || '' }))
        .catch((err) => ({ ok: false, err }))
        .finally(() => {
          inFlightDiffs.delete(cacheKey);
        });
      inFlightDiffs.set(cacheKey, promise);
    }

    const result = await promise;
    if (!result.ok) {
      if (isActiveTarget()) {
        renderNotice(box, `Failed to load diff: ${result.err.message}`, 'diff-notice text-error');
      }
      return;
    }
    if (isOwner && isCurrentRequest()) {
      onCached(result.text);
    }
    if (isActiveTarget()) {
      renderDiffTextInto(box, result.text, drawFileList);
    }
  }

  async function drawFileCard(card, forceOpen) {
    const filePath = card.dataset.file;
    const btn = card.querySelector('.toggle-file-diff-btn');
    const box = card.querySelector('.diff-render-box');
    if (!box.hidden && !forceOpen) {
      box.hidden = true;
      btn.textContent = 'View Diff';
      btn.setAttribute('aria-expanded', 'false');
      return;
    }
    box.hidden = false;
    btn.textContent = 'Hide Diff';
    btn.setAttribute('aria-expanded', 'true');

    if (!fileDiffCache.has(filePath)) {
      const url = `${apiBase()}/diff?from=${fromPS}&to=${toPS}&file=${encodeURIComponent(filePath)}`;
      await fetchAndRenderDiff(box, filePath, url, 'Loading diff...', false, (text) => fileDiffCache.set(filePath, text));
      return;
    }
    renderDiffTextInto(box, fileDiffCache.get(filePath), false);
  }

  container.querySelectorAll('.diff-file-card').forEach((card) => {
    const btn = card.querySelector('.toggle-file-diff-btn');
    btn.addEventListener('click', () => drawFileCard(card, false));
  });

  const loadAllBtn = container.querySelector('#load-all-diff-btn');
  const allBox = container.querySelector('#diff-all-box');
  let allLoaded = false;
  let fullDiffText = '';
  loadAllBtn.addEventListener('click', async () => {
    if (!allBox.hidden) {
      allBox.hidden = true;
      loadAllBtn.textContent = 'Load All Diffs';
      return;
    }
    allBox.hidden = false;
    loadAllBtn.textContent = 'Hide All Diffs';
    if (!allLoaded) {
      const url = `${apiBase()}/diff?from=${fromPS}&to=${toPS}`;
      await fetchAndRenderDiff(allBox, ALL_DIFF_KEY, url, 'Loading full diff...', true, (text) => {
        fullDiffText = text;
        allLoaded = true;
      });
      return;
    }
    renderDiffTextInto(allBox, fullDiffText, true);
  });

  container.querySelectorAll('.diff-fmt-btn').forEach((fmtBtn) => {
    fmtBtn.addEventListener('click', () => {
      state.selectedDiffFormat = fmtBtn.dataset.fmt;
      container.querySelectorAll('.diff-fmt-btn').forEach((b) => {
        b.classList.toggle('btn-primary', b.dataset.fmt === state.selectedDiffFormat);
      });
      container.querySelectorAll('.diff-file-card').forEach((card) => {
        const box = card.querySelector('.diff-render-box');
        if (!box.hidden && fileDiffCache.has(card.dataset.file)) {
          renderDiffTextInto(box, fileDiffCache.get(card.dataset.file), false);
        }
      });
      if (!allBox.hidden && allLoaded) {
        renderDiffTextInto(allBox, fullDiffText, true);
      }
    });
  });
}
