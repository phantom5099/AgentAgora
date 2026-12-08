import { useCallback, useEffect, useRef, useState } from 'preact/hooks';
import {
  closeRoom,
  fetchDrivers,
  fetchRecentMessages,
  fetchRoomDetail,
  fetchRooms,
  isAbortError,
  postRoomMessage,
  resumeRoom,
  subscribeGlobalEvents,
} from '../api/client';
import type { RoomDetailResponse, SyncEvent } from '../api/types';
import {
  mergeFirehoseDesc,
  mergeMessagesAsc,
  mergeOlderRoomPage,
  mergeRoomDetailSnapshot,
} from '../logic/format';
import { parseRoute, syncRouteToURL, type RouteState } from '../logic/routing';
import { DetailDrawer, type DetailTab } from './DetailDrawer';
import { DriversDrawer, type DriversLoadState } from './DriversDrawer';
import { FirehoseView, type FirehoseLoadState } from './FirehoseView';
import { MessageStream } from './MessageStream';
import { Sidebar, type RoomsLoadState } from './Sidebar';

const THEME_KEY = 'agentagora.theme';
const MAX_FIREHOSE_ITEMS = 200;
const DETAIL_PAGE_SIZE = 50;
const SYNC_DEBOUNCE_MS = 120;

type RoomDetailLoadState =
  | { readonly kind: 'idle' }
  | { readonly kind: 'loading'; readonly room: string }
  | { readonly kind: 'ready'; readonly room: string; readonly detail: RoomDetailResponse }
  | { readonly kind: 'failed'; readonly room: string; readonly error: string };

type RightDrawerState =
  | { readonly kind: 'closed' }
  | { readonly kind: 'detail'; readonly tab: DetailTab }
  | { readonly kind: 'drivers' };

function loadInitialTheme(): 'light' | 'dark' {
  try {
    const saved = localStorage.getItem(THEME_KEY);
    if (saved === 'dark' || saved === 'light') return saved;
  } catch {
    return 'light';
  }
  return 'light';
}

