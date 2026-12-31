// Pure SSE / hydration / bounded-tail stream state machine (no DOM dependencies).

export const RAW_LOG_MAX_BYTES = 256 * 1024;
export const RAW_LOG_TRIM_TRIGGER_BYTES = 320 * 1024;
export const RAW_LOG_TRUNC_NOTICE = '...[earlier output truncated — showing last 256 KB]\n';
export const RAW_LOG_INCOMPLETE_NOTICE = '\n...[log tail incomplete — refresh to reload]';
export const MAX_HYDRATE_RETRIES = 3;
export const HYDRATE_ERROR_RETRY_MS = 250;

let nextRawVersion = 1;
export function allocRawVersion() {
  return nextRawVersion++;
}

const utf8Encoder = new TextEncoder();
const utf8Decoder = new TextDecoder('utf-8', { ignoreBOM: true });

export function utf8ByteLen(str) {
  return str ? utf8Encoder.encode(str).length : 0;
}

export function sliceUtf8Tail(str, skipBytes) {
  if (!str || skipBytes <= 0) return str || '';
  const bytes = utf8Encoder.encode(str);
  if (skipBytes >= bytes.length) return '';
  let start = skipBytes;
  while (start < bytes.length && (bytes[start] & 0xC0) === 0x80) {
    start++;
  }
  if (start >= bytes.length) return '';
  return utf8Decoder.decode(bytes.subarray(start));
}

export function trimStreamRawTail(stream) {
  const currentBytes = stream.rawBytes - stream.rawStartBytes;
  if (currentBytes <= RAW_LOG_TRIM_TRIGGER_BYTES || !stream.rawText) return false;
  const bytes = utf8Encoder.encode(stream.rawText);
  if (bytes.length <= RAW_LOG_MAX_BYTES) return false;
  let skip = bytes.length - RAW_LOG_MAX_BYTES;
  while (skip < bytes.length && (bytes[skip] & 0xC0) === 0x80) {
    skip++;
  }
  if (skip >= bytes.length) {
    stream.rawText = '';
    stream.rawStartBytes = stream.rawBytes;
  } else {
    stream.rawText = utf8Decoder.decode(bytes.subarray(skip));
    stream.rawStartBytes = stream.rawBytes - (bytes.length - skip);
  }
  stream.rawTruncated = true;
  return true;
}

export function formatStreamRawDisplay(stream, emptyText = '(empty log)') {
  let out;
  if (!stream.rawText) {
    out = stream.rawTruncated ? RAW_LOG_TRUNC_NOTICE : emptyText;
  } else {
    out = stream.rawTruncated ? RAW_LOG_TRUNC_NOTICE + stream.rawText : stream.rawText;
  }
  if (
    stream.needsHydrate &&
    !stream.hydrating &&
    stream.hydrateRetries >= MAX_HYDRATE_RETRIES &&
    stream.rawBytes < stream.lastSSEBytes
  ) {
    out += RAW_LOG_INCOMPLETE_NOTICE;
  }
  return out;
}

export function rawOverlapMatches(stream, offset, size, textChunk) {
  const overlapStart = Math.max(offset, stream.rawStartBytes);
  const overlapEnd = Math.min(size, stream.rawBytes);
  if (overlapEnd <= overlapStart || !textChunk || !stream.rawText) return true;
  if (textChunk.includes('\uFFFD') || stream.rawText.includes('\uFFFD')) return true;
  const streamBytes = utf8Encoder.encode(stream.rawText);
  const chunkBytes = utf8Encoder.encode(textChunk);
  if (streamBytes.length !== stream.rawBytes - stream.rawStartBytes) return true;
  if (chunkBytes.length !== size - offset) return true;
  const sStart = overlapStart - stream.rawStartBytes;
  const cStart = overlapStart - offset;
  const len = overlapEnd - overlapStart;
  for (let i = 0; i < len; i++) {
    if (streamBytes[sStart + i] !== chunkBytes[cStart + i]) return false;
  }
  return true;
}

export function getOrCreateRunStream(runStreams, key) {
  let s = runStreams.get(key);
  if (!s) {
    s = {
      format: 'plain',
      currentActivity: '',
      stepCount: 0,
      stepsById: new Map(),
      stepOrder: [],
      rawText: '',
      rawStartBytes: 0,
      rawBytes: 0,
      rawTruncated: false,
      rawVersion: allocRawVersion(),
      lastSSEBytes: 0,
      hasRawData: false,
      needsHydrate: false,
      pendingTerminalCatchup: false,
      hydrateRetries: 0,
      hydrateRetryTimer: null,
      episode: 0,
      hydrated: false,
      hydrating: false
    };
    runStreams.set(key, s);
  }
  return s;
}

