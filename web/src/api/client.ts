import type {
  ListDriversResponse,
  ListRoomsResponse,
  Message,
  PostMessageRequest,
  PostMessageResponse,
  RecentMessagesResponse,
  Room,
  RoomDetailResponse,
  SyncEvent,
} from './types';

export class ApiError extends Error {
  readonly status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
  }
}

async function requestJSON<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, init);
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    try {
      const data = (await res.json()) as { error?: string };
      if (data?.error) msg = data.error;
    } catch {
      // Fallback to HTTP status line when response is not JSON.
    }
    throw new ApiError(res.status, msg);
  }
  return (await res.json()) as T;
}

export function fetchRooms(
  opts: { includeEmpty?: boolean; includeClosed?: boolean; workspace?: string } = {},
  signal?: AbortSignal,
): Promise<ListRoomsResponse> {
  const q = new URLSearchParams();
  if (opts.includeEmpty) q.set('include_empty', '1');
  if (opts.includeClosed) q.set('include_closed', '1');
  if (opts.workspace) q.set('workspace', opts.workspace);
  const qs = q.toString();
  return requestJSON<ListRoomsResponse>(`/api/v1/rooms${qs ? `?${qs}` : ''}`, { signal });
}

export function fetchRoomDetail(
  roomName: string,
  opts: { limit?: number; beforeSeq?: number } = {},
  signal?: AbortSignal,
): Promise<RoomDetailResponse> {
  const q = new URLSearchParams();
  if (opts.limit && opts.limit > 0) q.set('limit', String(opts.limit));
  if (opts.beforeSeq && opts.beforeSeq > 0) q.set('before_seq', String(opts.beforeSeq));
  const qs = q.toString();
  return requestJSON<RoomDetailResponse>(
    `/api/v1/rooms/${encodeURIComponent(roomName)}${qs ? `?${qs}` : ''}`,
    { signal },
  );
}

export function fetchDrivers(signal?: AbortSignal): Promise<ListDriversResponse> {
  return requestJSON<ListDriversResponse>('/api/v1/drivers', { signal });
}

export function fetchRecentMessages(
  limit = 60,
  signal?: AbortSignal,
): Promise<RecentMessagesResponse> {
  return requestJSON<RecentMessagesResponse>(`/api/v1/messages?limit=${limit}`, { signal });
}

export function postRoomMessage(req: PostMessageRequest): Promise<PostMessageResponse> {
  return requestJSON<PostMessageResponse>('/api/v1/rooms/post', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
}

export function resumeRoom(room: string): Promise<{ room: Room }> {
  return requestJSON<{ room: Room }>('/api/v1/rooms/resume', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ room }),
  });
}

export function closeRoom(room: string): Promise<{ room: Room }> {
  return requestJSON<{ room: Room }>('/api/v1/rooms/close', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ room }),
  });
}

export interface GlobalStreamHandlers {
  onMessage: (msg: Message) => void;
  onSync: (ev: SyncEvent) => void;
  onOpen: () => void;
  onError: () => void;
}

/**
 * Maintains one global SSE connection across all rooms (no reconnect on room switch).
 * Automatically recreates EventSource with bounded backoff if a proxy/non-200 error moves it to CLOSED.
 */
export function subscribeGlobalEvents(handlers: GlobalStreamHandlers): () => void {
  let closedByCaller = false;
  let es: EventSource | null = null;
  let retryTimer: number | null = null;
  let retryDelayMs = 1000;

  const onSyncEvent = (ev: Event) => {
    const data = (ev as MessageEvent<string>).data;
    if (!data) return;
    try {
      const parsed = JSON.parse(data) as SyncEvent;
      if (parsed && typeof parsed.room === 'string') {
        handlers.onSync(parsed);
      }
    } catch {
      // Ignore malformed sync frames.
    }
  };

  const cleanupCurrent = () => {
    if (!es) return;
    es.removeEventListener('sync', onSyncEvent);
    es.onopen = null;
    es.onerror = null;
    es.onmessage = null;
    es.close();
    es = null;
  };

  const connect = () => {
    if (closedByCaller) return;
    cleanupCurrent();

    const current = new EventSource('/api/v1/events');
    es = current;

    current.onopen = () => {
      retryDelayMs = 1000;
      handlers.onOpen();
    };

    current.onmessage = (ev) => {
      if (!ev.data) return;
      try {
        const msg = JSON.parse(ev.data) as Message;
        if (msg && typeof msg.room === 'string' && typeof msg.seq === 'number') {
          handlers.onMessage(msg);
        }
      } catch {
        // Ignore malformed frames.
      }
    };

    current.addEventListener('sync', onSyncEvent);

    current.onerror = () => {
      if (closedByCaller) return;
      handlers.onError();
      // Non-200 proxy responses transition EventSource permanently to CLOSED; recreate with backoff.
      if (current.readyState === EventSource.CLOSED && retryTimer === null) {
        cleanupCurrent();
        const delay = retryDelayMs;
        retryDelayMs = Math.min(retryDelayMs * 2, 10000);
        retryTimer = window.setTimeout(() => {
          retryTimer = null;
          connect();
        }, delay);
      }
    };
  };

  connect();

  return () => {
    closedByCaller = true;
    if (retryTimer !== null) {
      window.clearTimeout(retryTimer);
      retryTimer = null;
    }
    cleanupCurrent();
  };
}
