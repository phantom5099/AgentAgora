import {
  parseApiErrorMessage,
  parseAuthMeResponse,
  parseListDriversResponse,
  parseListRoomsResponse,
  parseMemberMessagesResponse,
  parseMessageFrame,
  parseMobilePairResponse,
  parseMobileSessionsResponse,
  parseMobileStatusResponse,
  parseMobileTOTPSetupResponse,
  parseMobileTOTPStatusResponse,
  parseOkEnvelope,
  parsePostMessageResponse,
  parseRecentMessagesResponse,
  parseRoomDetailResponse,
  parseRoomEnvelope,
  parseStateEntry,
  parseSummonResponse,
  parseSyncEventFrame,
} from './parse';
import type {
  AuthMeResponse,
  ListDriversResponse,
  ListRoomsResponse,
  MemberMessagesResponse,
  Message,
  MobilePairRequest,
  MobilePairResponse,
  MobileSessionsResponse,
  MobileStatusResponse,
  MobileTOTPSetupResponse,
  MobileTOTPStatusResponse,
  PostMessageRequest,
  PostMessageResponse,
  RecentMessagesResponse,
  Room,
  RoomDetailResponse,
  StateEntry,
  SummonRequest,
  SummonResponse,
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

export function isAbortError(err: unknown): boolean {
  if (err instanceof DOMException) {
    return err.name === 'AbortError';
  }
  if (err instanceof Error) {
    return err.name === 'AbortError';
  }
  return false;
}

function withOptionalSignal(signal?: AbortSignal): RequestInit | undefined {
  return signal !== undefined ? { signal } : undefined;
}

async function requestJSON<T>(
  url: string,
  parser: (raw: unknown) => T,
  init?: RequestInit,
): Promise<T> {
  const res = await fetch(url, init);
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    try {
      const rawErr: unknown = await res.json();
      const parsedMsg = parseApiErrorMessage(rawErr);
      if (parsedMsg) msg = parsedMsg;
    } catch (err) {
      if (isAbortError(err)) throw err;
      msg = `HTTP ${res.status}`;
    }
    throw new ApiError(res.status, msg);
  }
  const payload: unknown = await res.json();
  return parser(payload);
}

function postJSON<T>(
  url: string,
  body: unknown,
  parser: (raw: unknown) => T,
  signal?: AbortSignal,
): Promise<T> {
  const init: RequestInit = {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
    ...(signal !== undefined ? { signal } : {}),
  };
  return requestJSON(url, parser, init);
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
  return requestJSON(`/api/v1/rooms${qs ? `?${qs}` : ''}`, parseListRoomsResponse, withOptionalSignal(signal));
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
  return requestJSON(
    `/api/v1/rooms/${encodeURIComponent(roomName)}${qs ? `?${qs}` : ''}`,
    parseRoomDetailResponse,
    withOptionalSignal(signal),
  );
}

export function fetchMemberMessages(
  roomName: string,
  sender: string,
  opts: { limit: number; beforeSeq?: number },
  signal?: AbortSignal,
): Promise<MemberMessagesResponse> {
  const q = new URLSearchParams({ sender, limit: String(opts.limit) });
  if (opts.beforeSeq !== undefined) q.set('before_seq', String(opts.beforeSeq));
  return requestJSON(
    `/api/v1/rooms/${encodeURIComponent(roomName)}/messages?${q}`,
    parseMemberMessagesResponse,
    withOptionalSignal(signal),
  );
}

export function fetchRoomStateEntry(
  roomName: string,
  key: string,
  signal?: AbortSignal,
): Promise<StateEntry> {
  const q = new URLSearchParams({ key });
  return requestJSON(
    `/api/v1/rooms/${encodeURIComponent(roomName)}/state?${q.toString()}`,
    parseStateEntry,
    withOptionalSignal(signal),
  );
}

export function fetchDrivers(signal?: AbortSignal): Promise<ListDriversResponse> {
  return requestJSON('/api/v1/drivers', parseListDriversResponse, withOptionalSignal(signal));
}

export function fetchRecentMessages(
  limit = 60,
  signal?: AbortSignal,
): Promise<RecentMessagesResponse> {
  return requestJSON(
    `/api/v1/messages?limit=${limit}`,
    parseRecentMessagesResponse,
    withOptionalSignal(signal),
  );
}

export function postRoomMessage(
  req: PostMessageRequest,
  signal?: AbortSignal,
): Promise<PostMessageResponse> {
  return postJSON('/api/v1/rooms/post', req, parsePostMessageResponse, signal);
}

export function resumeRoom(room: string, signal?: AbortSignal): Promise<{ readonly room: Room }> {
  return postJSON('/api/v1/rooms/resume', { room }, parseRoomEnvelope, signal);
}

export function closeRoom(room: string, signal?: AbortSignal): Promise<{ readonly room: Room }> {
  return postJSON('/api/v1/rooms/close', { room }, parseRoomEnvelope, signal);
}

export function summonAgent(req: SummonRequest, signal?: AbortSignal): Promise<SummonResponse> {
  return postJSON('/api/v1/rooms/summon', req, parseSummonResponse, signal);
}

export function fetchAuthMe(signal?: AbortSignal): Promise<AuthMeResponse> {
  return requestJSON('/api/v1/auth/me', parseAuthMeResponse, withOptionalSignal(signal));
}

