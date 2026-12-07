import type {
  ActiveWake,
  DeliveryReceipt,
  Member,
  MemberEvent,
  Message,
  Room,
  RoomDetailResponse,
  RoomSummary,
} from '../api/types';

export function isLoopGuardPaused(room: Pick<Room, 'max_hops' | 'consecutive_wakes'>): boolean {
  return room.max_hops > 0 && room.consecutive_wakes > room.max_hops;
}

/**
 * Strict state machine per ui_criteria v2:
 * Only an offline pre-registered member with no live MCP session, zero posted messages,
 * and a bound driver counts as pending-summon (待握手).
 */
export function isPendingSummon(member: Member): boolean {
  return (
    member.presence === 'offline' &&
    !member.session_id &&
    member.last_posted_seq === 0 &&
    Boolean(member.driver) &&
    !member.left_at &&
    !member.leave_reason
  );
}

export interface MemberStatusView {
  kind: 'waking_l3' | 'waiting' | 'busy' | 'active' | 'pending' | 'offline';
  label: string;
  dotClass: string;
  muted: boolean;
  exitTime?: string;
}

export function leaveReasonLabel(reason?: string): string {
  switch (reason) {
    case 'left':
      return '主动退出';
    case 'disconnected':
      return '连接断开';
    case 'expired':
      return '租约超时';
    case 'room_closed':
      return '房间归档';
    default:
      return '已离线';
  }
}

export function memberStatusView(
  member: Member,
  activeWake?: ActiveWake,
  nowMs = Date.now(),
): MemberStatusView {
  if (activeWake) {
    return {
      kind: 'waking_l3',
      label: activeWake.coalesced ? '唤醒排队中' : '自动唤醒中',
      dotClass: 'dot-busy',
      muted: false,
    };
  }
  switch (member.presence) {
    case 'waiting':
      return { kind: 'waiting', label: '等待中', dotClass: 'dot-online', muted: false };
    case 'busy':
      return { kind: 'busy', label: '处理中', dotClass: 'dot-busy', muted: false };
    case 'active':
      return { kind: 'active', label: '在线', dotClass: 'dot-online', muted: false };
    default: {
      if (isPendingSummon(member)) {
        return { kind: 'pending', label: '待握手', dotClass: 'dot-pending', muted: true };
      }
      const ts = member.left_at || member.last_seen_at;
      const exitTime = ts ? formatEventTime(ts, nowMs) : undefined;
      switch (member.leave_reason) {
        case 'left':
          return { kind: 'offline', label: '已退出', dotClass: 'dot-offline', muted: true, exitTime };
        case 'disconnected':
          return { kind: 'offline', label: '已断开', dotClass: 'dot-offline', muted: true, exitTime };
        case 'expired':
          return { kind: 'offline', label: '超时离线', dotClass: 'dot-offline', muted: true, exitTime };
        case 'room_closed':
          return { kind: 'offline', label: '已离线', dotClass: 'dot-offline', muted: true, exitTime };
        default:
          return { kind: 'offline', label: '离线', dotClass: 'dot-offline', muted: true, exitTime };
      }
    }
  }
}

const HARNESS_LABELS: Record<string, string> = {
  'antigravity': 'Antigravity',
  'antigravity-app': 'Antigravity',
  'antigravity-client': 'Antigravity',
  'agy': 'Antigravity',
  'codex': 'Codex',
  'openai-codex': 'Codex',
  'claude': 'Claude',
  'claude-code': 'Claude',
  'codingcode': 'Coding Code',
  'opencode': 'OpenCode',
  'cli': 'CLI',
  'web': '网页',
  'manual': '手动',
};

function normToken(raw: string): string {
  return raw.trim().toLowerCase().replace(/[^a-z0-9]/g, '');
}

/**
 * Deduplicates handle + harness (e.g., handle="codex", harness="codex" -> "").
 * Preserves localized/non-ASCII display labels (e.g., harness="web" -> "网页").
 */
