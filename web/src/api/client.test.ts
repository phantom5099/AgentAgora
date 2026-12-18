import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  ApiError,
  fetchAuthMe,
  fetchMemberMessages,
  fetchRoomDetail,
  fetchRooms,
  fetchRoomStateEntry,
  isAbortError,
  postRoomMessage,
  revokeMobileSession,
} from './client';
import {
  parseAuthMeResponse,
  parseListDriversResponse,
  parseListRoomsResponse,
  parseMemberMessagesResponse,
  parseMessageFrame,
  parseMobileStatusResponse,
  parsePostMessageResponse,
  parseRecentMessagesResponse,
  parseRoomDetailResponse,
  parseStateEntry,
  parseSummonResponse,
  parseSyncEventFrame,
} from './parse';

describe('API boundary parsers (Parse, dont validate)', () => {
  it('normalizes omitted optional arrays and maps unknown protocol enums explicitly', () => {
    const rooms = parseListRoomsResponse({
      daemon_version: '0.3.0',
      rooms: [
        {
          name: 'dev',
          seq: 3,
          closed: false,
          last_activity_at: '2026-12-07T00:00:00Z',
        },
        { bad: true },
      ],
    });
    expect(rooms.rooms).toHaveLength(1);
    expect(rooms.rooms[0]?.online_members).toEqual([]);
    expect(rooms.rooms[0]?.workspaces).toEqual([]);
    expect(rooms.rooms[0]?.loop_guard_paused).toBe(false);

    const detail = parseRoomDetailResponse({
      room: {
        name: 'dev',
        seq: 1,
        max_hops: 20,
        consecutive_wakes: 0,
        closed: false,
        updated_at: '2026-12-07T00:00:00Z',
      },
      events: [
        {
          id: 1,
          room: 'dev',
          kind: 'future_event_kind',
          after_seq: 1,
          created_at: '2026-12-07T00:00:00Z',
        },
      ],
    });
    expect(detail.members).toEqual([]);
    expect(detail.recent_messages).toEqual([]);
    expect(detail.active_wakes).toEqual([]);
    expect(detail.has_more_history).toBe(false);
    expect(detail.events[0]?.kind).toBe('unknown');
  });

  it('drops malformed SSE message and sync frames cleanly instead of passing broken objects', () => {
    expect(parseMessageFrame({ room: 'dev', seq: 1 })).toBeNull();
    expect(parseMessageFrame(null)).toBeNull();
    const valid = parseMessageFrame({
      room: 'dev',
      seq: 2,
      sender_handle: 'codex',
      body: 'hello',
      wake: true,
      created_at: '2026-12-07T00:00:00Z',
      receipts: [{ handle: 'bob', status: 'future_status' }],
    });
    expect(valid?.mentions).toEqual([]);
    expect(valid?.refs).toEqual([]);
    expect(valid?.receipts[0]?.status).toBe('unknown');

    expect(parseSyncEventFrame({ reason: 'member' })).toBeNull();
    expect(parseSyncEventFrame({ room: 'dev', reason: 'future_reason' })).toEqual({
      room: 'dev',
      reason: 'unknown',
    });
  });

  it('rejects malformed HTTP room detail and list envelopes at the boundary', () => {
    expect(() => parseRoomDetailResponse({ room: { name: 'dev' } })).toThrow();
    expect(() =>
      parseRoomDetailResponse({
        room: {
          name: 'dev',
          seq: 1,
          max_hops: 20,
          consecutive_wakes: 0,
          closed: false,
          updated_at: '2026-12-07T00:00:00Z',
        },
        members: 'bad',
      }),
    ).toThrow();
    expect(() => parseListRoomsResponse({ ok: true })).toThrow();
    expect(() => parseListRoomsResponse({ rooms: 'bad' })).toThrow();
    expect(() => parseRecentMessagesResponse({ ok: true })).toThrow();
    expect(() => parseListDriversResponse({ drivers: {} })).toThrow();
    expect(parseListRoomsResponse({ rooms: null }).rooms).toEqual([]);

    // Non-throwing SSE frame parser must drop malformed receipts cleanly without throwing.
    expect(
      parseMessageFrame({
        seq: 5,
        room: 'dev',
        sender_handle: 'alice',
        body: 'hi',
        wake: false,
        created_at: '2026-12-07T00:00:00Z',
        receipts: 'bad',
      }),
    ).toBeNull();

    // HTTP POST response parser must still reject malformed top-level receipts strictly.
    expect(() =>
      parsePostMessageResponse({
        message: {
          seq: 5,
          room: 'dev',
          sender_handle: 'alice',
          body: 'hi',
          wake: false,
          created_at: '2026-12-07T00:00:00Z',
        },
        receipts: 'bad',
        consecutive_wakes: 0,
        max_hops: 20,
      }),
    ).toThrow();
  });
});

