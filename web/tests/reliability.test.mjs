import assert from 'node:assert/strict';
import test from 'node:test';
import {
  MAX_DOM_MESSAGES,
  applyReconciledMessages,
  canonicalizeTimestamp,
  mergeChronologicalMessages,
  prependOlderPage,
  reconcileMessagesOnReconnect,
} from '../src/messageHistory.ts';
import {
  applyConflictPreview,
  canSubmitMigration,
  emptyMigrationDraft,
  updateMigrationTarget,
} from '../src/memoryMigration.ts';

function makeMsg(index, ts) {
  return {
    id: `msg-${String(index).padStart(5, '0')}`,
    session_id: 'default',
    role: index % 2 === 0 ? 'user' : 'assistant',
    content: `message-${index}`,
    created_at:
      ts ||
      new Date(Date.UTC(2026, 11, 10, 12, 0, 0, index)).toISOString().replace(/\.(\d{3})Z$/, '.$1000000Z'),
  };
}

test('reconnect after 200 loaded + 150 missed yields all 350 with zero omissions or duplicates', async () => {
  const serverStore = [];
  for (let i = 0; i < 350; i++) {
    serverStore.push(makeMsg(i));
  }
  const initialLoaded = serverStore.slice(0, 200);

  let afterCalls = 0;
  const result = await reconcileMessagesOnReconnect({
    current: initialLoaded,
    hasOlder: false,
    hasNewer: false,
    pageLimit: 100,
    maxGapPages: 5,
    maxWindow: MAX_DOM_MESSAGES,
    fetchAfter: async (cursor, limit) => {
      afterCalls++;
      const cursorKey = `${canonicalizeTimestamp(cursor.created_at)}|${cursor.id}`;
      const newer = serverStore.filter(
        (m) => `${canonicalizeTimestamp(m.created_at)}|${m.id}` > cursorKey,
      );
      const slice = newer.slice(0, limit);
      return {
        messages: slice,
        has_more: newer.length > limit,
      };
    },
    fetchLatest: async (limit) => ({
      messages: serverStore.slice(-limit),
      has_more: serverStore.length > limit,
    }),
  });

  assert.equal(result.mode, 'gap_filled');
  assert.equal(result.gapFilled, 150);
  assert.equal(afterCalls, 2);
  assert.equal(result.messages.length, 350);
  const ids = result.messages.map((m) => m.id);
  assert.equal(new Set(ids).size, 350);
  for (let i = 0; i < 350; i++) {
    assert.equal(ids[i], `msg-${String(i).padStart(5, '0')}`);
  }
});

test('massive disconnect gap resets cleanly to newest window without silent middle hole', async () => {
  const serverStore = [];
  for (let i = 0; i < 900; i++) {
    serverStore.push(makeMsg(i));
  }
  const initialLoaded = serverStore.slice(0, 200);

  const result = await reconcileMessagesOnReconnect({
    current: initialLoaded,
    hasOlder: false,
    hasNewer: false,
    pageLimit: 100,
    maxGapPages: 5,
    maxWindow: MAX_DOM_MESSAGES,
    fetchAfter: async (cursor, limit) => {
      const cursorKey = `${canonicalizeTimestamp(cursor.created_at)}|${cursor.id}`;
      const newer = serverStore.filter(
        (m) => `${canonicalizeTimestamp(m.created_at)}|${m.id}` > cursorKey,
      );
      return {
        messages: newer.slice(0, limit),
        has_more: newer.length > limit,
      };
    },
    fetchLatest: async (limit) => ({
      messages: serverStore.slice(-limit),
      has_more: serverStore.length > limit,
    }),
  });

  assert.equal(result.mode, 'window_reset');
  assert.equal(result.messages.length, 100);
  assert.equal(result.hasOlder, true);
  assert.equal(result.messages[0].id, 'msg-00800');
  assert.equal(result.messages[99].id, 'msg-00899');
});

test('10,000-message backward pagination stays bounded in DOM window without retaining all history', () => {
  const total = 10000;
  const pageSize = 100;
  const all = new Array(total);
  for (let i = 0; i < total; i++) {
    all[i] = makeMsg(i);
  }

  let windowMsgs = all.slice(total - pageSize);
  let hasOlder = true;
  let hasNewer = false;
  let cursorStart = total - pageSize;
  let maxObservedDomSize = windowMsgs.length;

  while (cursorStart > 0) {
    const nextStart = Math.max(0, cursorStart - pageSize);
    const page = all.slice(nextStart, cursorStart);
    const pageHasMore = nextStart > 0;
    const step = prependOlderPage(windowMsgs, page, pageHasMore, hasNewer, MAX_DOM_MESSAGES);
    windowMsgs = step.messages;
    hasOlder = step.hasOlder;
    hasNewer = step.hasNewer;
    cursorStart = nextStart;
    if (windowMsgs.length > maxObservedDomSize) {
      maxObservedDomSize = windowMsgs.length;
    }
    assert.ok(
      windowMsgs.length <= MAX_DOM_MESSAGES,
      `DOM window exceeded cap ${MAX_DOM_MESSAGES}: got ${windowMsgs.length}`,
    );
  }

  assert.equal(maxObservedDomSize, MAX_DOM_MESSAGES);
  assert.equal(hasOlder, false);
  assert.equal(hasNewer, true);
  assert.equal(windowMsgs[0].id, 'msg-00000');
  assert.equal(windowMsgs.length, MAX_DOM_MESSAGES);
});

