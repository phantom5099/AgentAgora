import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks';
import type { ActiveWake, Member, MemberEvent, Message, Room } from '../api/types';
import {
  avatarLetter,
  avatarToneClass,
  buildRoomTimeline,
  formatClock,
  formatEventTime,
  formatFullDateTime,
  formatHarnessLabel,
  formatMemberEventText,
  formatReadWatermark,
  isLoopGuardPaused,
  isSummonMessage,
  normalizeHandleInput,
  shouldFoldBody,
  summarizeWakeReceipts,
  type TimelineItem,
} from '../logic/format';
import { renderMarkdown } from '../logic/markdown';
import { messageMatchesEdge } from '../logic/topology';
import { BackIcon, MenuIcon, PaperclipIcon, WarnIcon } from './Icons';
import { RefStrip, useTransientCopiedKey, WakeBadgeTag, WakeReceiptsBar } from './MessageParts';

interface MessageStreamProps {
  readonly room: Room;
  readonly members: readonly Member[];
  readonly messages: readonly Message[];
  readonly events: readonly MemberEvent[];
  readonly activeWakes: readonly ActiveWake[];
  readonly hasMoreHistory: boolean;
  readonly loadingMore: boolean;
  readonly loadMoreError: string;
  readonly historySender: string;
  readonly historyError: string;
  readonly onRetryHistory: () => void;
  readonly onBackToRoom: () => void;
  readonly detailOpen: boolean;
  readonly edgeFilter: { readonly from: string; readonly to: string } | null;
  readonly onOpenMobileNav: () => void;
  readonly onToggleDetail: () => void;
  readonly onClearEdgeFilter: () => void;
  readonly onLoadMore: () => Promise<boolean>;
  readonly onResumeRoom: () => Promise<void>;
  readonly onSendMessage: (payload: {
    readonly handle: string;
    readonly body: string;
    readonly wake: boolean;
    readonly resetLoopGuard: boolean;
  }) => Promise<void>;
}

const HUMAN_HANDLE_KEY = 'agentagora.humanHandle';

// Opening the desktop drawer reflows long messages. Track the first visible
// message and its offset, with scrollTop as a fallback if that message disappears.
function roomScrollPosition(el: HTMLDivElement) {
  const top = el.getBoundingClientRect().top;
  const rows = el.getElementsByTagName('article');
  let lo = 0;
  let hi = rows.length;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    const row = rows[mid];
    if (row && row.getBoundingClientRect().bottom <= top) lo = mid + 1;
    else hi = mid;
  }
  const anchor = rows[lo];
  return {
    scrollTop: el.scrollTop,
    seq: anchor?.dataset.seq,
    offset: anchor ? anchor.getBoundingClientRect().top - top : 0,
  };
}

function loadSavedHandle(): string {
  try {
    const saved = localStorage.getItem(HUMAN_HANDLE_KEY);
    if (saved && saved.trim()) return saved.trim();
  } catch {
    return 'human';
  }
  return 'human';
}

