import { useCallback, useEffect, useMemo, useRef, useState } from 'preact/hooks';
import {
  ApiError,
  closeRoom,
  fetchAuthMe,
  fetchDrivers,
  fetchRecentMessages,
  fetchRoomDetail,
  fetchRooms,
  fetchRoomStateEntry,
  isAbortError,
  logoutMobile,
  postRoomMessage,
  resumeRoom,
  subscribeGlobalEvents,
  summonAgent,
  type GlobalEventStream,
} from '../api/client';
import type {
  AuthMeResponse,
  RoomDetailResponse,
  StateEntry,
  SummonRequest,
  SummonResponse,
  SyncEvent,
} from '../api/types';
import {
  mergeFirehoseDesc,
  mergeMessagesAsc,
  mergeOlderRoomPage,
  mergeRoomDetailSnapshot,
} from '../logic/format';
import {
  consumePairCodeFromURL,
  parseRoute,
  syncRouteToURL,
  type RouteState,
} from '../logic/routing';
import { DetailDrawer, type DetailTab } from './DetailDrawer';
import { DriversDrawer, type DriversLoadState } from './DriversDrawer';
import { FirehoseView, type FirehoseLoadState } from './FirehoseView';
import { MenuIcon } from './Icons';
import { MessageStream } from './MessageStream';
import { MobileDrawer } from './MobileDrawer';
import { PairGate } from './PairGate';
import { Sidebar, type RoomsLoadState } from './Sidebar';
import { SummonDrawer } from './SummonDrawer';
import { useMemberHistory } from './useMemberHistory';

const THEME_KEY = 'agentagora.theme';
const MAX_FIREHOSE_ITEMS = 200;
const DETAIL_PAGE_SIZE = 50;
const SYNC_DEBOUNCE_MS = 120;

type AuthState =
  | { readonly kind: 'checking' }
  | { readonly kind: 'ready'; readonly auth: AuthMeResponse }
  | {
      readonly kind: 'pair_required';
      readonly totpEnabled: boolean;
      readonly initialPairCode: string;
    }
  | { readonly kind: 'failed'; readonly error: string };

type RoomDetailLoadState =
  | { readonly kind: 'idle' }
  | { readonly kind: 'loading'; readonly room: string }
  | { readonly kind: 'ready'; readonly room: string; readonly detail: RoomDetailResponse }
  | { readonly kind: 'failed'; readonly room: string; readonly error: string };

