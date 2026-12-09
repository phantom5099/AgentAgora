export type AppView = 'room' | 'firehose';

export type RouteState =
  | { readonly view: 'room'; readonly room: string }
  | { readonly view: 'firehose'; readonly room: string };

const ROOM_SLUG_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/;

function parseRoomSlug(raw: string | null | undefined): string {
  const normalized = (raw ?? '').trim().replace(/^#/, '').toLowerCase();
  return ROOM_SLUG_RE.test(normalized) ? normalized : '';
}

export function parseRoute(search: string): RouteState {
  const params = new URLSearchParams(search);
  const rawView = params.get('view');
  const room = parseRoomSlug(params.get('room'));
  if (rawView === 'firehose') {
    return { view: 'firehose', room };
  }
  return { view: 'room', room };
}

export function buildRouteQuery(route: RouteState): string {
  const params = new URLSearchParams();
  if (route.view === 'firehose') {
    params.set('view', 'firehose');
    if (route.room) params.set('room', route.room);
  } else if (route.room) {
    params.set('room', route.room);
  }
  const qs = params.toString();
  return qs ? `?${qs}` : '';
}

export function syncRouteToURL(route: RouteState): void {
  const target = `${window.location.pathname}${buildRouteQuery(route)}`;
  const current = `${window.location.pathname}${window.location.search}`;
  if (target !== current) {
    window.history.replaceState(null, '', target);
  }
}

/**
 * Purely extracts ?pair= from a query string and returns the remaining query without the secret pair code.
 */
export function extractPairCodeFromSearch(search: string): {
  readonly pairCode: string;
  readonly cleanedSearch: string;
} {
  const params = new URLSearchParams(search);
  const pairCode = params.get('pair')?.trim() ?? '';
  if (!pairCode) {
    return { pairCode: '', cleanedSearch: search };
  }
  params.delete('pair');
  const qs = params.toString();
  return { pairCode, cleanedSearch: qs ? `?${qs}` : '' };
}

/**
 * Extracts one-time ?pair= code from the current URL and strips it immediately
 * via replaceState so credentials never linger in browser history.
 */
export function consumePairCodeFromURL(): string {
  const { pairCode, cleanedSearch } = extractPairCodeFromSearch(window.location.search);
  if (!pairCode) return '';
  const nextURL = `${window.location.pathname}${cleanedSearch}${window.location.hash}`;
  window.history.replaceState(null, '', nextURL);
  return pairCode;
}