test('variable-width RFC3339Nano timestamps sort strictly chronologically on client', () => {
  const unsorted = [
    makeMsg(3, '2026-12-10T12:00:00.5Z'),
    makeMsg(0, '2026-12-10T12:00:00Z'),
    makeMsg(2, '2026-12-10T12:00:00.123456001Z'),
    makeMsg(1, '2026-12-10T12:00:00.123456Z'),
  ];
  const sorted = mergeChronologicalMessages([], unsorted);
  assert.deepEqual(
    sorted.map((m) => m.id),
    ['msg-00000', 'msg-00001', 'msg-00002', 'msg-00003'],
  );
});

test('legacy memory migration clears confirmation on target change and gates conflicts + existing sessions', () => {
  const validSessions = ['default', 'sess-a', 'sess-b'];
  let draft = updateMigrationTarget(emptyMigrationDraft(), 'sess-a');
  draft = { ...draft, confirmed: true };
  assert.equal(canSubmitMigration(draft, validSessions), true);

  // Changing target session MUST immediately clear prior confirmation and stale conflict state.
  draft = updateMigrationTarget(draft, 'sess-b');
  assert.equal(draft.targetSessionId, 'sess-b');
  assert.equal(draft.confirmed, false);
  assert.equal(canSubmitMigration(draft, validSessions), false);

  // Non-existent session MUST NOT be submittable even if confirmed.
  const invalidDraft = { ...updateMigrationTarget(draft, 'ghost-session'), confirmed: true };
  assert.equal(canSubmitMigration(invalidDraft, validSessions), false);

  // Active same-key conflict blocks submit until explicit keep/replace/merge is chosen and confirmed.
  const conflictMem = {
    id: 'mem-active',
    category: 'preference',
    scope: 'sess:v2:sess-b',
    key: 'theme',
    content: 'dark',
    version: 1,
    deleted: false,
    created_at: '2026-12-10T12:00:00Z',
    updated_at: '2026-12-10T12:00:00Z',
  };
  let conflicted = applyConflictPreview(draft, 'sess-b', [conflictMem], 'light');
  conflicted = { ...conflicted, confirmed: true };
  assert.equal(canSubmitMigration(conflicted, validSessions), false);

  assert.equal(
    canSubmitMigration({ ...conflicted, conflictResolution: 'keep' }, validSessions),
    true,
  );
  assert.equal(
    canSubmitMigration({ ...conflicted, conflictResolution: 'replace' }, validSessions),
    true,
  );
  assert.equal(
    canSubmitMigration({ ...conflicted, conflictResolution: 'merge', mergedContent: '   ' }, validSessions),
    false,
  );
  assert.equal(
    canSubmitMigration({ ...conflicted, conflictResolution: 'merge', mergedContent: 'dark + light' }, validSessions),
    true,
  );
});

test('concurrent loadOlderMessages is never clobbered by an in-flight snapshot reconnect refresh', async () => {
  const all = [];
  for (let i = 0; i < 205; i++) {
    all.push(makeMsg(i));
  }
  // Snapshot refresh started when client held [100..199] and fetched delta [200..204].
  const staleStart = all.slice(100, 200);
  const reconciled = await reconcileMessagesOnReconnect({
    current: staleStart,
    hasOlder: true,
    hasNewer: false,
    pageLimit: 100,
    fetchAfter: async () => ({ messages: all.slice(200, 205), has_more: false }),
    fetchLatest: async (limit) => ({ messages: all.slice(-limit), has_more: true }),
  });

  // Meanwhile, user clicked "Load older messages", expanding live window to [0..199].
  const liveAfterLoadOlder = all.slice(0, 200);
  const applied = applyReconciledMessages(liveAfterLoadOlder, false, false, reconciled, false, MAX_DOM_MESSAGES);
  assert.equal(applied.messages.length, 205);
  assert.equal(applied.messages[0].id, 'msg-00000');
  assert.equal(applied.messages[204].id, 'msg-00204');
  assert.equal(applied.hasOlder, false);
  assert.equal(applied.hasNewer, false);
});
