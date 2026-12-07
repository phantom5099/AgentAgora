import { useCallback, useEffect, useRef, useState } from 'preact/hooks';
import {
  closeRoom,
  fetchDrivers,
  fetchRecentMessages,
  fetchRoomDetail,
  fetchRooms,
  postRoomMessage,
  resumeRoom,
  subscribeGlobalEvents,
} from '../api/client';
import type {
  DriverStatus,
  Message,
  RoomDetailResponse,
  RoomSummary,
  SyncEvent,
} from '../api/types';
import { mergeMemberEvents, mergeMessagesAsc, mergeRoomDetailSnapshot } from '../logic/format';
import { parseRoute, syncRouteToURL, type AppView } from '../logic/routing';
import { DetailDrawer, type DetailTab } from './DetailDrawer';
import { DriversDrawer } from './DriversDrawer';
import { FirehoseView } from './FirehoseView';
import { MessageStream } from './MessageStream';
import { Sidebar } from './Sidebar';

const THEME_KEY = 'agentagora.theme';
const MAX_FIREHOSE_ITEMS = 200;
const DETAIL_PAGE_SIZE = 50;
const SYNC_DEBOUNCE_MS = 120;

function loadInitialTheme(): 'light' | 'dark' {
  try {
    const saved = localStorage.getItem(THEME_KEY);
    if (saved === 'dark' || saved === 'light') return saved;
  } catch {
    // Ignore storage error.
  }
  return 'light';
}

function mergeFirehoseDesc(existing: Message[], incoming: Message[]): Message[] {
  const byKey = new Map<string, Message>();
  for (const m of existing) byKey.set(`${m.room}#${m.seq}`, m);
  for (const m of incoming) byKey.set(`${m.room}#${m.seq}`, m);
  return Array.from(byKey.values())
    .sort((a, b) => {
      const ta = Date.parse(a.created_at) || 0;
      const tb = Date.parse(b.created_at) || 0;
      if (tb !== ta) return tb - ta;
      return b.seq - a.seq;
    })
    .slice(0, MAX_FIREHOSE_ITEMS);
}

