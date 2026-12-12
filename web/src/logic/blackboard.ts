import { assertNever, type StateEntry, type StateMeta } from '../api/types';

export type LoadedEntryState =
  | { readonly kind: 'loading'; readonly revision: string }
  | { readonly kind: 'ready'; readonly revision: string; readonly entry: StateEntry }
  | { readonly kind: 'missing'; readonly revision: string }
  | { readonly kind: 'failed'; readonly revision: string; readonly error: string };

/**
 * Uniquely identifies a blackboard entry revision, distinguishing delete+recreate
 * cycles that reuse version=1 inside an SSE debounce or reconnect window.
 */
export function stateRevisionKey(meta: Pick<StateMeta, 'version' | 'updated_at'>): string {
  return `${meta.version}:${meta.updated_at}`;
}

export interface BlackboardReconcileResult {
  readonly nextLoaded: ReadonlyMap<string, LoadedEntryState>;
  readonly loadedChanged: boolean;
  readonly keysToAbort: readonly string[];
  readonly entriesToFetch: readonly StateMeta[];
}

/**
 * Reconciles cached blackboard body states against the latest server index, currently
 * expanded keys, and active in-flight fetch keys:
 * - Deleted keys are aborted and purged from cache.
 * - Collapsed keys have any in-flight fetch aborted and their 'loading' state cleared so
 *   re-expanding the same revision always triggers a fresh fetch (never stuck loading).
 * - Expanded keys fetch whenever uncached, stale by (version + updated_at), or stuck
 *   in 'loading' without a live in-flight fetch handle.
 */
export function reconcileBlackboardCache(
  metas: readonly StateMeta[],
  expandedKeys: ReadonlySet<string>,
  prevLoaded: ReadonlyMap<string, LoadedEntryState>,
  activeFetchKeys: ReadonlySet<string>,
): BlackboardReconcileResult {
  const metaByKey = new Map(metas.map((m) => [m.key, m]));
  const keysToAbort: string[] = [];

  for (const activeKey of activeFetchKeys) {
    if (!metaByKey.has(activeKey) || !expandedKeys.has(activeKey)) {
      keysToAbort.push(activeKey);
    }
  }
  const abortedSet = new Set(keysToAbort);

  let loadedChanged = false;
  const nextLoaded = new Map<string, LoadedEntryState>();
  for (const [k, state] of prevLoaded.entries()) {
    if (!metaByKey.has(k)) {
      loadedChanged = true;
      continue;
    }
    if (!expandedKeys.has(k) && state.kind === 'loading') {
      loadedChanged = true;
      continue;
    }
    nextLoaded.set(k, state);
  }

  const entriesToFetch: StateMeta[] = [];
  for (const k of expandedKeys) {
    const meta = metaByKey.get(k);
    if (!meta) continue;
    const rev = stateRevisionKey(meta);
    const cur = nextLoaded.get(k);
    if (cur === undefined) {
      entriesToFetch.push(meta);
      continue;
    }
    switch (cur.kind) {
      case 'loading':
        if (cur.revision !== rev || !activeFetchKeys.has(k) || abortedSet.has(k)) {
          entriesToFetch.push(meta);
        }
        break;
      case 'ready':
      case 'missing':
      case 'failed':
        if (cur.revision !== rev) {
          entriesToFetch.push(meta);
        }
        break;
      default:
        assertNever(cur);
    }
  }

  return {
    nextLoaded: loadedChanged ? nextLoaded : prevLoaded,
    loadedChanged,
    keysToAbort,
    entriesToFetch,
  };
}
