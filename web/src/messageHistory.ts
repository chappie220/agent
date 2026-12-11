import type { Message } from './types';

export const HISTORY_PAGE_LIMIT = 100;
export const MAX_DOM_MESSAGES = 400;
export const MAX_GAP_FILL_PAGES = 5;

export interface MessagePageResult {
  messages: Message[];
  has_more: boolean;
  next_before?: { created_at: string; id: string } | null;
  next_after?: { created_at: string; id: string } | null;
}

export interface ReconcileReconnectResult {
  messages: Message[];
  fetchedDelta: Message[];
  hasOlder: boolean;
  hasNewer: boolean;
  mode: 'initial' | 'gap_filled' | 'window_reset';
  gapFilled: number;
  trimmedCount: number;
}

/**
 * Normalizes UTC RFC3339 / RFC3339Nano strings to fixed 9-digit fractional seconds
 * so lexicographical comparison matches exact nanosecond chronological order.
 */
export function canonicalizeTimestamp(raw: string): string {
  const s = (raw || '').trim();
  if (!s.endsWith('Z')) {
    const ms = Date.parse(s);
    if (!Number.isNaN(ms)) {
      return new Date(ms).toISOString().replace(/\.(\d{3})Z$/, '.$1000000Z');
    }
    return s;
  }
  const dot = s.indexOf('.');
  if (dot === -1) {
    return `${s.slice(0, -1)}.000000000Z`;
  }
  const frac = s.slice(dot + 1, -1).padEnd(9, '0').slice(0, 9);
  return `${s.slice(0, dot)}.${frac}Z`;
}

export function compareMessages(a: Message, b: Message): number {
  const ta = canonicalizeTimestamp(a.created_at);
  const tb = canonicalizeTimestamp(b.created_at);
  if (ta !== tb) return ta < tb ? -1 : 1;
  if (a.id === b.id) return 0;
  return a.id < b.id ? -1 : 1;
}

export function mergeChronologicalMessages(existing: Message[], incoming: Message[]): Message[] {
  const byId = new Map<string, Message>();
  for (const m of existing) {
    byId.set(m.id, m);
  }
  for (const m of incoming) {
    byId.set(m.id, m);
  }
  return Array.from(byId.values()).sort(compareMessages);
}

/**
 * Enforces a bounded DOM window so browsing or streaming 10,000+ messages never
 * retains unbounded history in browser DOM memory.
 */
export function trimMessageWindow(
  messages: Message[],
  keepEnd: 'newest' | 'oldest',
  maxWindow = MAX_DOM_MESSAGES,
): { messages: Message[]; trimmed: number } {
  if (messages.length <= maxWindow) {
    return { messages, trimmed: 0 };
  }
  const trimmed = messages.length - maxWindow;
  if (keepEnd === 'newest') {
    return { messages: messages.slice(messages.length - maxWindow), trimmed };
  }
  return { messages: messages.slice(0, maxWindow), trimmed };
}

/**
 * Prepend an older page into the bounded window. When the window exceeds maxWindow,
 * trims from the newest end (marking hasNewer=true so the user can jump back to latest).
 */
export function prependOlderPage(
  current: Message[],
  olderPage: Message[],
  pageHasMore: boolean,
  prevHasNewer: boolean,
  maxWindow = MAX_DOM_MESSAGES,
): { messages: Message[]; hasOlder: boolean; hasNewer: boolean; trimmedNewer: number } {
  const merged = mergeChronologicalMessages(olderPage, current);
  const { messages: bounded, trimmed } = trimMessageWindow(merged, 'oldest', maxWindow);
  return {
    messages: bounded,
    hasOlder: pageHasMore,
    hasNewer: prevHasNewer || trimmed > 0,
    trimmedNewer: trimmed,
  };
}

/**
 * Deterministically reconciles session messages on snapshot refresh or SSE reconnect.
 * - If no messages are loaded yet, fetches the newest page.
 * - Otherwise queries forward from the newest loaded cursor (after_created_at, after_id)
 *   across bounded pages (up to maxGapPages) so gaps like 200 loaded + 150 missed yield
 *   all 350 chronologically with zero omissions and zero duplicates.
 * - If the disconnect gap exceeds maxGapPages * pageLimit, cleanly resets to the newest
 *   window instead of leaving a silent hole in the middle of the timeline.
 */