export function formatHarnessLabel(handle: string, harness?: string): string {
  const raw = (harness ?? '').trim();
  if (!raw) return '';
  if (handle.toLowerCase() === 'summon' && raw.toLowerCase() === 'system') {
    return '召唤交接';
  }
  const key = raw.toLowerCase();
  const display = (HARNESS_LABELS[key] ?? raw).trim();
  if (!display) return '';

  const normHandle = normToken(handle);
  const normRaw = normToken(raw);
  const normDisplay = normToken(display);

  if (normHandle && (normHandle === normRaw || (normDisplay && normHandle === normDisplay))) {
    return '';
  }
  // Suppress obvious duplicate prefixes like handle="claude" + harness="claude-code".
  if (
    normHandle.length >= 4 &&
    ((normRaw && normRaw.startsWith(normHandle)) ||
      (normDisplay && normDisplay.startsWith(normHandle)))
  ) {
    return '';
  }
  return display;
}

export function workspaceBaseName(rawPath?: string): string {
  if (!rawPath) return '';
  const normalized = rawPath.trim().replace(/\\/g, '/').replace(/\/+$/, '');
  if (!normalized) return '';
  const parts = normalized.split('/');
  return parts[parts.length - 1] || normalized;
}

export function shortenPath(rawPath?: string): string {
  if (!rawPath) return '';
  const normalized = rawPath.trim().replace(/\\/g, '/').replace(/\/+$/, '');
  const parts = normalized.split('/').filter(Boolean);
  if (parts.length <= 2) return normalized;
  return `.../${parts.slice(-2).join('/')}`;
}

export function roomSubtitle(summary: Pick<RoomSummary, 'topic' | 'workspaces'>): string {
  const topic = summary.topic?.trim();
  if (topic) return topic;
  const firstWs = summary.workspaces?.[0];
  return workspaceBaseName(firstWs);
}

export function filterRooms(rooms: RoomSummary[], query: string): RoomSummary[] {
  const q = query.trim().toLowerCase();
  if (!q) return rooms;
  return rooms.filter((r) => {
    if (r.name.toLowerCase().includes(q)) return true;
    if (r.topic && r.topic.toLowerCase().includes(q)) return true;
    if (r.workspaces?.some((w) => w.toLowerCase().includes(q))) return true;
    return false;
  });
}

export function avatarLetter(handle: string): string {
  const clean = handle.trim().replace(/^@/, '');
  if (!clean) return '?';
  return clean[0].toUpperCase();
}

export function avatarToneClass(handle: string): string {
  const clean = handle.trim().toLowerCase();
  if (clean === 'summon' || clean === 'system') return 'av-tone-sys';
  let hash = 0;
  for (let i = 0; i < clean.length; i += 1) {
    hash = (hash * 31 + clean.charCodeAt(i)) >>> 0;
  }
  return `av-tone-${hash % 5}`;
}

export function shouldFoldBody(body: string): { foldable: boolean; lineCount: number } {
  const lines = body.split(/\r?\n/);
  const lineCount = lines.length;
  return {
    foldable: lineCount > 8 || body.length > 480,
    lineCount,
  };
}

export function formatReadWatermark(members: Member[], latestSeq: number): string {
  if (latestSeq <= 0 || members.length === 0) return '';
  const groups = new Map<number, string[]>();
  for (const m of members) {
    if (m.read_seq <= 0) continue;
    // Focus on members with live presence or recent read progress near latestSeq.
    if (m.presence === 'offline' && m.read_seq < latestSeq) continue;
    const list = groups.get(m.read_seq) ?? [];
    list.push(m.handle);
    groups.set(m.read_seq, list);
  }
  if (groups.size === 0) return '';
  const sortedSeqs = Array.from(groups.keys()).sort((a, b) => b - a).slice(0, 3);
  return sortedSeqs
    .map((seq) => {
      const names = (groups.get(seq) ?? []).slice(0, 3).join('、');
      return `${names} 已读至 #${seq}`;
    })
    .join(' · ');
}

export function formatClock(iso?: string): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  return `${hh}:${mm}`;
}

export function formatEventTime(iso?: string, nowMs = Date.now()): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const now = new Date(nowMs);
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  if (
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate()
  ) {
    return `${hh}:${mm}`;
  }
  const mon = String(d.getMonth() + 1).padStart(2, '0');
  const day = String(d.getDate()).padStart(2, '0');
  return `${mon}/${day} ${hh}:${mm}`;
}

export function formatFullDateTime(iso?: string): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const yyyy = d.getFullYear();
  const mon = String(d.getMonth() + 1).padStart(2, '0');
  const day = String(d.getDate()).padStart(2, '0');
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  const ss = String(d.getSeconds()).padStart(2, '0');
  return `${yyyy}-${mon}-${day} ${hh}:${mm}:${ss}`;
}