export function App() {
  const initialRoute = parseRoute(window.location.search);

  const [theme, setTheme] = useState<'light' | 'dark'>(loadInitialTheme);
  const [view, setView] = useState<AppView>(initialRoute.view);
  const [selectedRoom, setSelectedRoom] = useState<string>(initialRoute.room);

  const [daemonVersion, setDaemonVersion] = useState('');
  const [rooms, setRooms] = useState<RoomSummary[]>([]);
  const [roomsLoaded, setRoomsLoaded] = useState(false);
  const [unreadRooms, setUnreadRooms] = useState<Set<string>>(new Set());

  const [detail, setDetail] = useState<RoomDetailResponse | null>(null);
  const [detailError, setDetailError] = useState('');
  const [loadingMore, setLoadingMore] = useState(false);
  const [loadMoreError, setLoadMoreError] = useState('');

  const [detailDrawerOpen, setDetailDrawerOpen] = useState(false);
  const [detailTab, setDetailTab] = useState<DetailTab>('members');
  const [edgeFilter, setEdgeFilter] = useState<{ from: string; to: string } | null>(null);

  const [driversOpen, setDriversOpen] = useState(false);
  const [drivers, setDrivers] = useState<DriverStatus[]>([]);
  const [driversLoading, setDriversLoading] = useState(false);
  const [driversError, setDriversError] = useState('');

  const [firehoseMessages, setFirehoseMessages] = useState<Message[]>([]);
  const [firehoseLoaded, setFirehoseLoaded] = useState(false);
  const [disconnected, setDisconnected] = useState(false);

  // Refs for stable SSE callbacks without reconnecting EventSource on room changes.
  const viewRef = useRef(view);
  const selectedRoomRef = useRef(selectedRoom);
  const wasDisconnectedRef = useRef(false);
  const detailAbortRef = useRef<AbortController | null>(null);
  const loadMoreAbortRef = useRef<AbortController | null>(null);
  const roomsAbortRef = useRef<AbortController | null>(null);
  const driversAbortRef = useRef<AbortController | null>(null);
  const firehoseAbortRef = useRef<AbortController | null>(null);
  const syncRoomsTimerRef = useRef<number | null>(null);
  const syncDetailTimerRef = useRef<number | null>(null);

  viewRef.current = view;
  selectedRoomRef.current = selectedRoom;

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
    try {
      localStorage.setItem(THEME_KEY, theme);
    } catch {
      // Ignore storage error.
    }
  }, [theme]);

  useEffect(() => {
    syncRouteToURL({ view, room: selectedRoom });
  }, [view, selectedRoom]);

  const loadRooms = useCallback(async () => {
    roomsAbortRef.current?.abort();
    const ac = new AbortController();
    roomsAbortRef.current = ac;
    try {
      const resp = await fetchRooms({ includeEmpty: true, includeClosed: true }, ac.signal);
      if (ac.signal.aborted) return;
      const list = resp.rooms ?? [];
      setRooms(list);
      if (resp.daemon_version) setDaemonVersion(resp.daemon_version);
      setRoomsLoaded(true);

      if (!selectedRoomRef.current && viewRef.current === 'room' && list.length > 0) {
        const firstOpen = list.find((r) => !r.closed) ?? list[0];
        if (firstOpen) setSelectedRoom(firstOpen.name);
      }
    } catch (err) {
      if ((err as Error).name === 'AbortError') return;
      setRoomsLoaded(true);
    }
  }, []);

  const loadRoomDetail = useCallback(async (roomName: string, opts: { silent?: boolean } = {}) => {
    if (!roomName) {
      setDetail(null);
      return;
    }
    if (opts.silent && (viewRef.current !== 'room' || selectedRoomRef.current !== roomName)) {
      return;
    }
    detailAbortRef.current?.abort();
    const ac = new AbortController();
    detailAbortRef.current = ac;
    if (!opts.silent) {
      setDetailError('');
    }
    try {
      const resp = await fetchRoomDetail(roomName, { limit: DETAIL_PAGE_SIZE }, ac.signal);
      if (ac.signal.aborted || selectedRoomRef.current !== roomName) return;
      if (resp.daemon_version) setDaemonVersion(resp.daemon_version);
      setDetail((prev) => mergeRoomDetailSnapshot(prev, resp, Boolean(opts.silent)));
      setDetailError('');
    } catch (err) {
      if ((err as Error).name === 'AbortError' || selectedRoomRef.current !== roomName) return;
      if (!opts.silent) {
        setDetailError(err instanceof Error ? err.message : '加载房间详情失败');
      }
    }
  }, []);

  const loadDrivers = useCallback(async () => {
    driversAbortRef.current?.abort();
    const ac = new AbortController();
    driversAbortRef.current = ac;
    setDriversLoading(true);
    setDriversError('');
    try {
      const resp = await fetchDrivers(ac.signal);
      if (ac.signal.aborted) return;
      setDrivers(resp.drivers ?? []);
    } catch (err) {
      if ((err as Error).name === 'AbortError') return;
      setDriversError(err instanceof Error ? err.message : '驱动探测失败');
    } finally {
      if (!ac.signal.aborted) setDriversLoading(false);
    }
  }, []);

  const loadFirehose = useCallback(async () => {
    firehoseAbortRef.current?.abort();
    const ac = new AbortController();
    firehoseAbortRef.current = ac;
    try {
      const resp = await fetchRecentMessages(60, ac.signal);
      if (ac.signal.aborted) return;
      if (resp.daemon_version) setDaemonVersion(resp.daemon_version);
      if (resp.messages) {
        setFirehoseMessages((prev) => mergeFirehoseDesc(prev, resp.messages));
      }
      setFirehoseLoaded(true);
    } catch (err) {
      if ((err as Error).name === 'AbortError') return;
      setFirehoseLoaded(true);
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
        if (viewRef.current === 'room' && selectedRoomRef.current === roomName) {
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
          if (viewRef.current === 'firehose') {
            void loadFirehose();
          } else if (selectedRoomRef.current) {
            void loadRoomDetail(selectedRoomRef.current, { silent: true });
          }
        }
      },
      onError: () => {
        wasDisconnectedRef.current = true;
        setDisconnected(true);
      },
      onMessage: (msg) => {
        setFirehoseMessages((prev) => mergeFirehoseDesc(prev, [msg]));

        const curRoom = selectedRoomRef.current;
        const viewingThisRoom = viewRef.current === 'room' && curRoom === msg.room;
        if (viewingThisRoom) {
          setDetail((prev) => {
            if (!prev || prev.room.name !== msg.room) return prev;
            return {
              ...prev,
              room: {
                ...prev.room,
                seq: Math.max(prev.room.seq, msg.seq),
                updated_at: msg.created_at,
              },
              recent_messages: mergeMessagesAsc(prev.recent_messages, [msg]),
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
        const curRoom = selectedRoomRef.current;
        if (viewRef.current === 'room' && curRoom && (!ev.room || ev.room === curRoom)) {
          scheduleDetailRefresh(curRoom);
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
      if (syncRoomsTimerRef.current !== null) window.clearTimeout(syncRoomsTimerRef.current);
      if (syncDetailTimerRef.current !== null) window.clearTimeout(syncDetailTimerRef.current);
    };
  }, [loadRooms, loadRoomDetail, loadFirehose, scheduleRoomsRefresh, scheduleDetailRefresh]);

  // Load room detail whenever selected room changes; cancel stale pagination immediately.
  useEffect(() => {
    setEdgeFilter(null);
    setDetailError('');
    setLoadMoreError('');
    loadMoreAbortRef.current?.abort();
    setLoadingMore(false);

    if (view === 'room' && selectedRoom) {
      setUnreadRooms((prev) => {
        if (!prev.has(selectedRoom)) return prev;
        const next = new Set(prev);
        next.delete(selectedRoom);
        return next;
      });
      void loadRoomDetail(selectedRoom);
    }
  }, [view, selectedRoom, loadRoomDetail]);

  // Fetch cross-room feed directly via GET /api/v1/messages when entering Firehose view
  useEffect(() => {
    if (view !== 'firehose') return;
    void loadFirehose();
  }, [view, loadFirehose]);

  const handleSelectRoom = (roomName: string) => {
    setView('room');
    setSelectedRoom(roomName);
    setUnreadRooms((prev) => {
      if (!prev.has(roomName)) return prev;
      const next = new Set(prev);
      next.delete(roomName);
      return next;
    });
  };

  const handleSelectFirehose = () => {
    setView('firehose');
    setDetailDrawerOpen(false);
  };

  const handleToggleDetail = () => {
    setDriversOpen(false);
    setDetailDrawerOpen((prev) => !prev);
  };

  const handleToggleDrivers = () => {
    setDetailDrawerOpen(false);
    setDriversOpen((prev) => {
      const next = !prev;
      if (next) void loadDrivers();
      return next;
    });
  };

  const handleLoadMore = async (targetRoom: string) => {
    if (!detail || detail.room.name !== targetRoom || loadingMore || !detail.has_more_history) {
      return;
    }
    const oldestSeq = detail.recent_messages[0]?.seq;
    if (!oldestSeq || oldestSeq <= 1) {
      setDetail((prev) =>
        prev && prev.room.name === targetRoom ? { ...prev, has_more_history: false } : prev,
      );
      return;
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
      if (ac.signal.aborted || selectedRoomRef.current !== targetRoom) return;
      setDetail((prev) => {
        if (!prev || prev.room.name !== targetRoom) return prev;
        const merged = mergeMessagesAsc(resp.recent_messages ?? [], prev.recent_messages);
        const mergedEvents = mergeMemberEvents(resp.events ?? [], prev.events ?? []);
        return {
          ...prev,
          recent_messages: merged,
          events: mergedEvents,
          has_more_history: Boolean(resp.has_more_history) && (merged[0]?.seq ?? 0) > 1,
        };
      });
    } catch (err) {
      if ((err as Error).name === 'AbortError' || selectedRoomRef.current !== targetRoom) return;
      setLoadMoreError(err instanceof Error ? err.message : '加载更早消息失败');
    } finally {
      if (!ac.signal.aborted && selectedRoomRef.current === targetRoom) {
        setLoadingMore(false);
      }
    }
  };

  const handleSendMessage = async (
    targetRoom: string,
    payload: {
      handle: string;
      body: string;
      wake: boolean;
      resetLoopGuard: boolean;
    },
  ) => {
    await postRoomMessage({
      room: targetRoom,
      handle: payload.handle,
      harness: 'web',
      body: payload.body,
      wake: payload.wake,
      reset_loop_guard: payload.resetLoopGuard,
    });
    const tasks: Promise<void>[] = [loadRooms()];
    if (selectedRoomRef.current === targetRoom && viewRef.current === 'room') {
      tasks.push(loadRoomDetail(targetRoom, { silent: true }));
    }
    await Promise.all(tasks);
  };

  const handleResumeRoom = async (targetRoom: string) => {
    await resumeRoom(targetRoom);
    const tasks: Promise<void>[] = [loadRooms()];
    if (selectedRoomRef.current === targetRoom && viewRef.current === 'room') {
      tasks.push(loadRoomDetail(targetRoom, { silent: true }));
    }
    await Promise.all(tasks);
  };

  const handleArchiveRoom = async (targetRoom: string) => {
    await closeRoom(targetRoom);
    const tasks: Promise<void>[] = [loadRooms()];
    if (selectedRoomRef.current === targetRoom && viewRef.current === 'room') {
      tasks.push(loadRoomDetail(targetRoom, { silent: true }));
    }
    await Promise.all(tasks);
  };

  const detailMatchesRoom = detail !== null && detail.room.name === selectedRoom;

  return (
    <div class="shell">
      {disconnected ? (
        <div class="disconnect-bar" role="status">
          <span>与本地守护进程断开连接，正在自动重连…</span>
        </div>
      ) : null}

      <div class="workspace">
        <Sidebar
          rooms={rooms}
          roomsLoaded={roomsLoaded}
          view={view}
          selectedRoom={selectedRoom}
          unreadRooms={unreadRooms}
          driversOpen={driversOpen}
          daemonVersion={daemonVersion}
          theme={theme}
          onSelectFirehose={handleSelectFirehose}
          onSelectRoom={handleSelectRoom}
          onToggleDrivers={handleToggleDrivers}
          onToggleTheme={() => setTheme((t) => (t === 'light' ? 'dark' : 'light'))}
        />

        {view === 'firehose' ? (
          <FirehoseView
            messages={firehoseMessages}
            loaded={firehoseLoaded}
            onOpenRoom={handleSelectRoom}
          />
        ) : !selectedRoom ? (
          <main class="main">
            <div class="center-state">
              <div class="center-state-title">
                {roomsLoaded ? '暂无开放中的协作房间' : '正在连接本地房间…'}
              </div>
              <div>当智能体通过 MCP 或 CLI 加入房间后，会立即出现在左侧列表中</div>
            </div>
          </main>
        ) : !detailMatchesRoom && detailError ? (
          <main class="main">
            <div class="center-state">
              <div class="center-state-title">无法加载房间 #{selectedRoom}</div>
              <div>{detailError}</div>
              <button
                type="button"
                class="archive-btn"
                style="margin-top:8px"
                onClick={() => void loadRoomDetail(selectedRoom)}
              >
                重试
              </button>
            </div>
          </main>
        ) : !detailMatchesRoom ? (
          <main class="main">
            <div class="center-state">
              <div class="center-state-title">正在加载 #{selectedRoom}…</div>
            </div>
          </main>
        ) : (
          <>
            <MessageStream
              room={detail.room}
              members={detail.members}
              messages={detail.recent_messages}
              events={detail.events ?? []}
              activeWakes={detail.active_wakes ?? []}
              hasMoreHistory={Boolean(detail.has_more_history)}
              loadingMore={loadingMore}
              loadMoreError={loadMoreError}
              detailOpen={detailDrawerOpen}
              edgeFilter={edgeFilter}
              onToggleDetail={handleToggleDetail}
              onClearEdgeFilter={() => setEdgeFilter(null)}
              onLoadMore={() => handleLoadMore(detail.room.name)}
              onResumeRoom={() => handleResumeRoom(detail.room.name)}
              onSendMessage={(payload) => handleSendMessage(detail.room.name, payload)}
            />

            {detailDrawerOpen ? (
              <DetailDrawer
                key={detail.room.name}
                room={detail.room}
                members={detail.members}
                stateEntries={detail.state}
                messages={detail.recent_messages}
                activeWakes={detail.active_wakes ?? []}
                activeTab={detailTab}
                edgeFilter={edgeFilter}
                onChangeTab={setDetailTab}
                onSelectEdge={setEdgeFilter}
                onArchiveRoom={() => handleArchiveRoom(detail.room.name)}
                onClose={() => setDetailDrawerOpen(false)}
              />
            ) : null}
          </>
        )}

        {driversOpen ? (
          <DriversDrawer
            drivers={drivers}
            loading={driversLoading}
            error={driversError}
            onRefresh={() => void loadDrivers()}
            onClose={() => setDriversOpen(false)}
          />
        ) : null}
      </div>
    </div>
  );
}