export function clearHydrateRetryTimer(stream) {
  if (stream && stream.hydrateRetryTimer) {
    clearTimeout(stream.hydrateRetryTimer);
    stream.hydrateRetryTimer = null;
  }
}

export function resetRunStreamEpisode(stream, key, expandedSteps) {
  clearHydrateRetryTimer(stream);
  stream.format = 'plain';
  stream.currentActivity = '';
  stream.stepCount = 0;
  stream.stepsById.clear();
  stream.stepOrder = [];
  stream.rawText = '';
  stream.rawStartBytes = 0;
  stream.rawBytes = 0;
  stream.rawTruncated = false;
  stream.rawVersion = allocRawVersion();
  stream.lastSSEBytes = 0;
  stream.hasRawData = false;
  stream.needsHydrate = false;
  stream.pendingTerminalCatchup = false;
  stream.hydrateRetries = 0;
  stream.hydrated = false;
  stream.hydrating = false;
  stream.episode += 1;
  if (expandedSteps) {
    const stepPrefix = `${key}::`;
    for (const sk of [...expandedSteps]) {
      if (sk.startsWith(stepPrefix)) expandedSteps.delete(sk);
    }
  }
}

export function mergeStepsIntoStream(stream, steps) {
  if (!Array.isArray(steps) || steps.length === 0) return;
  for (const st of steps) {
    if (!st || !st.id) continue;
    if (!stream.stepsById.has(st.id)) {
      stream.stepOrder.push(st.id);
    }
    stream.stepsById.set(st.id, st);
  }
  if (stream.stepOrder.length > 200) {
    const drop = stream.stepOrder.length - 200;
    const evicted = stream.stepOrder.splice(0, drop);
    for (const id of evicted) stream.stepsById.delete(id);
  }
}

export function applyLogChunkToStream(stream, data, key, expandedSteps) {
  const textChunk = data.text || '';
  const hasOffsets = typeof data.offset === 'number' && typeof data.size === 'number';
  let episodeReset = false;
  let scheduleHydrate = false;
  let rawChanged = false;
  if (hasOffsets) {
    const overlapMismatch =
      stream.hasRawData &&
      Boolean(textChunk) &&
      data.offset < stream.rawBytes &&
      data.size > stream.rawStartBytes &&
      !rawOverlapMatches(stream, data.offset, data.size, textChunk);
    const restartedFromZero =
      stream.hasRawData &&
      stream.rawStartBytes > 0 &&
      data.offset === 0 &&
      data.size <= stream.rawStartBytes;
    const isNewEpisode =
      (stream.lastSSEBytes > 0 && data.size < stream.lastSSEBytes) ||
      overlapMismatch ||
      restartedFromZero;
    if (isNewEpisode) {
      resetRunStreamEpisode(stream, key, expandedSteps);
      episodeReset = true;
    } else if (stream.hasRawData && data.size < stream.rawBytes) {
      stream.lastSSEBytes = Math.max(stream.lastSSEBytes, data.size);
      return { ignored: true, episodeReset: false, scheduleHydrate: false, rawChanged: false };
    }
    stream.lastSSEBytes = Math.max(stream.lastSSEBytes, data.size);
    if (textChunk) {
      if (!stream.hasRawData) {
        stream.rawStartBytes = data.offset;
        stream.rawBytes = data.size;
        stream.rawText = textChunk;
        stream.hasRawData = data.size > data.offset;
        rawChanged = true;
        if (data.offset > 0) {
          stream.needsHydrate = true;
          scheduleHydrate = true;
        }
      } else if (data.offset > stream.rawBytes) {
        stream.needsHydrate = true;
        scheduleHydrate = true;
      } else if (data.size > stream.rawBytes) {
        if (data.offset < stream.rawBytes) {
          stream.rawText += sliceUtf8Tail(textChunk, stream.rawBytes - data.offset);
        } else {
          stream.rawText += textChunk;
        }
        stream.rawBytes = data.size;
        rawChanged = true;
      }
    } else if (data.size > stream.rawBytes) {
      stream.needsHydrate = true;
      scheduleHydrate = true;
    }
  } else if (textChunk) {
    stream.rawText += textChunk;
    stream.rawBytes += utf8ByteLen(textChunk);
    stream.hasRawData = true;
    rawChanged = true;
  }
  if (rawChanged) {
    trimStreamRawTail(stream);
    stream.rawVersion = allocRawVersion();
  }
  if (data.format) stream.format = data.format;
  if (data.current_activity) {
    stream.currentActivity = data.current_activity;
  } else if (stream.format !== 'jsonl' && textChunk) {
    const lines = textChunk.split('\n').map((s) => s.trim()).filter(Boolean);
    if (lines.length > 0) {
      stream.currentActivity = lines[lines.length - 1].slice(0, 160);
    }
  }
  if (typeof data.step_count === 'number') {
    stream.stepCount = Math.max(stream.stepCount, data.step_count);
  }
  if (Array.isArray(data.updated_steps) && data.updated_steps.length > 0) {
    mergeStepsIntoStream(stream, data.updated_steps);
  }
  return { ignored: false, episodeReset, scheduleHydrate, rawChanged };
}