describe('HTTP client error envelope and AbortSignal handling', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('fetches a room-scoped sender page with an exclusive cursor and validates the response', async () => {
    const ac = new AbortController();
    const spy = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      Response.json({
        messages: [{
          seq: 19, room: 'demo', sender_handle: 'art5', body: 'hello', wake: false,
          created_at: '2026-12-07T00:00:00Z',
        }],
        has_more_history: true,
      }),
    );
    const page = await fetchMemberMessages('demo', '@art5', { limit: 1, beforeSeq: 43 }, ac.signal);
    expect(spy).toHaveBeenCalledWith(
      '/api/v1/rooms/demo/messages?sender=%40art5&limit=1&before_seq=43',
      { signal: ac.signal },
    );
    expect(page.messages[0]).toMatchObject({ seq: 19, sender_handle: 'art5', refs: [], receipts: [] });
    expect(page.has_more_history).toBe(true);
    expect(() => parseMemberMessagesResponse({ messages: [] })).toThrow();
    expect(() => parseMemberMessagesResponse({ messages: [{}], has_more_history: false })).toThrow();
  });

  it('parses structured JSON error envelopes and falls back to HTTP status for plain-text errors', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ error: 'room not found' }), {
          status: 404,
          headers: { 'Content-Type': 'application/json' },
        }),
      )
      .mockResolvedValueOnce(new Response('bad gateway', { status: 502 }));

    await expect(fetchRoomDetail('missing')).rejects.toMatchObject({
      name: 'ApiError',
      status: 404,
      message: 'room not found',
    });

    await expect(fetchRooms()).rejects.toEqual(new ApiError(502, 'HTTP 502'));
    expect(fetchSpy).toHaveBeenCalledTimes(2);
  });

  it('forwards AbortSignal on POST write calls and identifies AbortError safely without throwing on non-Error values', async () => {
    const ac = new AbortController();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (_url, init) => {
      expect(init?.signal).toBe(ac.signal);
      throw new DOMException('aborted', 'AbortError');
    });

    try {
      await postRoomMessage(
        { room: 'dev', handle: 'human', body: 'hi', wake: false },
        ac.signal,
      );
      expect.unreachable('expected postRoomMessage to reject');
    } catch (err) {
      expect(isAbortError(err)).toBe(true);
    }

    expect(isAbortError(null)).toBe(false);
    expect(isAbortError('AbortError')).toBe(false);
    expect(isAbortError(new Error('network'))).toBe(false);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
  });

  it('rethrows AbortError instead of converting it to ApiError when aborted during non-2xx body read', async () => {
    const fakeResp = new Response('', { status: 500 });
    vi.spyOn(fakeResp, 'json').mockRejectedValueOnce(new DOMException('aborted', 'AbortError'));
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(fakeResp);

    try {
      await fetchRooms();
      expect.unreachable('expected fetchRooms to reject with AbortError');
    } catch (err) {
      expect(isAbortError(err)).toBe(true);
      expect(err).not.toBeInstanceOf(ApiError);
    }
  });

  it('parses mobile auth, status, and summon envelopes strictly and surfaces 401 ApiError', async () => {
    const auth = parseAuthMeResponse({
      mobile_mode: true,
      authenticated: true,
      allow_summon: true,
      totp_enabled: true,
      session_id: 'abc123',
      label: 'iPhone',
      auth_method: 'future_method',
    });
    expect(auth.auth_method).toBe('unknown');

    const status = parseMobileStatusResponse({
      enabled: true,
      listen_addr: '0.0.0.0:4319',
      active_sessions: 2,
      totp_enabled: true,
      totp_allow_summon: true,
      suggested_urls: ['http://192.168.1.10:4319'],
    });
    expect(status.suggested_urls).toEqual(['http://192.168.1.10:4319']);

    const summon = parseSummonResponse({
      status: 'future_status',
      room: 'demo',
      handle: 'codex',
      driver: 'codex',
      message_seq: 9,
    });
    expect(summon.status).toBe('unknown');

    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(JSON.stringify({ error: 'mobile authentication required' }), {
        status: 401,
        headers: { 'Content-Type': 'application/json' },
      }),
    );
    await expect(fetchAuthMe()).rejects.toMatchObject({
      name: 'ApiError',
      status: 401,
      message: 'mobile authentication required',
    });

    const spy = vi.spyOn(globalThis, 'fetch');
    await expect(revokeMobileSession('.')).rejects.toMatchObject({
      name: 'ApiError',
      status: 400,
    });
    await expect(revokeMobileSession('..')).rejects.toMatchObject({
      name: 'ApiError',
      status: 400,
    });
    expect(spy).not.toHaveBeenCalled();
  });

  it('parses lightweight StateMeta in room detail and fetches full StateEntry with encoded key', async () => {
    const detail = parseRoomDetailResponse({
      room: {
        name: 'demo',
        seq: 1,
        max_hops: 20,
        consecutive_wakes: 0,
        closed: false,
        updated_at: '2026-12-11T00:00:00Z',
      },
      state: [
        {
          room: 'demo',
          key: 'plan',
          summary: '核心架构规划',
          size_bytes: 1280,
          lines: 42,
          version: 3,
          updated_by: 'codex',
          updated_at: '2026-12-11T00:00:00Z',
        },
        {
          room: 'demo',
          key: 'legacy',
          size_bytes: 12,
          lines: 1,
          version: 1,
          updated_at: '2026-12-11T00:00:00Z',
        },
        {
          room: 'demo',
          key: 'bad-negative',
          size_bytes: -1,
          lines: 1,
          version: 1,
          updated_at: '2026-12-11T00:00:00Z',
        },
      ],
    });
    expect(detail.state).toEqual([
      {
        room: 'demo',
        key: 'plan',
        summary: '核心架构规划',
        size_bytes: 1280,
        lines: 42,
        version: 3,
        updated_by: 'codex',
        updated_at: '2026-12-11T00:00:00Z',
      },
      {
        room: 'demo',
        key: 'legacy',
        size_bytes: 12,
        lines: 1,
        version: 1,
        updated_at: '2026-12-11T00:00:00Z',
      },
    ]);

    expect(() =>
      parseStateEntry({
        room: 'demo',
        key: 'plan',
        size_bytes: 12,
        lines: 2,
        version: 2,
        updated_at: '2026-12-11T00:00:00Z',
      }),
    ).toThrow();

    const ac = new AbortController();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          room: 'demo',
          key: 'docs/api spec',
          summary: '接口规范',
          value: '# Title\nBody',
          size_bytes: 12,
          lines: 2,
          version: 2,
          updated_by: 'agy',
          updated_at: '2026-12-11T00:00:00Z',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      ),
    );
    const entry = await fetchRoomStateEntry('demo', 'docs/api spec', ac.signal);
    expect(entry.value).toBe('# Title\nBody');
    expect(entry.summary).toBe('接口规范');
    expect(fetchSpy).toHaveBeenCalledWith(
      '/api/v1/rooms/demo/state?key=docs%2Fapi+spec',
      { signal: ac.signal },
    );
  });
});
