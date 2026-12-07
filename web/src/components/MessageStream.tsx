import { useEffect, useRef, useState } from 'preact/hooks';
import type { ActiveWake, Member, MemberEvent, Message, Ref, Room } from '../api/types';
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
  isSafeHttpUrl,
  normalizeHandleInput,
  shouldFoldBody,
  summarizeWakeReceipts,
  type TimelineItem,
} from '../logic/format';
import { renderMarkdown } from '../logic/markdown';
import { messageMatchesEdge } from '../logic/topology';
import { BoltIcon, CommitIcon, FileIcon, LinkIcon, PaperclipIcon, WarnIcon } from './Icons';

interface MessageStreamProps {
  room: Room;
  members: Member[];
  messages: Message[];
  events: MemberEvent[];
  activeWakes: ActiveWake[];
  hasMoreHistory: boolean;
  loadingMore: boolean;
  loadMoreError: string;
  detailOpen: boolean;
  edgeFilter: { from: string; to: string } | null;
  onToggleDetail: () => void;
  onClearEdgeFilter: () => void;
  onLoadMore: () => Promise<void>;
  onResumeRoom: () => Promise<void>;
  onSendMessage: (payload: {
    handle: string;
    body: string;
    wake: boolean;
    resetLoopGuard: boolean;
  }) => Promise<void>;
}

const HUMAN_HANDLE_KEY = 'agentagora.humanHandle';

function loadSavedHandle(): string {
  try {
    const saved = localStorage.getItem(HUMAN_HANDLE_KEY);
    if (saved && saved.trim()) return saved.trim();
  } catch {
    // Ignore storage restriction.
  }
  return 'human';
}