type RightDrawerState =
  | { readonly kind: 'closed' }
  | { readonly kind: 'detail'; readonly tab: DetailTab }
  | { readonly kind: 'drivers' }
  | { readonly kind: 'mobile' }
  | { readonly kind: 'summon'; readonly initialRoom: string };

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
  // Capture and immediately strip ?pair= before route syncing inspects window.location.search.
  const initialPairCodeRef = useRef<string | null>(null);
  if (initialPairCodeRef.current === null) {
    initialPairCodeRef.current = consumePairCodeFromURL();
  }

  const [authState, setAuthState] = useState<AuthState>({ kind: 'checking' });
  const [route, setRoute] = useState<RouteState>(() => parseRoute(window.location.search));
  const [mobileNavOpen, setMobileNavOpen] = useState(false);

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

  const routeRef = useRef(route);
  const detailStateRef = useRef(detailState);
  const wasDisconnectedRef = useRef(false);
  const authAbortRef = useRef<AbortController | null>(null);
  const detailAbortRef = useRef<AbortController | null>(null);
  const loadMoreAbortRef = useRef<AbortController | null>(null);
  const roomsAbortRef = useRef<AbortController | null>(null);
  const driversAbortRef = useRef<AbortController | null>(null);
  const firehoseAbortRef = useRef<AbortController | null>(null);
  const logoutAbortRef = useRef<AbortController | null>(null);
  const mutationAbortsRef = useRef<Set<AbortController>>(new Set());
  const syncRoomsTimerRef = useRef<number | null>(null);
  const syncDetailTimerRef = useRef<number | null>(null);
  const sseStreamRef = useRef<GlobalEventStream | null>(null);
  const authCheckInFlightRef = useRef(false);

  routeRef.current = route;
  detailStateRef.current = detailState;

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
    const metaTheme = document.querySelector('meta[name="theme-color"]');
    if (metaTheme) {
      metaTheme.setAttribute('content', theme === 'dark' ? '#16171A' : '#FFFFFF');
    }
    try {
      localStorage.setItem(THEME_KEY, theme);
    } catch {
      // Ignore storage error in restricted browser contexts.
      void 0;
    }
  }, [theme]);

  // Keep mobile root & overlay height/top synchronized with iOS Safari / Android Visual Viewport.
  useEffect(() => {
    const vv = window.visualViewport;
    if (!vv) return;
    const syncViewport = () => {
      document.documentElement.style.setProperty('--app-height', `${Math.round(vv.height)}px`);
      document.documentElement.style.setProperty('--app-offset-top', `${Math.round(vv.offsetTop)}px`);
    };
    syncViewport();
    vv.addEventListener('resize', syncViewport);
    vv.addEventListener('scroll', syncViewport);
    return () => {
      vv.removeEventListener('resize', syncViewport);
      vv.removeEventListener('scroll', syncViewport);
      document.documentElement.style.removeProperty('--app-height');
      document.documentElement.style.removeProperty('--app-offset-top');
    };
  }, []);

  const checkAuth = useCallback(async (opts: { silentOnNetworkError?: boolean } = {}) => {
    if (opts.silentOnNetworkError && authCheckInFlightRef.current) return;
    authAbortRef.current?.abort();
    const ac = new AbortController();
    authAbortRef.current = ac;
    authCheckInFlightRef.current = true;
    if (!opts.silentOnNetworkError) {
      setAuthState({ kind: 'checking' });
    }
    try {
      const resp = await fetchAuthMe(ac.signal);
      if (ac.signal.aborted) return;
      if (resp.authenticated || !resp.mobile_mode) {
        initialPairCodeRef.current = '';
        wasDisconnectedRef.current = false;
        setDisconnected(false);
        setAuthState({ kind: 'ready', auth: resp });
      } else {
        const pendingCode = initialPairCodeRef.current ?? '';
        initialPairCodeRef.current = '';
        wasDisconnectedRef.current = false;
        setDisconnected(false);
        setRightDrawer({ kind: 'closed' });
        setMobileNavOpen(false);
        setAuthState({
          kind: 'pair_required',
          totpEnabled: resp.totp_enabled,
          initialPairCode: pendingCode,
        });
      }
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err)) return;
      if (!opts.silentOnNetworkError) {
        setAuthState({
          kind: 'failed',
          error: errorMessage(err, '无法连接 AgentAgora 服务端'),
        });
      }
    } finally {
      if (authAbortRef.current === ac) {
        authCheckInFlightRef.current = false;
      }
    }
  }, []);

  useEffect(() => {
    void checkAuth();
    return () => {
      authAbortRef.current?.abort();
      logoutAbortRef.current?.abort();
    };
  }, [checkAuth]);

  const isAuthReady = authState.kind === 'ready';
  const authInfo = authState.kind === 'ready' ? authState.auth : null;

  useEffect(() => {
    if (isAuthReady) {
      syncRouteToURL(route);
    }
  }, [isAuthReady, route]);

  const handlePossibleAuthError = useCallback(
    (err: unknown): boolean => {
      if (err instanceof ApiError && err.status === 401) {
        void checkAuth();
        return true;
      }
      return false;
    },
    [checkAuth],
  );

  const {
    history: memberHistory,
    open: openMemberHistory,
    close: closeMemberHistory,
    refresh: refreshMemberHistory,
    receive: receiveMemberMessage,
    loadMore: loadMoreMemberMessages,
  } = useMemberHistory(handlePossibleAuthError);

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
      if (handlePossibleAuthError(err)) return;
      const msg = errorMessage(err, '加载房间列表失败');
      setRoomsState((prev) => ({
        kind: 'failed',
        error: msg,
        rooms: prev.kind === 'loading' ? [] : prev.rooms,
      }));
    }
  }, [handlePossibleAuthError]);

  const loadRoomDetail = useCallback(
    async (roomName: string, opts: { silent?: boolean } = {}) => {
      if (!roomName) {
        detailAbortRef.current?.abort();
        setDetailState({ kind: 'idle' });
        return;
      }
      if (opts.silent) {
        if (routeRef.current.view !== 'room' || routeRef.current.room !== roomName) {
          return;
        }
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
        if (handlePossibleAuthError(err)) return;
        if (!opts.silent) {
          setDetailState({
            kind: 'failed',
            room: roomName,
            error: errorMessage(err, '加载房间详情失败'),
          });
        }
      }
    },
    [handlePossibleAuthError],
  );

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
      if (handlePossibleAuthError(err)) return;
      const msg = errorMessage(err, '驱动探测失败');
      setDriversState((prev) => ({
        kind: 'failed',
        error: msg,
        drivers: prev.kind === 'idle' ? [] : prev.drivers,
      }));
    }
  }, [handlePossibleAuthError]);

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
      if (handlePossibleAuthError(err)) return;
      const msg = errorMessage(err, '加载动态失败');
      setFirehoseState((prev) => ({
        kind: 'failed',
        error: msg,
        messages: prev.messages,
      }));
    }
  }, [handlePossibleAuthError]);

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

  // Initial rooms fetch, single global SSE lifecycle, and mobile visibility/online self-healing.
  useEffect(() => {
    if (!isAuthReady) return;
    const isMobileSession = authInfo?.mobile_mode ?? false;

    void loadRooms();

    const refreshCurrentView = () => {
      void loadRooms();
      const curRoute = routeRef.current;
      if (curRoute.view === 'firehose') {
        void loadFirehose();
      } else if (curRoute.room) {
        refreshMemberHistory();
        const curDetail = detailStateRef.current;
        const silent = curDetail.kind === 'ready' && curDetail.room === curRoute.room;
        void loadRoomDetail(curRoute.room, { silent });
      }
    };

    const stream = subscribeGlobalEvents({
      onOpen: () => {
        setDisconnected(false);
        if (wasDisconnectedRef.current) {
          wasDisconnectedRef.current = false;
          refreshCurrentView();
        }
      },
      onError: () => {
        wasDisconnectedRef.current = true;
        setDisconnected(true);
        if (isMobileSession) {
          // Immediately detect session revocation on mobile without getting stuck in reconnect loops.
          void checkAuth({ silentOnNetworkError: true });
        }
      },
      onMessage: (msg) => {
        setFirehoseState((prev) => ({
          ...prev,
          messages: mergeFirehoseDesc(prev.messages, [msg], MAX_FIREHOSE_ITEMS),
        }));

        const curRoute = routeRef.current;
        const viewingThisRoom = curRoute.view === 'room' && curRoute.room === msg.room;
        if (viewingThisRoom) {
          receiveMemberMessage(msg);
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
    sseStreamRef.current = stream;

    const handleResumeSync = () => {
      if (document.visibilityState === 'hidden') return;
      stream.ensureConnected();
      refreshCurrentView();
    };
    document.addEventListener('visibilitychange', handleResumeSync);
    window.addEventListener('online', handleResumeSync);

    return () => {
      document.removeEventListener('visibilitychange', handleResumeSync);
      window.removeEventListener('online', handleResumeSync);
      stream.close();
      sseStreamRef.current = null;
      wasDisconnectedRef.current = false;
      setDisconnected(false);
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
  }, [
    isAuthReady,
    authInfo?.mobile_mode,
    checkAuth,
    loadRooms,
    loadRoomDetail,
    loadFirehose,
    scheduleRoomsRefresh,
    scheduleDetailRefresh,
    receiveMemberMessage,
    refreshMemberHistory,
  ]);

  // Load room detail whenever selected room changes; abort stale detail/pagination immediately on leave.
  useEffect(() => {
    closeMemberHistory();
    if (!isAuthReady) return;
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
  }, [isAuthReady, route.view, route.room, loadRoomDetail, closeMemberHistory]);

  // Fetch cross-room feed directly via GET /api/v1/messages when entering Firehose view; abort on exit.
  useEffect(() => {
    if (!isAuthReady || route.view !== 'firehose') {
      firehoseAbortRef.current?.abort();
      return;
    }
    void loadFirehose();
    return () => {
      firehoseAbortRef.current?.abort();
    };
  }, [isAuthReady, route.view, loadFirehose]);

  // Probe local drivers when opening the Drivers drawer or an authorized Summon drawer.
  const shouldProbeDrivers =
    isAuthReady &&
    (rightDrawer.kind === 'drivers' ||
      (rightDrawer.kind === 'summon' && (authInfo?.allow_summon ?? false)));

  useEffect(() => {
    if (!shouldProbeDrivers) {
      driversAbortRef.current?.abort();
      return;
    }
    void loadDrivers();
    return () => {
      driversAbortRef.current?.abort();
    };
  }, [shouldProbeDrivers, loadDrivers]);

  const knownWorkspaces = useMemo(() => {
    const seen = new Set<string>();
    const rooms = roomsState.kind === 'loading' ? [] : roomsState.rooms;
    for (const r of rooms) {
      for (const ws of r.workspaces) {
        if (ws.trim()) seen.add(ws.trim());
      }
    }
    if (detailState.kind === 'ready') {
      for (const m of detailState.detail.members) {
        if (m.cwd && m.cwd.trim()) seen.add(m.cwd.trim());
      }
    }
    return Array.from(seen);
  }, [roomsState, detailState]);

  const closeRightDrawer = () => {
    setRightDrawer({ kind: 'closed' });
  };

  const handleSelectRoom = (roomName: string) => {
    setMobileNavOpen(false);
    setRoute({ view: 'room', room: roomName });
    setUnreadRooms((prev) => {
      if (!prev.has(roomName)) return prev;
      const next = new Set(prev);
      next.delete(roomName);
      return next;
    });
  };

  const handleSelectFirehose = () => {
    setMobileNavOpen(false);
    setRoute((prev) => ({ view: 'firehose', room: prev.room }));
    setRightDrawer((prev) => (prev.kind === 'detail' ? { kind: 'closed' } : prev));
  };

  const handleToggleDetail = () => {
    setMobileNavOpen(false);
    setRightDrawer((prev) =>
      prev.kind === 'detail' ? { kind: 'closed' } : { kind: 'detail', tab: lastDetailTab },
    );
  };

  const handleToggleDrivers = () => {
    setMobileNavOpen(false);
    setRightDrawer((prev) => (prev.kind === 'drivers' ? { kind: 'closed' } : { kind: 'drivers' }));
  };

  const handleToggleMobileDrawer = () => {
    setMobileNavOpen(false);
    setRightDrawer((prev) => (prev.kind === 'mobile' ? { kind: 'closed' } : { kind: 'mobile' }));
  };

  const handleOpenSummon = (initialRoom: string) => {
    setMobileNavOpen(false);
    setRightDrawer({ kind: 'summon', initialRoom });
  };

  const handleSummonRequest = useCallback(
    async (req: SummonRequest, signal: AbortSignal): Promise<SummonResponse> => {
      try {
        return await summonAgent(req, signal);
      } catch (err) {
        handlePossibleAuthError(err);
        throw err;
      }
    },
    [handlePossibleAuthError],
  );

  const handleFetchStateEntry = useCallback(
    async (roomName: string, key: string, signal: AbortSignal): Promise<StateEntry> => {
      try {
        return await fetchRoomStateEntry(roomName, key, signal);
      } catch (err) {
        handlePossibleAuthError(err);
        throw err;
      }
    },
    [handlePossibleAuthError],
  );

  const handleSummoned = (targetRoom: string) => {
    setRightDrawer({ kind: 'closed' });
    const alreadyViewing = routeRef.current.view === 'room' && routeRef.current.room === targetRoom;
    setRoute({ view: 'room', room: targetRoom });
    void loadRooms();
    if (alreadyViewing) {
      void loadRoomDetail(targetRoom, { silent: true });
    }
  };

  const handleLogout = async () => {
    setMobileNavOpen(false);
    // Close SSE before revoking cookie so our own logout does not race with SSE onError -> checkAuth.
    sseStreamRef.current?.close();
    sseStreamRef.current = null;
    wasDisconnectedRef.current = false;
    setDisconnected(false);

    logoutAbortRef.current?.abort();
    const ac = new AbortController();
    logoutAbortRef.current = ac;
    try {
      await logoutMobile(ac.signal);
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err)) return;
    }
    if (!ac.signal.aborted) {
      void checkAuth();
    }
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
      if (handlePossibleAuthError(err)) return false;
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
    } catch (err) {
      handlePossibleAuthError(err);
      throw err;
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

  if (authState.kind === 'checking') {
    return (
      <div class="shell">
        <div class="center-state">
          <div class="center-state-title">正在连接 AgentAgora…</div>
        </div>
      </div>
    );
  }

  if (authState.kind === 'failed') {
    return (
      <div class="shell">
        <div class="center-state">
          <div class="center-state-title">无法连接 AgentAgora</div>
          <div>{authState.error}</div>
          <button
            type="button"
            class="archive-btn"
            style="margin-top:8px"
            onClick={() => void checkAuth()}
          >
            重试
          </button>
        </div>
      </div>
    );
  }

  if (authState.kind === 'pair_required') {
    return (
      <PairGate
        totpEnabled={authState.totpEnabled}
        initialPairCode={authState.initialPairCode}
        onAuthenticated={(auth) => {
          wasDisconnectedRef.current = false;
          setDisconnected(false);
          setAuthState({ kind: 'ready', auth });
        }}
      />
    );
  }

  const auth = authState.auth;
  const detailMatchesRoom =
    detailState.kind === 'ready' && detailState.room === route.room ? detailState.detail : null;
  const history = memberHistory?.room === route.room ? memberHistory : null;

  const renderFallbackHeader = (title: string) => (
    <header class="header mobile-fallback-header">
      <div class="header-left">
        <button
          type="button"
          class="icon-btn mobile-menu-btn"
          aria-label="打开房间列表"
          onClick={() => setMobileNavOpen(true)}
        >
          <MenuIcon />
        </button>
        <h1 class="header-room">{title}</h1>
      </div>
    </header>
  );

  return (
    <div class="shell">
      {disconnected ? (
        <div class="disconnect-bar" role="status">
          <span>
            {auth.mobile_mode
              ? '与电脑端连接已中断，正在自动重连…'
              : '与本地守护进程断开连接，正在自动重连…'}
          </span>
        </div>
      ) : null}

      <div class="workspace">
        <Sidebar
          roomsState={roomsState}
          view={route.view}
          selectedRoom={route.room}
          unreadRooms={unreadRooms}
          driversOpen={rightDrawer.kind === 'drivers'}
          mobileDrawerOpen={rightDrawer.kind === 'mobile'}
          mobileMode={auth.mobile_mode}
          allowSummon={auth.allow_summon}
          mobileNavOpen={mobileNavOpen}
          daemonVersion={daemonVersion}
          theme={theme}
          onSelectFirehose={handleSelectFirehose}
          onSelectRoom={handleSelectRoom}
          onRetryRooms={() => void loadRooms()}
          onOpenNewSummon={() => handleOpenSummon('')}
          onToggleDrivers={handleToggleDrivers}
          onToggleMobileDrawer={handleToggleMobileDrawer}
          onLogout={() => void handleLogout()}
          onToggleTheme={() => setTheme((t) => (t === 'light' ? 'dark' : 'light'))}
          onCloseMobileNav={() => setMobileNavOpen(false)}
        />

        {route.view === 'firehose' ? (
          <FirehoseView
            state={firehoseState}
            onOpenMobileNav={() => setMobileNavOpen(true)}
            onRetry={() => void loadFirehose()}
            onOpenRoom={handleSelectRoom}
          />
        ) : !route.room ? (
          <main class="main">
            {renderFallbackHeader('AgentAgora')}
            <div class="center-state">
              <div class="center-state-title">
                {roomsState.kind === 'loading'
                  ? '正在连接房间…'
                  : roomsState.kind === 'failed'
                    ? '无法连接房间'
                    : '暂无开放中的协作房间'}
              </div>
              <div>
                {roomsState.kind === 'failed'
                  ? roomsState.error
                  : '当智能体加入房间，或你点击左侧「+」召入电脑端 Agent 后，会立即出现在这里'}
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
              ) : auth.allow_summon ? (
                <button
                  type="button"
                  class="btn-send"
                  style="margin-top:10px"
                  onClick={() => handleOpenSummon('')}
                >
                  新建房间并召入 Agent
                </button>
              ) : null}
            </div>
          </main>
        ) : detailState.kind === 'failed' && detailState.room === route.room ? (
          <main class="main">
            {renderFallbackHeader(`#${route.room}`)}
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
            {renderFallbackHeader(`#${route.room}`)}
            <div class="center-state">
              <div class="center-state-title">正在加载 #{route.room}…</div>
            </div>
          </main>
        ) : (
          <>
            <MessageStream
              room={detailMatchesRoom.room}
              members={detailMatchesRoom.members}
              messages={history ? history.messages : detailMatchesRoom.recent_messages}
              events={detailMatchesRoom.events}
              activeWakes={detailMatchesRoom.active_wakes}
              hasMoreHistory={history ? history.has_more_history : detailMatchesRoom.has_more_history}
              loadingMore={history ? history.loading : loadingMore}
              loadMoreError={history ? (history.beforeSeq ? history.error : '') : loadMoreError}
              historySender={history?.sender ?? ''}
              historyError={history && !history.beforeSeq ? history.error : ''}
              onRetryHistory={refreshMemberHistory}
              onBackToRoom={closeMemberHistory}
              detailOpen={rightDrawer.kind === 'detail'}
              edgeFilter={edgeFilter}
              onOpenMobileNav={() => setMobileNavOpen(true)}
              onToggleDetail={handleToggleDetail}
              onClearEdgeFilter={() => setEdgeFilter(null)}
              onLoadMore={history ? loadMoreMemberMessages : () => handleLoadMore(detailMatchesRoom.room.name)}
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
                allowSummon={auth.allow_summon}
                edgeFilter={edgeFilter}
                onChangeTab={(tab) => {
                  setLastDetailTab(tab);
                  setRightDrawer({ kind: 'detail', tab });
                }}
                onSelectEdge={(edge) => {
                  closeMemberHistory();
                  setEdgeFilter(edge);
                }}
                onViewMemberHistory={(sender) => {
                  setEdgeFilter(null);
                  closeRightDrawer();
                  void openMemberHistory(detailMatchesRoom.room.name, sender);
                }}
                onOpenSummon={() => handleOpenSummon(detailMatchesRoom.room.name)}
                onFetchStateEntry={handleFetchStateEntry}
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

        {rightDrawer.kind === 'mobile' && !auth.mobile_mode ? (
          <MobileDrawer onClose={closeRightDrawer} />
        ) : null}

        {rightDrawer.kind === 'summon' ? (
          <SummonDrawer
            key={rightDrawer.initialRoom || '__new__'}
            initialRoom={rightDrawer.initialRoom}
            allowSummon={auth.allow_summon}
            driversState={driversState}
            knownWorkspaces={knownWorkspaces}
            onRefreshDrivers={() => void loadDrivers()}
            onSummon={handleSummonRequest}
            onSummoned={handleSummoned}
            onClose={closeRightDrawer}
          />
        ) : null}
      </div>
    </div>
  );
}
