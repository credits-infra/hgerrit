// Shared runtime view state for the Web UI.

export const state = {
  activeRepoID: '',
  activeChangeID: '',
  lastHeaderChangeKey: '',
  lastHeaderCurrentPS: 0,
  detailRequestSeq: 0,
  diffRequestSeq: 0,
  aggregatedChanges: [],
  searchQuery: '',
  sseSource: null,
  pendingScore: 0,
  canWrite: false,
  selectedDiffFormat: 'line-by-line',
  runStreams: new Map(),
  expandedRuns: new Set(),
  expandedSteps: new Set(),
  runViewModes: new Map()
};