function refIcon(kind: string) {
  const k = kind.toLowerCase();
  if (k === 'commit' || k === 'pr') return <CommitIcon />;
  if (k === 'url' || k === 'link') return <LinkIcon />;
  return <FileIcon />;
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
  detailOpen,
  edgeFilter,
  onToggleDetail,
  onClearEdgeFilter,
  onLoadMore,
  onResumeRoom,
  onSendMessage,
}: MessageStreamProps) {
  const paused = isLoopGuardPaused(room);
  const [expandedBodies, setExpandedBodies] = useState<Set<number>>(new Set());
  const [expandedRefs, setExpandedRefs] = useState<Set<number>>(new Set());
  const [copiedKey, setCopiedKey] = useState<string>('');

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
  const prevRoomRef = useRef(room.name);
  const prevLastSeqRef = useRef(messages[messages.length - 1]?.seq ?? 0);

  useEffect(() => {
    if (paused) {
      setComposerOpen(true);
      setResetGuard(true);
    } else {
      setResetGuard(false);
    }
  }, [paused, room.name]);

  useEffect(() => {
    if (prevRoomRef.current !== room.name) {
      prevRoomRef.current = room.name;
      setExpandedBodies(new Set());
      setExpandedRefs(new Set());
      setDraft('');
      setSendErr('');
      setComposerOpen(isLoopGuardPaused(room));
      stickToBottomRef.current = true;
    }
  }, [room]);

  useEffect(() => {
    const el = scrollRef.current;
    const latestSeq = messages[messages.length - 1]?.seq ?? 0;
    if (el && (stickToBottomRef.current || latestSeq > prevLastSeqRef.current)) {
      if (stickToBottomRef.current) {
        el.scrollTop = el.scrollHeight;
      }
    }
    prevLastSeqRef.current = latestSeq;
  }, [messages, events.length, room.name]);

  const handleScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    const distFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    stickToBottomRef.current = distFromBottom < 80;
  };

  const handleLoadMoreClick = async () => {
    const el = scrollRef.current;
    const prevHeight = el?.scrollHeight ?? 0;
    stickToBottomRef.current = false;
    await onLoadMore();
    requestAnimationFrame(() => {
      if (el) {
        const delta = el.scrollHeight - prevHeight;
        if (delta > 0) el.scrollTop += delta;
      }
    });
  };

  const copyText = (key: string, text: string) => {
    if (navigator.clipboard) {
      void navigator.clipboard
        .writeText(text)
        .then(() => {
          setCopiedKey(key);
          setTimeout(() => setCopiedKey((cur) => (cur === key ? '' : cur)), 1500);
        })
        .catch(() => {
          // Ignore clipboard permission errors in restricted contexts.
        });
    }
  };

  const insertMention = (target: string) => {
    const token = `@${target} `;
    setDraft((prev) => (prev.endsWith(' ') || prev === '' ? `${prev}${token}` : `${prev} ${token}`));
  };

  const submitMessage = async () => {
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
        // Ignore storage failure.
      }
      setDraft('');
      stickToBottomRef.current = true;
    } catch (err) {
      setSendErr(err instanceof Error ? err.message : '发送失败');
    } finally {
      setSending(false);
    }
  };

  const handleResume = async () => {
    if (resuming) return;
    setResuming(true);
    setSendErr('');
    try {
      await onResumeRoom();
    } catch (err) {
      setSendErr(err instanceof Error ? err.message : '恢复失败');
    } finally {
      setResuming(false);
    }
  };

  const timelineItems: TimelineItem[] = edgeFilter
    ? messages
        .filter((m) => messageMatchesEdge(m, edgeFilter))
        .map((m) => ({ kind: 'message' as const, key: `msg-${m.seq}`, message: m }))
    : buildRoomTimeline(messages, events, members, hasMoreHistory);

  const avatarMembers = members
    .filter((m) => m.presence !== 'offline')
    .concat(members.filter((m) => m.presence === 'offline'))
    .slice(0, 3);

  const readWatermark = formatReadWatermark(members, room.seq);

  const renderRefStrip = (msgSeq: number, ref: Ref, idx: number) => {
    const key = `${msgSeq}-${idx}`;
    const isUrl = (ref.kind.toLowerCase() === 'url' || ref.kind.toLowerCase() === 'link') && isSafeHttpUrl(ref.target);
    if (isUrl) {
      return (
        <a
          key={key}
          class="ref-strip"
          href={ref.target}
          target="_blank"
          rel="noopener noreferrer"
        >
          {refIcon(ref.kind)}
          <span class="ref-path">{ref.target}</span>
          {ref.note ? <span class="ref-note">{ref.note}</span> : null}
        </a>
      );
    }
    return (
      <button
        type="button"
        key={key}
        class="ref-strip"
        title="点击复制路径"
        onClick={() => copyText(key, ref.target)}
      >
        {refIcon(ref.kind)}
        <span class="ref-path">{ref.target}</span>
        {ref.note ? <span class="ref-note">{ref.note}</span> : null}
        {copiedKey === key ? <span class="ref-copied">已复制</span> : null}
      </button>
    );
  };

  const mentionCandidates = members
    .map((m) => m.handle)
    .filter((h) => h !== normalizeHandleInput(handle))
    .slice(0, 5);

  return (
    <main class="main">
      <header class="header">
        <div class="header-left">
          <h1 class="header-room">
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

      {paused ? (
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

      {edgeFilter ? (
        <div class="filter-banner">
          <span>
            当前仅显示 <strong>@{edgeFilter.from}</strong> → <strong>@{edgeFilter.to}</strong> 的消息
          </span>
          <button type="button" class="filter-clear" onClick={onClearEdgeFilter}>
            清除筛选
          </button>
        </div>
      ) : null}

      <div class="stream-scroll" ref={scrollRef} onScroll={handleScroll}>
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

          {timelineItems.length === 0 ? (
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
              const refs = msg.refs ?? [];
              const refsCollapsed = refs.length >= 3 && !expandedRefs.has(msg.seq);
              const isSummonHandoff =
                msg.sender_handle === 'summon' && msg.sender_harness === 'system';
              const wakeSummary = summarizeWakeReceipts(msg);

              return (
                <article class="msg" key={item.key}>
                  <div class={`msg-avatar ${avatarToneClass(msg.sender_handle)}`}>
                    {avatarLetter(msg.sender_handle)}
                  </div>
                  <div class="msg-content">
                    <div class="msg-head">
                      <div class="msg-head-left">
                        <span class="sender-name">{msg.sender_handle}</span>
                        {harnessLabel ? <span class="sender-harness">{harnessLabel}</span> : null}
                        {msg.mentions && msg.mentions.length > 0 ? (
                          <span class="route-arrow">
                            →{' '}
                            <span class="route-target">
                              {msg.mentions.map((t) => `@${t}`).join(' ')}
                            </span>
                          </span>
                        ) : null}
                      </div>
                      <div class="msg-head-right">
                        {wakeSummary.showFyiTag ? <span class="fyi-tag">仅同步</span> : null}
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

                    {refs.length > 0 ? (
                      <div class="refs-group">
                        {refsCollapsed ? (
                          <button
                            type="button"
                            class="ref-strip"
                            onClick={() =>
                              setExpandedRefs((prev) => new Set(prev).add(msg.seq))
                            }
                          >
                            <PaperclipIcon />
                            <span>
                              附带 <strong>{refs.length} 处代码引用</strong>
                            </span>
                            <span class="ref-note">{refs[0].target} 等</span>
                            <span>▸</span>
                          </button>
                        ) : (
                          <>
                            {refs.map((ref, idx) => renderRefStrip(msg.seq, ref, idx))}
                            {refs.length >= 3 ? (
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

                    {wakeSummary.segments.length > 0 ? (
                      <div class="wake-strip">
                        {wakeSummary.segments.map((seg, idx) => (
                          <span
                            key={`${seg.kind}-${idx}`}
                            class={`wake-seg wake-${seg.tone}`}
                            title={seg.title}
                          >
                            {idx > 0 ? <span class="wake-sep">·</span> : null}
                            {seg.tone === 'woken' && idx === 0 ? <BoltIcon /> : null}
                            <span>{seg.text}</span>
                          </span>
                        ))}
                      </div>
                    ) : null}
                  </div>
                </article>
              );
            })
          )}

          {activeWakes.length > 0 || readWatermark ? (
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

      <div class="composer-wrap">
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
                  onInput={(e) => setHandle((e.target as HTMLInputElement).value)}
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
              onInput={(e) => setDraft((e.target as HTMLTextAreaElement).value)}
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
                    onChange={(e) => setWakePeers((e.target as HTMLInputElement).checked)}
                  />
                  <span>唤醒被提及成员</span>
                </label>
                {paused ? (
                  <label class="check-label warn">
                    <input
                      type="checkbox"
                      checked={resetGuard}
                      onChange={(e) => setResetGuard((e.target as HTMLInputElement).checked)}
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
