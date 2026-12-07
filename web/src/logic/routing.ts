export type AppView = 'room' | 'firehose';

export interface RouteState {
  view: AppView;
  room: string;
}

export function parseRoute(search: string): RouteState {
  const params = new URLSearchParams(search);
  const rawView = params.get('view');
  const rawRoom = (params.get('room') ?? '').trim().replace(/^#/, '').toLowerCase();
  if (rawView === 'firehose') {
    return { view: 'firehose', room: rawRoom };
  }
  return { view: 'room', room: rawRoom };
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