function errorMessage(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

export function App() {
  const [theme, setTheme] = useState<'light' | 'dark'>(loadInitialTheme);
  const [route, setRoute] = useState<RouteState>(() => parseRoute(window.location.search));

  const [daemonVersion, setDaemonVersion] = useState('');
  const [roomsState, setRoomsState] = useState<RoomsLoadState>({ kind: 'loading' });
  const [unreadRooms, setUnreadRooms] = useState<Set<string>>(new Set());

  const [detailState, setDetailState] = useState<RoomDetailLoadState>(() =>
    route.view === 'room' && route.room
      ? { kind: 'loading', room: route.room }
      : { kind: 'idle' },
  );
  const [loadingMore, setLoadingMore] = useState(false);
  const [loadMoreError, setLoadMoreError] = useState('');

  const [rightDrawer, setRightDrawer] = useState<RightDrawerState>({ kind: 'closed' });
  const [lastDetailTab, setLastDetailTab] = useState<DetailTab>('members');
  const [edgeFilter, setEdgeFilter] = useState<{ readonly from: string; readonly to: string } | null>(null);

  const [driversState, setDriversState] = useState<DriversLoadState>({ kind: 'idle' });
  const [firehoseState, setFirehoseState] = useState<FirehoseLoadState>({
    kind: 'loading',
    messages: [],
  });
  const [disconnected, setDisconnected] = useState(false);

  // Refs for stable SSE callbacks without reconnecting EventSource on room changes.
  const routeRef = useRef(route);
  const detailStateRef = useRef(detailState);
  const wasDisconnectedRef = useRef(false);
  const detailAbortRef = useRef<AbortController | null>(null);
  const loadMoreAbortRef = useRef<AbortController | null>(null);
  const roomsAbortRef = useRef<AbortController | null>(null);
  const driversAbortRef = useRef<AbortController | null>(null);
  const firehoseAbortRef = useRef<AbortController | null>(null);
  const mutationAbortsRef = useRef<Set<AbortController>>(new Set());
  const syncRoomsTimerRef = useRef<number | null>(null);
  const syncDetailTimerRef = useRef<number | null>(null);

  routeRef.current = route;
  detailStateRef.current = detailState;

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
    try {
      localStorage.setItem(THEME_KEY, theme);
    } catch {
      // Ignore storage error in restricted browser contexts.
      void 0;
    }
  }, [theme]);

  useEffect(() => {
    syncRouteToURL(route);
  }, [route]);

  const loadRooms = useCallback(async () => {
    roomsAbortRef.current?.abort();
    const ac = new AbortController();
    roomsAbortRef.current = ac;
    try {
      const resp = await fetchRooms({ includeEmpty: true, includeClosed: true }, ac.signal);
      if (ac.signal.aborted) return;
      if (resp.daemon_version) setDaemonVersion(resp.daemon_version);
      setRoomsState({ kind: 'ready', rooms: resp.rooms });

      if (!routeRef.current.room && routeRef.current.view === 'room' && resp.rooms.length > 0) {
        const firstOpen = resp.rooms.find((r) => !r.closed) ?? resp.rooms[0];
        if (firstOpen) {
          setRoute({ view: 'room', room: firstOpen.name });
        }
      }
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err)) return;
      const msg = errorMessage(err, '加载房间列表失败');
      setRoomsState((prev) => ({
        kind: 'failed',
        error: msg,
        rooms: prev.kind === 'loading' ? [] : prev.rooms,
      }));
    }
  }, []);

  const loadRoomDetail = useCallback(async (roomName: string, opts: { silent?: boolean } = {}) => {
    if (!roomName) {
      detailAbortRef.current?.abort();
      setDetailState({ kind: 'idle' });
      return;
    }
    if (opts.silent) {
      if (routeRef.current.view !== 'room' || routeRef.current.room !== roomName) {
        return;
      }
      // Never let a background SSE silent refresh abort an in-flight cold room load.
      const cur = detailStateRef.current;
      if (cur.kind !== 'ready' || cur.room !== roomName) {
        return;
      }
    }

    detailAbortRef.current?.abort();
    const ac = new AbortController();
    detailAbortRef.current = ac;
    if (!opts.silent) {
      setDetailState((prev) =>
        prev.kind === 'ready' && prev.room === roomName
          ? prev
          : { kind: 'loading', room: roomName },
      );
    }
    try {
      const resp = await fetchRoomDetail(roomName, { limit: DETAIL_PAGE_SIZE }, ac.signal);
      if (ac.signal.aborted || routeRef.current.room !== roomName) return;
      if (resp.daemon_version) setDaemonVersion(resp.daemon_version);
      setDetailState((prev) => {
        const prevDetail = prev.kind === 'ready' && prev.room === roomName ? prev.detail : null;
        return {
          kind: 'ready',
          room: roomName,
          detail: mergeRoomDetailSnapshot(prevDetail, resp, Boolean(opts.silent)),
        };
      });
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err) || routeRef.current.room !== roomName) return;
      if (!opts.silent) {
        setDetailState({
          kind: 'failed',
          room: roomName,
          error: errorMessage(err, '加载房间详情失败'),
        });
      }
    }
  }, []);

  const loadDrivers = useCallback(async () => {
    driversAbortRef.current?.abort();
    const ac = new AbortController();
    driversAbortRef.current = ac;
    setDriversState((prev) => ({
      kind: 'loading',
      drivers: prev.kind === 'idle' ? [] : prev.drivers,
    }));
    try {
      const resp = await fetchDrivers(ac.signal);
      if (ac.signal.aborted) return;
      setDriversState({ kind: 'ready', drivers: resp.drivers });
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err)) return;
      const msg = errorMessage(err, '驱动探测失败');
      setDriversState((prev) => ({
        kind: 'failed',
        error: msg,
        drivers: prev.kind === 'idle' ? [] : prev.drivers,
      }));
    }
  }, []);

  const loadFirehose = useCallback(async () => {
    firehoseAbortRef.current?.abort();
    const ac = new AbortController();
    firehoseAbortRef.current = ac;
    setFirehoseState((prev) => ({ kind: 'loading', messages: prev.messages }));
    try {
      const resp = await fetchRecentMessages(60, ac.signal);
      if (ac.signal.aborted) return;
      if (resp.daemon_version) setDaemonVersion(resp.daemon_version);
      setFirehoseState((prev) => ({
        kind: 'ready',
        messages: mergeFirehoseDesc(prev.messages, resp.messages, MAX_FIREHOSE_ITEMS),
      }));
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err)) return;
      const msg = errorMessage(err, '加载动态失败');
      setFirehoseState((prev) => ({
        kind: 'failed',
        error: msg,
        messages: prev.messages,
      }));
    }
  }, []);

  const scheduleRoomsRefresh = useCallback(() => {
    if (syncRoomsTimerRef.current !== null) return;
    syncRoomsTimerRef.current = window.setTimeout(() => {
      syncRoomsTimerRef.current = null;
      void loadRooms();
    }, SYNC_DEBOUNCE_MS);
  }, [loadRooms]);

  const scheduleDetailRefresh = useCallback(
    (roomName: string) => {
      if (!roomName) return;
      if (syncDetailTimerRef.current !== null) {
        window.clearTimeout(syncDetailTimerRef.current);
      }
      syncDetailTimerRef.current = window.setTimeout(() => {
        syncDetailTimerRef.current = null;
        if (routeRef.current.view === 'room' && routeRef.current.room === roomName) {
          void loadRoomDetail(roomName, { silent: true });
        }
      }, SYNC_DEBOUNCE_MS);
    },
    [loadRoomDetail],
  );

  // Initial rooms fetch + single global SSE lifecycle
  useEffect(() => {
    void loadRooms();

    const closeSSE = subscribeGlobalEvents({
      onOpen: () => {
        setDisconnected(false);
        if (wasDisconnectedRef.current) {
          wasDisconnectedRef.current = false;
          void loadRooms();
          const curRoute = routeRef.current;
          if (curRoute.view === 'firehose') {
            void loadFirehose();
          } else if (curRoute.room) {
            const curDetail = detailStateRef.current;
            const silent = curDetail.kind === 'ready' && curDetail.room === curRoute.room;
            void loadRoomDetail(curRoute.room, { silent });
          }
        }
      },
      onError: () => {
        wasDisconnectedRef.current = true;
        setDisconnected(true);
      },
      onMessage: (msg) => {
        setFirehoseState((prev) => ({
          ...prev,
          messages: mergeFirehoseDesc(prev.messages, [msg], MAX_FIREHOSE_ITEMS),
        }));

        const curRoute = routeRef.current;
        const viewingThisRoom = curRoute.view === 'room' && curRoute.room === msg.room;
        if (viewingThisRoom) {
          setDetailState((prev) => {
            if (prev.kind !== 'ready' || prev.room !== msg.room) return prev;
            return {
              kind: 'ready',
              room: prev.room,
              detail: {
                ...prev.detail,
                room: {
                  ...prev.detail.room,
                  seq: Math.max(prev.detail.room.seq, msg.seq),
                  updated_at: msg.created_at,
                },
                recent_messages: mergeMessagesAsc(prev.detail.recent_messages, [msg]),
              },
            };
          });
          scheduleDetailRefresh(msg.room);
        } else {
          setUnreadRooms((prev) => {
            if (prev.has(msg.room)) return prev;
            const next = new Set(prev);
            next.add(msg.room);
            return next;
          });
        }
        scheduleRoomsRefresh();
      },
      onSync: (ev: SyncEvent) => {
        scheduleRoomsRefresh();
        const curRoute = routeRef.current;
        if (curRoute.view === 'room' && curRoute.room && (!ev.room || ev.room === curRoute.room)) {
          scheduleDetailRefresh(curRoute.room);
        }
      },
    });

    return () => {
      closeSSE();
      roomsAbortRef.current?.abort();
      detailAbortRef.current?.abort();
      loadMoreAbortRef.current?.abort();
      driversAbortRef.current?.abort();
      firehoseAbortRef.current?.abort();
      for (const ac of mutationAbortsRef.current) {
        ac.abort();
      }
      mutationAbortsRef.current.clear();
      if (syncRoomsTimerRef.current !== null) window.clearTimeout(syncRoomsTimerRef.current);
      if (syncDetailTimerRef.current !== null) window.clearTimeout(syncDetailTimerRef.current);
    };
  }, [loadRooms, loadRoomDetail, loadFirehose, scheduleRoomsRefresh, scheduleDetailRefresh]);

  // Load room detail whenever selected room changes; abort stale detail/pagination immediately on leave.
  useEffect(() => {
    setEdgeFilter(null);
    setLoadMoreError('');
    loadMoreAbortRef.current?.abort();
    setLoadingMore(false);

    if (route.view === 'room' && route.room) {
      setUnreadRooms((prev) => {
        if (!prev.has(route.room)) return prev;
        const next = new Set(prev);
        next.delete(route.room);
        return next;
      });
      void loadRoomDetail(route.room);
    } else {
      detailAbortRef.current?.abort();
    }

    return () => {
      detailAbortRef.current?.abort();
      loadMoreAbortRef.current?.abort();
    };
  }, [route.view, route.room, loadRoomDetail]);

  // Fetch cross-room feed directly via GET /api/v1/messages when entering Firehose view; abort on exit.
  useEffect(() => {
    if (route.view !== 'firehose') {
      firehoseAbortRef.current?.abort();
      return;
    }
    void loadFirehose();
    return () => {
      firehoseAbortRef.current?.abort();
    };
  }, [route.view, loadFirehose]);

  // Probe local drivers when opening the Drivers drawer; abort cleanly when closing or switching drawers.
  useEffect(() => {
    if (rightDrawer.kind !== 'drivers') {
      driversAbortRef.current?.abort();
      return;
    }
    void loadDrivers();
    return () => {
      driversAbortRef.current?.abort();
    };
  }, [rightDrawer.kind, loadDrivers]);

  const closeRightDrawer = () => {
    setRightDrawer({ kind: 'closed' });
  };

  const handleSelectRoom = (roomName: string) => {
    setRoute({ view: 'room', room: roomName });
    setUnreadRooms((prev) => {
      if (!prev.has(roomName)) return prev;
      const next = new Set(prev);
      next.delete(roomName);
      return next;
    });
  };

  const handleSelectFirehose = () => {
    setRoute((prev) => ({ view: 'firehose', room: prev.room }));
    setRightDrawer((prev) => (prev.kind === 'detail' ? { kind: 'closed' } : prev));
  };

  const handleToggleDetail = () => {
    setRightDrawer((prev) =>
      prev.kind === 'detail' ? { kind: 'closed' } : { kind: 'detail', tab: lastDetailTab },
    );
  };

  const handleToggleDrivers = () => {
    setRightDrawer((prev) => (prev.kind === 'drivers' ? { kind: 'closed' } : { kind: 'drivers' }));
  };

  const handleLoadMore = async (targetRoom: string): Promise<boolean> => {
    const cur = detailStateRef.current;
    if (cur.kind !== 'ready' || cur.room !== targetRoom || loadingMore || !cur.detail.has_more_history) {
      return false;
    }
    const oldestSeq = cur.detail.recent_messages[0]?.seq;
    if (!oldestSeq || oldestSeq <= 1) {
      setDetailState((prev) =>
        prev.kind === 'ready' && prev.room === targetRoom
          ? { ...prev, detail: { ...prev.detail, has_more_history: false } }
          : prev,
      );
      return false;
    }
    loadMoreAbortRef.current?.abort();
    const ac = new AbortController();
    loadMoreAbortRef.current = ac;
    setLoadingMore(true);
    setLoadMoreError('');
    try {
      const resp = await fetchRoomDetail(
        targetRoom,
        { limit: DETAIL_PAGE_SIZE, beforeSeq: oldestSeq },
        ac.signal,
      );
      if (ac.signal.aborted || routeRef.current.room !== targetRoom) return false;
      setDetailState((prev) => {
        if (prev.kind !== 'ready' || prev.room !== targetRoom) return prev;
        return {
          ...prev,
          detail: mergeOlderRoomPage(prev.detail, resp),
        };
      });
      return true;
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err) || routeRef.current.room !== targetRoom) return false;
      setLoadMoreError(errorMessage(err, '加载更早消息失败'));
      return false;
    } finally {
      if (!ac.signal.aborted && routeRef.current.room === targetRoom) {
        setLoadingMore(false);
      }
    }
  };

  const refreshAfterMutation = async (targetRoom: string) => {
    const tasks: Promise<void>[] = [loadRooms()];
    if (routeRef.current.room === targetRoom && routeRef.current.view === 'room') {
      tasks.push(loadRoomDetail(targetRoom, { silent: true }));
    }
    await Promise.all(tasks);
  };

  const runMutation = async (
    targetRoom: string,
    op: (signal: AbortSignal) => Promise<unknown>,
  ) => {
    const ac = new AbortController();
    mutationAbortsRef.current.add(ac);
    try {
      await op(ac.signal);
    } finally {
      mutationAbortsRef.current.delete(ac);
    }
    if (ac.signal.aborted) return;
    await refreshAfterMutation(targetRoom);
  };

  const handleSendMessage = async (
    targetRoom: string,
    payload: {
      readonly handle: string;
      readonly body: string;
      readonly wake: boolean;
      readonly resetLoopGuard: boolean;
    },
  ) => {
    await runMutation(targetRoom, (signal) =>
      postRoomMessage(
        {
          room: targetRoom,
          handle: payload.handle,
          harness: 'web',
          body: payload.body,
          wake: payload.wake,
          reset_loop_guard: payload.resetLoopGuard,
        },
        signal,
      ),
    );
  };

  const handleResumeRoom = async (targetRoom: string) => {
    await runMutation(targetRoom, (signal) => resumeRoom(targetRoom, signal));
  };

  const handleArchiveRoom = async (targetRoom: string) => {
    await runMutation(targetRoom, (signal) => closeRoom(targetRoom, signal));
  };

  const detailMatchesRoom =
    detailState.kind === 'ready' && detailState.room === route.room ? detailState.detail : null;

  return (
    <div class="shell">
      {disconnected ? (
        <div class="disconnect-bar" role="status">
          <span>与本地守护进程断开连接，正在自动重连…</span>
        </div>
      ) : null}

      <div class="workspace">
        <Sidebar
          roomsState={roomsState}
          view={route.view}
          selectedRoom={route.room}
          unreadRooms={unreadRooms}
          driversOpen={rightDrawer.kind === 'drivers'}
          daemonVersion={daemonVersion}
          theme={theme}
          onSelectFirehose={handleSelectFirehose}
          onSelectRoom={handleSelectRoom}
          onRetryRooms={() => void loadRooms()}
          onToggleDrivers={handleToggleDrivers}
          onToggleTheme={() => setTheme((t) => (t === 'light' ? 'dark' : 'light'))}
        />

        {route.view === 'firehose' ? (
          <FirehoseView
            state={firehoseState}
            onRetry={() => void loadFirehose()}
            onOpenRoom={handleSelectRoom}
          />
        ) : !route.room ? (
          <main class="main">
            <div class="center-state">
              <div class="center-state-title">
                {roomsState.kind === 'loading'
                  ? '正在连接本地房间…'
                  : roomsState.kind === 'failed'
                    ? '无法连接本地房间'
                    : '暂无开放中的协作房间'}
              </div>
              <div>
                {roomsState.kind === 'failed'
                  ? roomsState.error
                  : '当智能体通过 MCP 或 CLI 加入房间后，会立即出现在左侧列表中'}
              </div>
              {roomsState.kind === 'failed' ? (
                <button
                  type="button"
                  class="archive-btn"
                  style="margin-top:8px"
                  onClick={() => void loadRooms()}
                >
                  重试
                </button>
              ) : null}
            </div>
          </main>
        ) : detailState.kind === 'failed' && detailState.room === route.room ? (
          <main class="main">
            <div class="center-state">
              <div class="center-state-title">无法加载房间 #{route.room}</div>
              <div>{detailState.error}</div>
              <button
                type="button"
                class="archive-btn"
                style="margin-top:8px"
                onClick={() => void loadRoomDetail(route.room)}
              >
                重试
              </button>
            </div>
          </main>
        ) : !detailMatchesRoom ? (
          <main class="main">
            <div class="center-state">
              <div class="center-state-title">正在加载 #{route.room}…</div>
            </div>
          </main>
        ) : (
          <>
            <MessageStream
              room={detailMatchesRoom.room}
              members={detailMatchesRoom.members}
              messages={detailMatchesRoom.recent_messages}
              events={detailMatchesRoom.events}
              activeWakes={detailMatchesRoom.active_wakes}
              hasMoreHistory={detailMatchesRoom.has_more_history}
              loadingMore={loadingMore}
              loadMoreError={loadMoreError}
              detailOpen={rightDrawer.kind === 'detail'}
              edgeFilter={edgeFilter}
              onToggleDetail={handleToggleDetail}
              onClearEdgeFilter={() => setEdgeFilter(null)}
              onLoadMore={() => handleLoadMore(detailMatchesRoom.room.name)}
              onResumeRoom={() => handleResumeRoom(detailMatchesRoom.room.name)}
              onSendMessage={(payload) => handleSendMessage(detailMatchesRoom.room.name, payload)}
            />

            {rightDrawer.kind === 'detail' ? (
              <DetailDrawer
                key={detailMatchesRoom.room.name}
                room={detailMatchesRoom.room}
                members={detailMatchesRoom.members}
                stateEntries={detailMatchesRoom.state}
                messages={detailMatchesRoom.recent_messages}
                activeWakes={detailMatchesRoom.active_wakes}
                activeTab={rightDrawer.tab}
                edgeFilter={edgeFilter}
                onChangeTab={(tab) => {
                  setLastDetailTab(tab);
                  setRightDrawer({ kind: 'detail', tab });
                }}
                onSelectEdge={setEdgeFilter}
                onArchiveRoom={() => handleArchiveRoom(detailMatchesRoom.room.name)}
                onClose={closeRightDrawer}
              />
            ) : null}
          </>
        )}

        {rightDrawer.kind === 'drivers' ? (
          <DriversDrawer
            state={driversState}
            onRefresh={() => void loadDrivers()}
            onClose={closeRightDrawer}
          />
        ) : null}
      </div>
    </div>
  );
}