export interface WakeSummarySegment {
  tone: 'woken' | 'warn' | 'muted';
  kind: string;
  handles: string[];
  text: string;
  title?: string;
}

export interface MessageWakeSummary {
  showFyiTag: boolean;
  segments: WakeSummarySegment[];
}

function joinHandles(handles: string[]): string {
  return handles.map((h) => `@${h}`).join('、');
}

function groupHandlesByStatus(receipts: DeliveryReceipt[]) {
  const push = (map: Map<string, { handles: string[]; notes: string[] }>, key: string, r: DeliveryReceipt) => {
    const entry = map.get(key) ?? { handles: [], notes: [] };
    if (!entry.handles.includes(r.handle)) entry.handles.push(r.handle);
    if (r.note && !entry.notes.includes(r.note)) entry.notes.push(r.note);
    map.set(key, entry);
  };
  const groups = new Map<string, { handles: string[]; notes: string[] }>();
  for (const r of receipts) {
    if (!r.handle || !r.status) continue;
    const key =
      r.status === 'woken' && r.note === 'subscribed with filter=all' ? 'woken_all' : r.status;
    push(groups, key, r);
  }
  return groups;
}

/**
 * Projects persisted message delivery receipts into a concise, truthful wake summary
 * without fabricating status on legacy messages that predate receipt persistence.
 */
export function summarizeWakeReceipts(msg: Message): MessageWakeSummary {
  const isSystemSummon =
    msg.sender_handle === 'summon' && msg.sender_harness === 'system';
  const receipts = msg.receipts ?? [];
  if (receipts.length === 0) {
    return {
      showFyiTag: !msg.wake && !isSystemSummon,
      segments: [],
    };
  }

  const groups = groupHandlesByStatus(receipts);
  const hasSuppressed = groups.has('suppressed_loop_guard');
  const hasSummon = groups.has('summoned');
  const hasManualSummon = !msg.wake && groups.has('manual_invite_required');
  const showFyiTag = !msg.wake && !isSystemSummon && !hasSuppressed && !hasSummon && !hasManualSummon;

  const segments: WakeSummarySegment[] = [];
  const add = (
    key: string,
    tone: WakeSummarySegment['tone'],
    formatText: (handles: string[]) => string,
    defaultTitle: string,
  ) => {
    const g = groups.get(key);
    if (!g || g.handles.length === 0) return;
    segments.push({
      tone,
      kind: key,
      handles: g.handles,
      text: formatText(g.handles),
      title: g.notes.length > 0 ? g.notes.join('；') : defaultTitle,
    });
  };

  add('woken', 'woken', (hs) => `已唤醒 ${joinHandles(hs)}`, '命中实时监听（room_wait / listen）立即唤醒');
  add('woken_all', 'woken', (hs) => `已唤醒 ${joinHandles(hs)}（监听全部）`, '该成员以 filter=all 实时监听房间');
  add('waking_l3', 'woken', (hs) => `L3 唤醒 ${joinHandles(hs)}`, '已通过驱动自动拉起外部会话 (L3)');
  add('coalesced_l3', 'woken', (hs) => `合并 L3 唤醒 ${joinHandles(hs)}`, '已合并进进行中的 L3 唤醒回合');
  add('summoned', 'woken', (hs) => `已召入 ${joinHandles(hs)}`, '已通过 room_summon 拉起新会话');

  add('suppressed_loop_guard', 'warn', (hs) => `唤醒已熔断 ${joinHandles(hs)}`, '连续唤醒超过上限，消息已入库但暂停唤醒');

  add('queued_busy', 'muted', (hs) => `已入队 ${joinHandles(hs)}（处理中）`, '成员正在处理其他消息，将在下次读取时收到');
  add('queued_active', 'muted', (hs) => `已入队 ${joinHandles(hs)}（在线待读）`, '成员在线但未阻塞监听，将在下次读取时收到');
  add('offline', 'muted', (hs) => `未唤醒 ${joinHandles(hs)}（离线）`, '成员当前离线，消息已入队');
  add('not_in_room', 'muted', (hs) => `未送达 ${joinHandles(hs)}（未在房间）`, '目标尚未加入此房间');
  add('uninitialized_session', 'muted', (hs) => `未唤醒 ${joinHandles(hs)}（未绑定会话）`, '未绑定外部会话 ID，无法触发 L3 唤醒');
  add('wake_unsupported', 'muted', (hs) => `未唤醒 ${joinHandles(hs)}（驱动不支持唤醒）`, '当前驱动不支持 L3 自动唤醒');
  add('manual_invite_required', 'muted', (hs) => `需手动唤醒 ${joinHandles(hs)}`, '目标使用 manual 驱动，需人工唤醒');

  return { showFyiTag, segments };
}