export function redeemMobilePair(
  req: { readonly code: string; readonly label?: string },
  signal?: AbortSignal,
): Promise<AuthMeResponse> {
  return postJSON('/api/v1/auth/pair', req, parseAuthMeResponse, signal);
}

export function verifyMobileTOTP(
  req: { readonly code: string; readonly label?: string },
  signal?: AbortSignal,
): Promise<AuthMeResponse> {
  return postJSON('/api/v1/auth/totp', req, parseAuthMeResponse, signal);
}

export function logoutMobile(signal?: AbortSignal): Promise<void> {
  return postJSON('/api/v1/auth/logout', {}, parseOkEnvelope, signal);
}

export function fetchMobileStatus(signal?: AbortSignal): Promise<MobileStatusResponse> {
  return requestJSON('/api/v1/mobile/status', parseMobileStatusResponse, withOptionalSignal(signal));
}

export function createMobilePair(
  req: MobilePairRequest,
  signal?: AbortSignal,
): Promise<MobilePairResponse> {
  return postJSON('/api/v1/mobile/pair', req, parseMobilePairResponse, signal);
}

export function fetchMobileSessions(signal?: AbortSignal): Promise<MobileSessionsResponse> {
  return requestJSON(
    '/api/v1/mobile/sessions',
    parseMobileSessionsResponse,
    withOptionalSignal(signal),
  );
}

const MOBILE_SESSION_ID_RE = /^[a-zA-Z0-9_-]{1,64}$/;

export function revokeMobileSession(id: string, signal?: AbortSignal): Promise<void> {
  const trimmed = id.trim();
  if (!MOBILE_SESSION_ID_RE.test(trimmed)) {
    return Promise.reject(new ApiError(400, 'invalid mobile session id'));
  }
  const init: RequestInit = {
    method: 'DELETE',
    ...(signal !== undefined ? { signal } : {}),
  };
  return requestJSON(
    `/api/v1/mobile/sessions/${encodeURIComponent(trimmed)}`,
    parseOkEnvelope,
    init,
  );
}

export function revokeAllMobileSessions(signal?: AbortSignal): Promise<void> {
  const init: RequestInit = {
    method: 'DELETE',
    ...(signal !== undefined ? { signal } : {}),
  };
  return requestJSON('/api/v1/mobile/sessions', parseOkEnvelope, init);
}

export function setupMobileTOTP(
  req: { readonly account?: string },
  signal?: AbortSignal,
): Promise<MobileTOTPSetupResponse> {
  return postJSON('/api/v1/mobile/totp/setup', req, parseMobileTOTPSetupResponse, signal);
}

export function confirmMobileTOTP(
  req: { readonly code: string; readonly allow_summon?: boolean },
  signal?: AbortSignal,
): Promise<MobileTOTPStatusResponse> {
  return postJSON('/api/v1/mobile/totp/confirm', req, parseMobileTOTPStatusResponse, signal);
}

export function disableMobileTOTP(signal?: AbortSignal): Promise<MobileTOTPStatusResponse> {
  const init: RequestInit = {
    method: 'DELETE',
    ...(signal !== undefined ? { signal } : {}),
  };
  return requestJSON('/api/v1/mobile/totp', parseMobileTOTPStatusResponse, init);
}

export interface GlobalStreamHandlers {
  readonly onMessage: (msg: Message) => void;
  readonly onSync: (ev: SyncEvent) => void;
  readonly onOpen: () => void;
  readonly onError: () => void;
}

export interface GlobalEventStream {
  readonly close: () => void;
  readonly ensureConnected: () => void;
}

/**
 * Maintains one global SSE connection across all rooms (no reconnect on room switch).
 * Automatically recreates EventSource with bounded backoff if a proxy/non-200 error moves it to CLOSED,
 * and exposes ensureConnected() for mobile visibilitychange / online resume.
 */
export function subscribeGlobalEvents(handlers: GlobalStreamHandlers): GlobalEventStream {
  let closedByCaller = false;
  let es: EventSource | null = null;
  let retryTimer: number | null = null;
  let retryDelayMs = 1000;

  const onSyncEvent = (ev: Event) => {
    if (!(ev instanceof MessageEvent) || typeof ev.data !== 'string' || !ev.data) return;
    let raw: unknown;
    try {
      raw = JSON.parse(ev.data);
    } catch {
      return;
    }
    const parsed = parseSyncEventFrame(raw);
    if (parsed) {
      handlers.onSync(parsed);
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
      if (typeof ev.data !== 'string' || !ev.data) return;
      let raw: unknown;
      try {
        raw = JSON.parse(ev.data);
      } catch {
        return;
      }
      const msg = parseMessageFrame(raw);
      if (msg) {
        handlers.onMessage(msg);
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

  return {
    close: () => {
      closedByCaller = true;
      if (retryTimer !== null) {
        window.clearTimeout(retryTimer);
        retryTimer = null;
      }
      cleanupCurrent();
    },
    ensureConnected: () => {
      if (closedByCaller) return;
      if (es && es.readyState === EventSource.OPEN) return;
      if (retryTimer !== null) {
        window.clearTimeout(retryTimer);
        retryTimer = null;
      }
      retryDelayMs = 1000;
      connect();
    },
  };
}