export async function reconcileMessagesOnReconnect(opts: {
  current: Message[];
  hasOlder: boolean;
  hasNewer?: boolean;
  fetchAfter: (cursor: { created_at: string; id: string }, limit: number) => Promise<MessagePageResult>;
  fetchLatest: (limit: number) => Promise<MessagePageResult>;
  pageLimit?: number;
  maxGapPages?: number;
  maxWindow?: number;
}): Promise<ReconcileReconnectResult> {
  const pageLimit = opts.pageLimit ?? HISTORY_PAGE_LIMIT;
  const maxGapPages = opts.maxGapPages ?? MAX_GAP_FILL_PAGES;
  const maxWindow = opts.maxWindow ?? MAX_DOM_MESSAGES;

  if (opts.current.length === 0) {
    const latest = await opts.fetchLatest(pageLimit);
    const ordered = mergeChronologicalMessages([], latest.messages);
    const { messages, trimmed } = trimMessageWindow(ordered, 'newest', maxWindow);
    return {
      messages,
      fetchedDelta: messages,
      hasOlder: latest.has_more || trimmed > 0,
      hasNewer: false,
      mode: 'initial',
      gapFilled: messages.length,
      trimmedCount: trimmed,
    };
  }

  // If the user explicitly scrolled far into historical pages (hasNewer=true), do not
  // disrupt their historical viewport; keep their window intact until they jump to latest.
  if (opts.hasNewer) {
    return {
      messages: opts.current,
      fetchedDelta: [],
      hasOlder: opts.hasOlder,
      hasNewer: true,
      mode: 'gap_filled',
      gapFilled: 0,
      trimmedCount: 0,
    };
  }

  let cursor = {
    created_at: opts.current[opts.current.length - 1].created_at,
    id: opts.current[opts.current.length - 1].id,
  };
  let accumulated: Message[] = [];
  let moreRemaining = false;

  for (let pageIdx = 0; pageIdx < maxGapPages; pageIdx++) {
    const page = await opts.fetchAfter(cursor, pageLimit);
    if (page.messages.length > 0) {
      accumulated = mergeChronologicalMessages(accumulated, page.messages);
      const tail = page.messages[page.messages.length - 1];
      cursor = { created_at: tail.created_at, id: tail.id };
    }
    moreRemaining = page.has_more;
    if (!moreRemaining || page.messages.length === 0) {
      break;
    }
  }

  if (moreRemaining) {
    // Gap exceeded bounded catch-up budget; cleanly reset to the newest window so no
    // silent middle hole ever appears in the UI.
    const latest = await opts.fetchLatest(pageLimit);
    const ordered = mergeChronologicalMessages([], latest.messages);
    const { messages, trimmed } = trimMessageWindow(ordered, 'newest', maxWindow);
    return {
      messages,
      fetchedDelta: messages,
      hasOlder: latest.has_more || trimmed > 0,
      hasNewer: false,
      mode: 'window_reset',
      gapFilled: 0,
      trimmedCount: trimmed,
    };
  }

  const merged = mergeChronologicalMessages(opts.current, accumulated);
  const { messages, trimmed } = trimMessageWindow(merged, 'newest', maxWindow);
  return {
    messages,
    fetchedDelta: accumulated,
    hasOlder: opts.hasOlder || trimmed > 0,
    hasNewer: false,
    mode: 'gap_filled',
    gapFilled: accumulated.length,
    trimmedCount: trimmed,
  };
}

/**
 * Safely merges an asynchronous reconcile result against the LATEST live window state so
 * concurrent "Load older messages" actions are never clobbered by a stale snapshot refresh.
 */
export function applyReconciledMessages(
  latestCurrent: Message[],
  latestHasOlder: boolean,
  latestHasNewer: boolean,
  reconciled: ReconcileReconnectResult,
  epochUnchanged: boolean,
  maxWindow = MAX_DOM_MESSAGES,
): { messages: Message[]; hasOlder: boolean; hasNewer: boolean } {
  if (reconciled.mode === 'gap_filled') {
    if (latestHasNewer || reconciled.fetchedDelta.length === 0) {
      return {
        messages: latestCurrent,
        hasOlder: latestHasOlder,
        hasNewer: latestHasNewer,
      };
    }
    const merged = mergeChronologicalMessages(latestCurrent, reconciled.fetchedDelta);
    const { messages, trimmed } = trimMessageWindow(merged, 'newest', maxWindow);
    return {
      messages,
      hasOlder: latestHasOlder || trimmed > 0,
      hasNewer: false,
    };
  }
  if (!epochUnchanged && latestCurrent.length > 0) {
    return {
      messages: latestCurrent,
      hasOlder: latestHasOlder,
      hasNewer: latestHasNewer,
    };
  }
  return {
    messages: reconciled.messages,
    hasOlder: reconciled.hasOlder,
    hasNewer: reconciled.hasNewer,
  };
}