export function applyHydrateSnapshotToStream(stream, data) {
  stream.hydrated = true;
  const logText = data.log || '';
  const snapStart = typeof data.log_offset === 'number' && data.log_offset >= 0 ? data.log_offset : 0;
  const snapBytes = typeof data.size === 'number' ? data.size : (snapStart + utf8ByteLen(logText));
  const snapTruncated = Boolean(data.truncated) || snapStart > 0;
  const snapshotIsFresher = !stream.hasRawData || snapBytes >= stream.rawBytes;
  let rawChanged = false;
  if (snapshotIsFresher) {
    stream.rawText = logText;
    stream.rawStartBytes = snapStart;
    stream.rawBytes = snapBytes;
    stream.rawTruncated = snapTruncated;
    stream.hasRawData = snapBytes > 0;
    rawChanged = true;
    if (snapBytes >= stream.lastSSEBytes) {
      stream.needsHydrate = false;
      stream.pendingTerminalCatchup = false;
      stream.hydrateRetries = 0;
      clearHydrateRetryTimer(stream);
    }
  } else if (stream.rawStartBytes > 0 && !stream.rawTruncated && snapStart < stream.rawStartBytes && snapBytes >= stream.rawStartBytes) {
    stream.rawText = logText + sliceUtf8Tail(stream.rawText, snapBytes - stream.rawStartBytes);
    stream.rawStartBytes = snapStart;
    stream.rawTruncated = snapTruncated;
    rawChanged = true;
    if (stream.rawBytes >= stream.lastSSEBytes) {
      stream.needsHydrate = false;
      stream.pendingTerminalCatchup = false;
      stream.hydrateRetries = 0;
      clearHydrateRetryTimer(stream);
    }
  } else if (stream.rawTruncated && stream.rawBytes >= stream.lastSSEBytes) {
    stream.needsHydrate = false;
    stream.pendingTerminalCatchup = false;
    stream.hydrateRetries = 0;
    clearHydrateRetryTimer(stream);
  }
  if (rawChanged) {
    trimStreamRawTail(stream);
    stream.rawVersion = allocRawVersion();
  }
  if (data.format && (snapshotIsFresher || stream.format === 'plain')) {
    stream.format = data.format;
  }
  if (data.current_activity && (snapshotIsFresher || !stream.currentActivity)) {
    stream.currentActivity = data.current_activity;
  }
  if (typeof data.step_count === 'number') {
    stream.stepCount = Math.max(stream.stepCount, data.step_count);
  }
  if (Array.isArray(data.steps) && data.steps.length > 0) {
    if (snapshotIsFresher) {
      stream.stepsById.clear();
      stream.stepOrder = [];
      for (const st of data.steps) {
        if (!st || !st.id) continue;
        stream.stepOrder.push(st.id);
        stream.stepsById.set(st.id, st);
      }
    } else {
      const missingIds = [];
      for (const st of data.steps) {
        if (!st || !st.id) continue;
        if (!stream.stepsById.has(st.id)) {
          missingIds.push(st.id);
          stream.stepsById.set(st.id, st);
        }
      }
      if (missingIds.length > 0) {
        stream.stepOrder = missingIds.concat(stream.stepOrder);
      }
    }
  }
  return { snapBytes, snapshotIsFresher };
}

export function shouldScheduleHydrateRetry(stream, hadError, snapBytes) {
  if (!stream || !stream.needsHydrate) return false;
  if (stream.hydrateRetries >= MAX_HYDRATE_RETRIES) return false;
  if (hadError) return stream.rawBytes < stream.lastSSEBytes || stream.pendingTerminalCatchup;
  return snapBytes < stream.lastSSEBytes;
}

export function markStreamForTerminalCatchup(stream) {
  if (!stream) return false;
  if (!stream.needsHydrate && stream.rawBytes >= stream.lastSSEBytes) return false;
  stream.needsHydrate = true;
  stream.pendingTerminalCatchup = true;
  stream.hydrateRetries = 0;
  clearHydrateRetryTimer(stream);
  return !stream.hydrating;
}