export function formatMemberEventText(ev: MemberEvent): string {
  switch (ev.kind) {
    case 'left':
      return ev.handle ? `@${ev.handle} 退出了房间` : '成员退出了房间';
    case 'disconnected':
      return ev.handle ? `@${ev.handle} 断开连接并离开` : '成员断开连接并离开';
    case 'expired':
      return ev.handle ? `@${ev.handle} 租约超时离线` : '成员租约超时离线';
    case 'room_closed':
      return '房间已归档关闭';
    default:
      return ev.handle ? `@${ev.handle} 离开了房间` : '房间状态变更';
  }
}

export function formatRelativeTime(iso?: string, nowMs = Date.now()): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const diffSec = Math.max(0, Math.floor((nowMs - d.getTime()) / 1000));
  if (diffSec < 60) return '刚刚';
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `${diffMin} 分钟前`;
  const diffHr = Math.floor(diffMin / 60);
  if (diffHr < 24) return `${diffHr} 小时前`;
  return `${d.getMonth() + 1}月${d.getDate()}日`;
}

export function isSafeHttpUrl(raw: string): boolean {
  try {
    const parsed = new URL(raw);
    return parsed.protocol === 'http:' || parsed.protocol === 'https:';
  } catch {
    return false;
  }
}

export function normalizeHandleInput(raw: string): string {
  return raw.trim().replace(/^@+/, '').toLowerCase();
}

export function mergeMessagesAsc(existing: Message[], incoming: Message[]): Message[] {
  const bySeq = new Map<number, Message>();
  for (const m of existing) bySeq.set(m.seq, m);
  for (const m of incoming) bySeq.set(m.seq, m);
  return Array.from(bySeq.values()).sort((a, b) => a.seq - b.seq);
}

export function mergeMemberEvents(existing: MemberEvent[], incoming: MemberEvent[]): MemberEvent[] {
  const byKey = new Map<string, MemberEvent>();
  const keyOf = (ev: MemberEvent) =>
    ev.id > 0 ? `id:${ev.id}` : `syn:${ev.kind}:${ev.handle ?? ''}:${ev.created_at}`;
  for (const ev of existing) byKey.set(keyOf(ev), ev);
  for (const ev of incoming) byKey.set(keyOf(ev), ev);
  return Array.from(byKey.values()).sort((a, b) => {
    if (a.after_seq !== b.after_seq) return a.after_seq - b.after_seq;
    const ta = Date.parse(a.created_at) || 0;
    const tb = Date.parse(b.created_at) || 0;
    if (ta !== tb) return ta - tb;
    return a.id - b.id;
  });
}

export type TimelineItem =
  | { kind: 'message'; key: string; message: Message }
  | { kind: 'event'; key: string; event: MemberEvent };

/**
 * Interleaves durable room messages with persisted member exit events and read-only derived
 * lease-expiry events within the currently loaded history window.
 */