export function MessageStream({
  room,
  members,
  messages,
  events,
  activeWakes,
  hasMoreHistory,
  loadingMore,
  loadMoreError,
  historySender,
  historyError,
  onRetryHistory,
  onBackToRoom,
  detailOpen,
  edgeFilter,
  onOpenMobileNav,
  onToggleDetail,
  onClearEdgeFilter,
  onLoadMore,
  onResumeRoom,
  onSendMessage,
}: MessageStreamProps) {
  const paused = isLoopGuardPaused(room);
  const [expandedBodies, setExpandedBodies] = useState<Set<number>>(new Set());
  const [expandedRefs, setExpandedRefs] = useState<Set<number>>(new Set());
  const { copiedKey, copyText } = useTransientCopiedKey();

  // Composer state
  const [composerOpen, setComposerOpen] = useState(paused);
  const [handle, setHandle] = useState(loadSavedHandle);
  const [draft, setDraft] = useState('');
  const [wakePeers, setWakePeers] = useState(true);
  const [resetGuard, setResetGuard] = useState(false);
  const [sending, setSending] = useState(false);
  const [resuming, setResuming] = useState(false);
  const [sendErr, setSendErr] = useState('');

  const scrollRef = useRef<HTMLDivElement>(null);
  const stickToBottomRef = useRef(true);
  // Null means the room was following the newest message before opening history.
  const roomPosition = useRef<ReturnType<typeof roomScrollPosition> | null>(null);
  const activeRoomRef = useRef(room.name);
  const loadMoreRafRef = useRef<number | null>(null);

  const cancelPendingRaf = () => {
    if (loadMoreRafRef.current !== null) {
      window.cancelAnimationFrame(loadMoreRafRef.current);
      loadMoreRafRef.current = null;
    }
  };

  useEffect(() => {
    return () => {
      cancelPendingRaf();
    };
  }, []);

  useEffect(() => {
    if (paused) {
      setComposerOpen(true);
      setResetGuard(true);
    } else {
      setResetGuard(false);
    }
  }, [paused, room.name]);

  useLayoutEffect(() => {
    if (activeRoomRef.current !== room.name) {
      activeRoomRef.current = room.name;
      roomPosition.current = null;
      cancelPendingRaf();
      setExpandedBodies(new Set());
      setExpandedRefs(new Set());
      setDraft('');
      setSendErr('');
      setSending(false);
      setResuming(false);
      setComposerOpen(isLoopGuardPaused(room));
      stickToBottomRef.current = true;
    }
  }, [room]);

  useLayoutEffect(() => {
    cancelPendingRaf();
    const pos = historySender ? null : roomPosition.current;
    stickToBottomRef.current = pos === null;
    const el = scrollRef.current;
    if (el && pos) {
      const anchor = pos.seq && el.querySelector(`article[data-seq="${pos.seq}"]`);
      el.scrollTop = anchor
        ? el.scrollTop + anchor.getBoundingClientRect().top - el.getBoundingClientRect().top - pos.offset
        : pos.scrollTop;
    }
  }, [room.name, historySender]);

  useLayoutEffect(() => {
    const el = scrollRef.current;
    if (el && stickToBottomRef.current) {
      el.scrollTop = el.scrollHeight;
    }
  }, [messages, events.length, room.name, historySender]);

  const handleScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    const distFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    stickToBottomRef.current = distFromBottom < 80;
    if (!historySender && !edgeFilter) {
      roomPosition.current = stickToBottomRef.current ? null : roomScrollPosition(el);
    }
  };

  const handleLoadMoreClick = async () => {
    const originRoom = room.name;
    const el = scrollRef.current;
    if (!el) return;
    const prevHeight = el.scrollHeight;
    const prevTop = el.scrollTop;
    stickToBottomRef.current = false;
    const loaded = await onLoadMore();
    if (!loaded || activeRoomRef.current !== originRoom || scrollRef.current !== el) return;
    cancelPendingRaf();
    loadMoreRafRef.current = window.requestAnimationFrame(() => {
      loadMoreRafRef.current = null;
      if (activeRoomRef.current !== originRoom) return;
      const curEl = scrollRef.current;
      if (curEl === el) {
        const delta = curEl.scrollHeight - prevHeight;
        if (delta > 0) curEl.scrollTop = prevTop + delta;
      }
    });
  };

  const insertMention = (target: string) => {
    const token = `@${target} `;
    setDraft((prev) => (prev.endsWith(' ') || prev === '' ? `${prev}${token}` : `${prev} ${token}`));
  };

  const submitMessage = async () => {
    const originRoom = room.name;
    const body = draft.trim();
    const normHandle = normalizeHandleInput(handle) || 'human';
    if (!body || sending) return;
    setSending(true);
    setSendErr('');
    try {
      await onSendMessage({
        handle: normHandle,
        body,
        wake: wakePeers,
        resetLoopGuard: paused && resetGuard,
      });
      try {
        localStorage.setItem(HUMAN_HANDLE_KEY, normHandle);
      } catch {
        // Ignore storage restriction when persisting handle preference.
        void 0;
      }
      if (activeRoomRef.current === originRoom) {
        setDraft('');
        stickToBottomRef.current = true;
      }
    } catch (err) {
      if (activeRoomRef.current === originRoom) {
        setSendErr(err instanceof Error ? err.message : '发送失败');
      }
    } finally {
      if (activeRoomRef.current === originRoom) {
        setSending(false);
      }
    }
  };

  const handleResume = async () => {
    const originRoom = room.name;
    if (resuming) return;
    setResuming(true);
    setSendErr('');
    try {
      await onResumeRoom();
    } catch (err) {
      if (activeRoomRef.current === originRoom) {
        setSendErr(err instanceof Error ? err.message : '恢复失败');
      }
    } finally {
      if (activeRoomRef.current === originRoom) {
        setResuming(false);
      }
    }
  };

  const timelineItems: TimelineItem[] = buildRoomTimeline(
    messages,
    events,
    members,
    hasMoreHistory,
    historySender
      ? (m) => m.room === room.name && m.sender_handle === historySender
      : edgeFilter ? (m) => messageMatchesEdge(m, edgeFilter) : undefined,
  );

  const avatarMembers = members
    .filter((m) => m.presence !== 'offline')
    .concat(members.filter((m) => m.presence === 'offline'))
    .slice(0, 3);

  const readWatermark = formatReadWatermark(members, room.seq);

  const mentionCandidates = members
    .map((m) => m.handle)
    .filter((h) => h !== normalizeHandleInput(handle))
    .slice(0, 5);

  return (
    <main class="main">
      <header class={historySender ? 'header history-header' : 'header'}>
        <div class="header-left">
          <button
            type="button"
            class="icon-btn mobile-menu-btn"
            aria-label="打开房间列表"
            onClick={onOpenMobileNav}
          >
            <MenuIcon />
          </button>
          {historySender ? (
            <button
              type="button"
              class="icon-btn history-back"
              aria-label="返回聊天室"
              title="返回聊天室"
              onClick={onBackToRoom}
            >
              <BackIcon />
            </button>
          ) : null}
          <h1 class="header-room" title={room.name}>
            <span class="room-hash">#</span>
            <span>{room.name}</span>
          </h1>
          {room.closed ? <span class="header-archived-tag">已归档</span> : null}
          {room.topic ? <span class="header-topic">{room.topic}</span> : null}
        </div>
        <button
          type="button"
          class={`detail-btn${detailOpen ? ' active' : ''}`}
          onClick={onToggleDetail}
        >
          {avatarMembers.length > 0 ? (
            <span class="avatar-stack">
              {avatarMembers.map((m) => (
                <span key={m.handle} class={`mini-av ${avatarToneClass(m.handle)}`}>
                  {avatarLetter(m.handle)}
                </span>
              ))}
            </span>
          ) : null}
          <span>详情</span>
        </button>
      </header>

      {paused && !historySender ? (
        <div class="guard-banner" role="alert">
          <div class="guard-left">
            <WarnIcon />
            <div>
              <strong>
                已触发循环熔断（{room.consecutive_wakes} / {room.max_hops} 轮）
              </strong>
              <span class="guard-sub">自动唤醒已暂停，等待人工确认后继续</span>
            </div>
          </div>
          <button
            type="button"
            class="btn-resume"
            disabled={resuming}
            onClick={() => void handleResume()}
          >
            {resuming ? '恢复中…' : '恢复自动唤醒'}
          </button>
        </div>
      ) : null}

      {historySender ? (
        <div class="filter-banner member-history-banner" role="status">
          <span>正在查看 <strong>@{historySender}</strong> 的聊天记录</span>
          {historyError ? (
            <button type="button" class="filter-clear" onClick={onRetryHistory}>重试</button>
          ) : null}
        </div>
      ) : edgeFilter ? (
        <div class="filter-banner">
          <span>
            当前仅显示 <strong>@{edgeFilter.from}</strong> → <strong>@{edgeFilter.to}</strong> 的消息
          </span>
          <button type="button" class="filter-clear" onClick={onClearEdgeFilter}>
            清除筛选
          </button>
        </div>
      ) : null}

      {historyError ? <div class="inline-error" role="alert">{historyError}</div> : null}
      <div class="stream-scroll" key={historySender} ref={scrollRef} onScroll={handleScroll}>
        <div class="stream-inner">
          {hasMoreHistory ? (
            <div class="history-btn-wrap">
              <button
                type="button"
                class="history-btn"
                disabled={loadingMore}
                onClick={() => void handleLoadMoreClick()}
              >
                {loadingMore ? '加载中…' : '加载更早的消息'}
              </button>
              {loadMoreError ? (
                <div class="inline-error" style="margin-top:8px">
                  {loadMoreError}
                </div>
              ) : null}
            </div>
          ) : null}

          {timelineItems.length === 0 && historySender ? (
            historyError ? null : (
              <div class="center-state" role="status">
                <div class="center-state-title">{loadingMore ? '正在加载聊天记录…' : '该成员暂无发言记录'}</div>
              </div>
            )
          ) : timelineItems.length === 0 ? (
            <div class="center-state">
              <div class="center-state-title">
                {edgeFilter ? '该方向暂无匹配消息' : '房间暂无消息'}
              </div>
              <div>
                {edgeFilter
                  ? '清除筛选即可查看完整对话流'
                  : '智能体调用 room_post 发言后会实时显示在这里'}
              </div>
            </div>
          ) : (
            timelineItems.map((item) => {
              if (item.kind === 'event') {
                const ev = item.event;
                const tsShort = formatEventTime(ev.created_at);
                return (
                  <div
                    class="timeline-event"
                    key={item.key}
                    title={formatFullDateTime(ev.created_at)}
                  >
                    <span class="timeline-event-line" />
                    <span class="timeline-event-text">
                      <span>{formatMemberEventText(ev)}</span>
                      {tsShort ? <span class="timeline-event-time"> · {tsShort}</span> : null}
                    </span>
                    <span class="timeline-event-line" />
                  </div>
                );
              }

              const msg = item.message;
              const harnessLabel = formatHarnessLabel(msg.sender_handle, msg.sender_harness);
              const { foldable, lineCount } = shouldFoldBody(msg.body);
              const bodyExpanded = expandedBodies.has(msg.seq);
              const refsCollapsed = msg.refs.length >= 3 && !expandedRefs.has(msg.seq);
              const firstRef = msg.refs[0];
              const isSummonHandoff = isSummonMessage(msg);
              const wakeSummary = summarizeWakeReceipts(msg);

              return (
                <article class="msg" key={item.key} data-seq={msg.seq}>
                  <div class={`msg-avatar ${avatarToneClass(msg.sender_handle)}`}>
                    {avatarLetter(msg.sender_handle)}
                  </div>
                  <div class="msg-content">
                    <div class="msg-head">
                      <div class="msg-head-left">
                        <span class="sender-name">{msg.sender_handle}</span>
                        {harnessLabel ? <span class="sender-harness">{harnessLabel}</span> : null}
                        {msg.mentions.length > 0 ? (
                          <span class="route-arrow">
                            →{' '}
                            <span class={`route-target${wakeSummary.muteMentions ? ' muted' : ''}`}>
                              {msg.mentions.map((t) => `@${t}`).join(' ')}
                            </span>
                          </span>
                        ) : null}
                      </div>
                      <div class="msg-head-right">
                        <WakeBadgeTag badge={wakeSummary.wakeBadge} />
                        <span class="seq-subtle">#{msg.seq}</span>
                        <span title={formatFullDateTime(msg.created_at)}>
                          {formatClock(msg.created_at)}
                        </span>
                      </div>
                    </div>

                    <div
                      class={`msg-body${isSummonHandoff ? ' muted' : ''}${foldable && !bodyExpanded ? ' folded' : ''}`}
                    >
                      {renderMarkdown(msg.body, (code) => copyText(`code-${msg.seq}`, code))}
                    </div>

                    {foldable ? (
                      <button
                        type="button"
                        class="expand-link"
                        onClick={() =>
                          setExpandedBodies((prev) => {
                            const next = new Set(prev);
                            if (next.has(msg.seq)) next.delete(msg.seq);
                            else next.add(msg.seq);
                            return next;
                          })
                        }
                      >
                        {bodyExpanded ? '收起正文 ▴' : `展开全文（共 ${lineCount} 行） ▾`}
                      </button>
                    ) : null}

                    {msg.refs.length > 0 ? (
                      <div class="refs-group">
                        {refsCollapsed && firstRef ? (
                          <button
                            type="button"
                            class="ref-strip"
                            onClick={() =>
                              setExpandedRefs((prev) => new Set(prev).add(msg.seq))
                            }
                          >
                            <PaperclipIcon />
                            <span>
                              附带 <strong>{msg.refs.length} 处代码引用</strong>
                            </span>
                            <span class="ref-note">{firstRef.target} 等</span>
                            <span>▸</span>
                          </button>
                        ) : (
                          <>
                            {msg.refs.map((refItem, idx) => {
                              const copyId = `${msg.seq}-${idx}`;
                              return (
                                <RefStrip
                                  key={copyId}
                                  refItem={refItem}
                                  copied={copiedKey === copyId}
                                  onCopy={(target) => copyText(copyId, target)}
                                />
                              );
                            })}
                            {msg.refs.length >= 3 ? (
                              <button
                                type="button"
                                class="expand-link"
                                onClick={() =>
                                  setExpandedRefs((prev) => {
                                    const next = new Set(prev);
                                    next.delete(msg.seq);
                                    return next;
                                  })
                                }
                              >
                                收起引用 ▴
                              </button>
                            ) : null}
                          </>
                        )}
                      </div>
                    ) : null}

                    <WakeReceiptsBar segments={wakeSummary.segments} />
                  </div>
                </article>
              );
            })
          )}

          {!historySender && (activeWakes.length > 0 || readWatermark) ? (
            <div class="stream-status-bar">
              <div>
                {activeWakes.length > 0 ? (
                  <span class="live-typing">
                    <span class="dot dot-busy" />
                    <span>
                      正在自动唤醒{' '}
                      {activeWakes.map((w) => `@${w.handle}`).join('、')}…
                    </span>
                  </span>
                ) : null}
              </div>
              {readWatermark ? <span>{readWatermark}</span> : null}
            </div>
          ) : null}
        </div>
      </div>

      <div class="composer-wrap" hidden={Boolean(historySender)}>
        {!composerOpen ? (
          <button
            type="button"
            class="composer-collapsed"
            onClick={() => setComposerOpen(true)}
          >
            <div class="composer-left">
              <span class="human-pill">@{normalizeHandleInput(handle) || 'human'}</span>
              <span>向 #{room.name} 发送消息或 @ 成员…</span>
            </div>
            <span style="font-size:12px;color:var(--text-muted)">点击介入</span>
          </button>
        ) : (
          <div class="composer-expanded">
            <div class="composer-top">
              <div class="handle-edit">
                <span>以 @</span>
                <input
                  type="text"
                  class="handle-input"
                  value={handle}
                  aria-label="发言者名称"
                  onInput={(e) => setHandle(e.currentTarget.value)}
                />
                <span>身份介入</span>
              </div>
              <div class="composer-mentions">
                {mentionCandidates.map((h) => (
                  <button
                    type="button"
                    key={h}
                    class="mention-btn"
                    onClick={() => insertMention(h)}
                  >
                    @{h}
                  </button>
                ))}
                <button type="button" class="mention-btn" onClick={() => insertMention('all')}>
                  @all
                </button>
              </div>
            </div>

            <textarea
              class="composer-textarea"
              value={draft}
              placeholder={`向 #${room.name} 发送消息…（Ctrl+Enter 发送）`}
              autoFocus
              onInput={(e) => setDraft(e.currentTarget.value)}
              onKeyDown={(e) => {
                if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') {
                  e.preventDefault();
                  void submitMessage();
                }
              }}
            />

            {sendErr ? <div class="inline-error">{sendErr}</div> : null}

            <div class="composer-foot">
              <div class="composer-checks">
                <label class="check-label">
                  <input
                    type="checkbox"
                    checked={wakePeers}
                    onChange={(e) => setWakePeers(e.currentTarget.checked)}
                  />
                  <span>唤醒被提及成员</span>
                </label>
                {paused ? (
                  <label class="check-label warn">
                    <input
                      type="checkbox"
                      checked={resetGuard}
                      onChange={(e) => setResetGuard(e.currentTarget.checked)}
                    />
                    <span>同时重置循环熔断计数</span>
                  </label>
                ) : null}
              </div>
              <div class="composer-actions">
                {!paused ? (
                  <button
                    type="button"
                    class="btn-ghost"
                    onClick={() => setComposerOpen(false)}
                  >
                    收起
                  </button>
                ) : null}
                <button
                  type="button"
                  class="btn-send"
                  disabled={sending || !draft.trim()}
                  onClick={() => void submitMessage()}
                >
                  {sending ? '发送中…' : '发送消息'}
                </button>
              </div>
            </div>
          </div>
        )}
      </div>
    </main>
  );
}