export function buildRoomTimeline(
  messages: Message[],
  events: MemberEvent[],
  members: Member[],
  hasMoreHistory: boolean,
): TimelineItem[] {
  const sortedMsgs = [...messages].sort((a, b) => a.seq - b.seq);
  const minSeq = sortedMsgs[0]?.seq ?? 0;
  const minMsgMs = sortedMsgs[0] ? Date.parse(sortedMsgs[0].created_at) || 0 : 0;

  const activeEvents: MemberEvent[] = [];
  for (const ev of events) {
    if (hasMoreHistory && sortedMsgs.length > 0 && ev.after_seq < minSeq) continue;
    activeEvents.push(ev);
  }

  for (const m of members) {
    if (m.presence !== 'offline' || isPendingSummon(m)) continue;
    if (m.leave_reason !== 'expired' || !m.left_at) continue;
    const expMs = Date.parse(m.left_at);
    if (Number.isNaN(expMs)) continue;
    if (hasMoreHistory && sortedMsgs.length > 0 && expMs < minMsgMs) continue;

    const seenMs = Date.parse(m.last_seen_at) || 0;
    const alreadyCovered = activeEvents.some(
      (ev) => ev.handle === m.handle && (Date.parse(ev.created_at) || 0) >= seenMs,
    );
    if (alreadyCovered) continue;

    let afterSeq = 0;
    for (const msg of sortedMsgs) {
      const msgMs = Date.parse(msg.created_at) || 0;
      if (msgMs <= expMs) afterSeq = msg.seq;
      else break;
    }
    activeEvents.push({
      id: 0,
      room: m.room,
      handle: m.handle,
      harness: m.harness,
      kind: 'expired',
      after_seq: afterSeq,
      created_at: m.left_at,
    });
  }

  type SortEntry = {
    seqKey: number;
    order: number;
    timeMs: number;
    tieId: number;
    tieHandle: string;
    item: TimelineItem;
  };
  const entries: SortEntry[] = [];
  for (const msg of sortedMsgs) {
    entries.push({
      seqKey: msg.seq,
      order: 0,
      timeMs: Date.parse(msg.created_at) || 0,
      tieId: msg.seq,
      tieHandle: msg.sender_handle,
      item: { kind: 'message', key: `msg-${msg.seq}`, message: msg },
    });
  }
  for (const ev of activeEvents) {
    const key = ev.id > 0 ? `ev-${ev.id}` : `ev-exp-${ev.handle ?? ''}-${ev.created_at}`;
    entries.push({
      seqKey: ev.after_seq,
      order: 1,
      timeMs: Date.parse(ev.created_at) || 0,
      tieId: ev.id,
      tieHandle: ev.handle ?? '',
      item: { kind: 'event', key, event: ev },
    });
  }

  entries.sort((a, b) => {
    if (a.seqKey !== b.seqKey) return a.seqKey - b.seqKey;
    if (a.order !== b.order) return a.order - b.order;
    if (a.timeMs !== b.timeMs) return a.timeMs - b.timeMs;
    if (a.tieId !== b.tieId) return a.tieId - b.tieId;
    return a.tieHandle.localeCompare(b.tieHandle);
  });

  return entries.map((e) => e.item);
}

/**
 * Merges a room detail response into client state while normalizing omitted boolean flags
 * and preventing stale ghost "load more" buttons when the room already loaded from seq 1.
 */
export function mergeRoomDetailSnapshot(
  prev: RoomDetailResponse | null,
  resp: RoomDetailResponse,
  silent: boolean,
): RoomDetailResponse {
  const normalized: RoomDetailResponse = {
    ...resp,
    recent_messages: resp.recent_messages ?? [],
    members: resp.members ?? [],
    state: resp.state ?? [],
    events: resp.events ?? [],
    active_wakes: resp.active_wakes ?? [],
    has_more_history: Boolean(resp.has_more_history),
  };
  if (silent && prev && prev.room.name === resp.room.name) {
    if (prev.recent_messages.length === 0 || normalized.recent_messages.length === 0) {
      return normalized;
    }
    const prevNewest = prev.recent_messages[prev.recent_messages.length - 1].seq;
    const respOldest = normalized.recent_messages[0].seq;
    // Reset to the authoritative latest page if reconnect jumped past >1 page, preventing silent gaps.
    if (respOldest > prevNewest + 1) {
      return normalized;
    }
    // Preserve strictly older already-paginated messages while letting the latest server page authoritatively
    // replace seq >= respOldest (clears rolled-back handoffs and refreshes persisted receipts).
    const prevOlder = prev.recent_messages.filter((m) => m.seq < respOldest);
    const merged = [...prevOlder, ...normalized.recent_messages];
    const mergedEvents = mergeMemberEvents(
      (prev.events ?? []).filter((ev) => ev.after_seq < respOldest),
      normalized.events ?? [],
    );
    const hasMore =
      prevOlder.length > 0
        ? Boolean(prev.has_more_history) && prevOlder[0].seq > 1
        : normalized.has_more_history;
    return {
      ...normalized,
      recent_messages: merged,
      events: mergedEvents,
      has_more_history: hasMore,
    };
  }
  return normalized;
}
