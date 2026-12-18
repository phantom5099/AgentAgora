import {
  assertNever,
  type ActiveWake,
  type DeliveryReceipt,
  type DeliveryReceiptStatus,
  type LeaveReason,
  type Member,
  type MemberEvent,
  type MemberMessagesResponse,
  type Message,
  type Room,
  type RoomDetailResponse,
  type RoomSummary,
  type StateMeta,
  type WakePolicy,
} from '../api/types';

export function isLoopGuardPaused(room: Pick<Room, 'max_hops' | 'consecutive_wakes'>): boolean {
  return room.max_hops > 0 && room.consecutive_wakes > room.max_hops;
}

export function isSummonMessage(msg: Pick<Message, 'sender_handle' | 'sender_harness'>): boolean {
  return msg.sender_handle === 'summon' && msg.sender_harness === 'system';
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

export type MemberStatusView =
  | {
      readonly kind: 'waking_l3' | 'waiting' | 'busy' | 'active' | 'pending';
      readonly label: string;
      readonly dotClass: string;
      readonly muted: boolean;
    }
  | {
      readonly kind: 'offline';
      readonly label: string;
      readonly dotClass: string;
      readonly muted: true;
      readonly exitTime?: string;
    };

export type MemberWakePolicyKind = 'l3_ready' | 'auto_incomplete' | 'manual_bound' | 'manual';

export interface MemberWakePolicyView {
  readonly kind: MemberWakePolicyKind;
  readonly policy: WakePolicy;
  readonly shortLabel: string;
  readonly tone: 'ready' | 'warn' | 'muted' | 'faint';
  readonly showInRow: boolean;
  readonly detailLabel: string;
  readonly driverLabel: string;
  readonly driverMissing: boolean;
  readonly sessionLabel: string;
  readonly sessionMissing: boolean;
  readonly title: string;
}

export interface MemberWakeSummary {
  readonly l3Ready: number;
  readonly autoIncomplete: number;
  readonly waiting: number;
  readonly online: number;
  readonly total: number;
}

export function memberWakePolicyView(member: Member): MemberWakePolicyView {
  const driver = (member.driver ?? '').trim();
  const isManualDriver = driver.toLowerCase() === 'manual';
  const sessionId = member.external_session_id.trim();
  const isAuto = member.wake_policy === 'auto';
  const isWebHuman = (member.harness ?? '').trim().toLowerCase() === 'web' && !driver && !isAuto;

  if (isAuto && driver && !isManualDriver && sessionId) {
    return {
      kind: 'l3_ready',
      policy: 'auto',
      shortLabel: 'auto',
      tone: 'ready',
      showInRow: true,
      detailLabel: 'auto（L3 就绪）',
      driverLabel: driver,
      driverMissing: false,
      sessionLabel: sessionId,
      sessionMissing: false,
      title: `自动唤醒 (L3 就绪) · 驱动 ${driver} · 会话 ${sessionId}`,
    };
  }

  if (isAuto) {
    const missing: string[] = [];
    if (!driver) missing.push('驱动');
    else if (isManualDriver) missing.push('支持 L3 的驱动');
    if (!sessionId && !isManualDriver) missing.push('外部会话 ID');
    const reason = missing.join('与');
    return {
      kind: 'auto_incomplete',
      policy: 'auto',
      shortLabel: 'auto!',
      tone: 'warn',
      showInRow: true,
      detailLabel: `auto（未就绪：缺少${reason}）`,
      driverLabel: driver || '未绑定（无法 L3 唤醒）',
      driverMissing: !driver || isManualDriver,
      sessionLabel: sessionId || (isManualDriver ? '未绑定' : '未绑定（无法 L3 唤醒）'),
      sessionMissing: !sessionId && !isManualDriver,
      title: `已设为 auto，但缺少${reason}，无法触发 L3 唤醒`,
    };
  }

  if (driver && !isManualDriver) {
    return {
      kind: 'manual_bound',
      policy: 'manual',
      shortLabel: 'manual',
      tone: 'muted',
      showInRow: true,
      detailLabel: 'manual（已绑驱动，仅 L1/L2）',
      driverLabel: driver,
      driverMissing: false,
      sessionLabel: sessionId || '未绑定',
      sessionMissing: false,
      title: `手动唤醒 (manual) · 已绑驱动 ${driver}，仅响应 room_wait / listen`,
    };
  }

  return {
    kind: 'manual',
    policy: 'manual',
    shortLabel: 'manual',
    tone: 'faint',
    showInRow: !isWebHuman,
    detailLabel: isManualDriver ? 'manual（手动驱动，仅 L1/L2）' : 'manual（未绑定驱动，仅 L1/L2）',
    driverLabel: driver || '未绑定',
    driverMissing: false,
    sessionLabel: sessionId || '未绑定',
    sessionMissing: false,
    title: isManualDriver
      ? '手动唤醒 (manual) · 当前为手动驱动，仅响应 room_wait / listen'
      : '手动唤醒 (manual) · 未绑定 L3 驱动，仅响应 room_wait / listen',
  };
}

export function summarizeMembersWake(members: readonly Member[]): MemberWakeSummary {
  let l3Ready = 0;
  let autoIncomplete = 0;
  let waiting = 0;
  let online = 0;
  for (const m of members) {
    const pv = memberWakePolicyView(m);
    if (pv.kind === 'l3_ready') l3Ready += 1;
    else if (pv.kind === 'auto_incomplete') autoIncomplete += 1;
    if (m.presence === 'waiting') waiting += 1;
    if (m.presence !== 'offline') online += 1;
  }
  return { l3Ready, autoIncomplete, waiting, online, total: members.length };
}

export function leaveReasonLabel(reason?: LeaveReason): string {
  if (reason === undefined) return '已离线';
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
      return assertNever(reason);
  }
}

function offlineStatus(label: string, exitTime: string): MemberStatusView {
  return exitTime
    ? { kind: 'offline', label, dotClass: 'dot-offline', muted: true, exitTime }
    : { kind: 'offline', label, dotClass: 'dot-offline', muted: true };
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
    case 'offline': {
      if (isPendingSummon(member)) {
        return { kind: 'pending', label: '待握手', dotClass: 'dot-pending', muted: true };
      }
      const ts = member.left_at || member.last_seen_at;
      const exitTime = ts ? formatEventTime(ts, nowMs) : '';
      const reason = member.leave_reason;
      if (reason === undefined) {
        return offlineStatus('离线', exitTime);
      }
      switch (reason) {
        case 'left':
          return offlineStatus('已退出', exitTime);
        case 'disconnected':
          return offlineStatus('已断开', exitTime);
        case 'expired':
          return offlineStatus('超时离线', exitTime);
        case 'room_closed':
          return offlineStatus('已离线', exitTime);
        default:
          return assertNever(reason);
      }
    }
    default:
      return assertNever(member.presence);
  }
}

const HARNESS_LABELS: Readonly<Record<string, string>> = {
  'antigravity': 'Antigravity',
  'antigravity-app': 'Antigravity',
  'antigravity-client': 'Antigravity',
  'agy': 'Antigravity',
  'codex': 'Codex',
  'openai-codex': 'Codex',
  'claude': 'Claude',
  'claude-code': 'Claude',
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
  const firstWs = summary.workspaces[0];
  return workspaceBaseName(firstWs);
}

export function filterRooms(rooms: readonly RoomSummary[], query: string): RoomSummary[] {
  const q = query.trim().toLowerCase();
  if (!q) return [...rooms];
  return rooms.filter((r) => {
    if (r.name.toLowerCase().includes(q)) return true;
    if (r.topic && r.topic.toLowerCase().includes(q)) return true;
    if (r.workspaces.some((w) => w.toLowerCase().includes(q))) return true;
    return false;
  });
}

export function avatarLetter(handle: string): string {
  const clean = handle.trim().replace(/^@/, '');
  const first = clean.charAt(0);
  return first ? first.toUpperCase() : '?';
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

export function shouldFoldBody(body: string): { readonly foldable: boolean; readonly lineCount: number } {
  const lines = body.split(/\r?\n/);
  const lineCount = lines.length;
  return {
    foldable: lineCount > 8 || body.length > 480,
    lineCount,
  };
}

export function formatReadWatermark(members: readonly Member[], latestSeq: number): string {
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

export type WakeSummaryGroupKey = DeliveryReceiptStatus | 'woken_all';

export interface WakeSummarySegment {
  readonly tone: 'woken' | 'warn' | 'muted';
  readonly kind: WakeSummaryGroupKey;
  readonly handles: readonly string[];
  readonly text: string;
  readonly title?: string;
}

export type WakeBadgeKind = 'wake' | 'wake_no_mentions' | 'no_wake' | 'suppressed' | 'summon';

export interface WakeBadge {
  readonly kind: WakeBadgeKind;
  readonly label: string;
  readonly title: string;
  readonly tone: 'active' | 'soft' | 'muted' | 'warn';
}

export interface MessageWakeSummary {
  readonly wakeBadge: WakeBadge;
  readonly muteMentions: boolean;
  readonly segments: readonly WakeSummarySegment[];
}

const MAX_VISIBLE_RECEIPT_HANDLES = 4;

function formatHandleList(handles: readonly string[]): string {
  return handles.map((h) => `@${h}`).join('、');
}

function joinHandles(handles: readonly string[]): string {
  if (handles.length <= MAX_VISIBLE_RECEIPT_HANDLES) {
    return formatHandleList(handles);
  }
  return `${formatHandleList(handles.slice(0, MAX_VISIBLE_RECEIPT_HANDLES))} 等 ${handles.length} 人`;
}

function groupHandlesByStatus(receipts: readonly DeliveryReceipt[]) {
  const groups = new Map<WakeSummaryGroupKey, { handles: string[]; notes: string[] }>();
  for (const r of receipts) {
    const key: WakeSummaryGroupKey =
      r.status === 'woken' && r.note === 'subscribed with filter=all' ? 'woken_all' : r.status;
    const entry = groups.get(key) ?? { handles: [], notes: [] };
    if (!entry.handles.includes(r.handle)) entry.handles.push(r.handle);
    if (r.note && !entry.notes.includes(r.note)) entry.notes.push(r.note);
    groups.set(key, entry);
  }
  return groups;
}

const ORDERED_WAKE_KEYS: readonly WakeSummaryGroupKey[] = [
  'woken',
  'woken_all',
  'waking_l3',
  'coalesced_l3',
  'summoned',
  'suppressed_loop_guard',
  'queued_busy',
  'queued_active',
  'offline',
  'not_in_room',
  'uninitialized_session',
  'wake_unsupported',
  'manual_invite_required',
  'no_wake',
  'unknown',
];

function describeWakeKey(
  key: WakeSummaryGroupKey,
  handles: readonly string[],
): { readonly tone: WakeSummarySegment['tone']; readonly text: string; readonly defaultTitle: string } | null {
  switch (key) {
    case 'woken':
      return { tone: 'woken', text: `已唤醒 ${joinHandles(handles)}`, defaultTitle: '命中实时监听（room_wait / listen）立即唤醒' };
    case 'woken_all':
      return { tone: 'woken', text: `已唤醒 ${joinHandles(handles)}（监听全部）`, defaultTitle: '该成员以 filter=all 实时监听房间' };
    case 'waking_l3':
      return { tone: 'woken', text: `L3 唤醒 ${joinHandles(handles)}`, defaultTitle: '已通过驱动自动拉起外部会话 (L3)' };
    case 'coalesced_l3':
      return { tone: 'woken', text: `合并 L3 唤醒 ${joinHandles(handles)}`, defaultTitle: '已合并进进行中的 L3 唤醒回合' };
    case 'summoned':
      return { tone: 'woken', text: `已召入 ${joinHandles(handles)}`, defaultTitle: '已通过 room_summon 拉起新会话' };
    case 'suppressed_loop_guard':
      return { tone: 'warn', text: `唤醒已熔断 ${joinHandles(handles)}`, defaultTitle: '连续唤醒超过上限，消息已入库但暂停唤醒' };
    case 'queued_busy':
      return { tone: 'muted', text: `已入队 ${joinHandles(handles)}（处理中）`, defaultTitle: '成员正在处理其他消息，将在下次读取时收到' };
    case 'queued_active':
      return { tone: 'muted', text: `已入队 ${joinHandles(handles)}（在线待读）`, defaultTitle: '成员在线但未阻塞监听，将在下次读取时收到' };
    case 'offline':
      return { tone: 'muted', text: `未唤醒 ${joinHandles(handles)}（离线）`, defaultTitle: '成员当前离线，消息已入队' };
    case 'not_in_room':
      return { tone: 'muted', text: `未送达 ${joinHandles(handles)}（未在房间）`, defaultTitle: '目标尚未加入此房间' };
    case 'uninitialized_session':
      return { tone: 'muted', text: `未唤醒 ${joinHandles(handles)}（未绑定会话）`, defaultTitle: '未绑定外部会话 ID，无法触发 L3 唤醒' };
    case 'wake_unsupported':
      return { tone: 'muted', text: `未唤醒 ${joinHandles(handles)}（驱动不支持唤醒）`, defaultTitle: '当前驱动不支持 L3 自动唤醒' };
    case 'manual_invite_required':
      return { tone: 'muted', text: `需手动唤醒 ${joinHandles(handles)}`, defaultTitle: '目标使用 manual 驱动，需人工唤醒' };
    case 'no_wake':
      return null;
    case 'unknown':
      return { tone: 'muted', text: `状态更新 ${joinHandles(handles)}`, defaultTitle: '收到未知唤醒回执状态' };
    default:
      return assertNever(key);
  }
}

function resolveWakeBadge(
  msg: Message,
  isSystemSummon: boolean,
  hasSuppressed: boolean,
  hasSummon: boolean,
  hasManualSummon: boolean,
  noWakeCount: number,
): WakeBadge {
  if (isSystemSummon || hasSummon || hasManualSummon) {
    return {
      kind: 'summon',
      label: '召唤',
      title: '跨宿主召入交接消息',
      tone: 'muted',
    };
  }
  if (hasSuppressed) {
    return {
      kind: 'suppressed',
      label: '已熔断',
      title: '发送时请求了唤醒，但因连续唤醒达到上限被熔断抑制（入库 wake=false）',
      tone: 'warn',
    };
  }
  if (!msg.wake) {
    const suffix = noWakeCount > 0 ? `（已跳过 ${noWakeCount} 个目标）` : '';
    return {
      kind: 'no_wake',
      label: '不唤醒',
      title: `wake=false：仅同步入库，不唤醒任何成员${suffix}`,
      tone: 'muted',
    };
  }
  if (msg.mentions.length === 0 && msg.receipts.length === 0) {
    return {
      kind: 'wake_no_mentions',
      label: '唤醒 · 无提及',
      title: 'wake=true，但未解析到 @ 提及（仅会唤醒 filter=all 监听者）',
      tone: 'soft',
    };
  }
  return {
    kind: 'wake',
    label: '唤醒',
    title: 'wake=true：尝试唤醒提及对象与监听成员',
    tone: 'active',
  };
}

/**
 * Projects persisted message delivery receipts into a concise, truthful wake summary
 * without fabricating status on legacy messages that predate receipt persistence.
 */
export function summarizeWakeReceipts(msg: Message): MessageWakeSummary {
  const isSystemSummon = isSummonMessage(msg);
  if (msg.receipts.length === 0) {
    const wakeBadge = resolveWakeBadge(msg, isSystemSummon, false, false, false, 0);
    return {
      wakeBadge,
      muteMentions: wakeBadge.kind === 'no_wake',
      segments: [],
    };
  }

  const groups = groupHandlesByStatus(msg.receipts);
  const hasSuppressed = groups.has('suppressed_loop_guard');
  const hasSummon = groups.has('summoned');
  const hasManualSummon = !msg.wake && groups.has('manual_invite_required');
  const noWakeCount = groups.get('no_wake')?.handles.length ?? 0;
  const wakeBadge = resolveWakeBadge(
    msg,
    isSystemSummon,
    hasSuppressed,
    hasSummon,
    hasManualSummon,
    noWakeCount,
  );

  const segments: WakeSummarySegment[] = [];
  for (const key of ORDERED_WAKE_KEYS) {
    const g = groups.get(key);
    if (!g || g.handles.length === 0) continue;
    const desc = describeWakeKey(key, g.handles);
    if (!desc) continue;
    const baseTitle = g.notes.length > 0 ? g.notes.join('；') : desc.defaultTitle;
    const title =
      g.handles.length > MAX_VISIBLE_RECEIPT_HANDLES
        ? `${formatHandleList(g.handles)}\n${baseTitle}`
        : baseTitle;
    segments.push({
      tone: desc.tone,
      kind: key,
      handles: g.handles,
      text: desc.text,
      title,
    });
  }

  return { wakeBadge, muteMentions: wakeBadge.kind === 'no_wake', segments };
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
    case 'unknown':
      return ev.handle ? `@${ev.handle} 离开了房间` : '房间状态变更';
    default:
      return assertNever(ev.kind);
  }
}

export function formatByteSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  if (bytes < 1024) return `${Math.round(bytes)} B`;
  const kb = bytes / 1024;
  if (kb < 1024) return `${kb >= 10 ? Math.round(kb) : kb.toFixed(1)} KB`;
  const mb = kb / 1024;
  return `${mb >= 10 ? Math.round(mb) : mb.toFixed(1)} MB`;
}

export function formatStateMetrics(meta: Pick<StateMeta, 'size_bytes' | 'lines'>): string {
  if (meta.size_bytes <= 0 && meta.lines <= 0) return '空内容';
  return `${meta.lines} 行 · ${formatByteSize(meta.size_bytes)}`;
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

export function mergeMessagesAsc(existing: readonly Message[], incoming: readonly Message[]): Message[] {
  const bySeq = new Map<number, Message>();
  for (const m of existing) bySeq.set(m.seq, m);
  for (const m of incoming) bySeq.set(m.seq, m);
  return Array.from(bySeq.values()).sort((a, b) => a.seq - b.seq);
}

// A sender's sequence numbers are sparse. Only an overlapping page proves that
// previously loaded history is still contiguous after a reconnect.
export function mergeMemberHistory(
  previous: MemberMessagesResponse,
  latest: MemberMessagesResponse,
): MemberMessagesResponse {
  const first = latest.messages[0];
  if (!first || !latest.has_more_history || !previous.messages.some((m) => m.seq === first.seq)) {
    return latest;
  }
  return {
    messages: [...previous.messages.filter((m) => m.seq < first.seq), ...latest.messages],
    has_more_history: previous.has_more_history,
  };
}

export function mergeFirehoseDesc(
  existing: readonly Message[],
  incoming: readonly Message[],
  maxItems = 200,
): Message[] {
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
    .slice(0, maxItems);
}

function mergeMemberEvents(
  existing: readonly MemberEvent[],
  incoming: readonly MemberEvent[],
): MemberEvent[] {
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
  | { readonly kind: 'message'; readonly key: string; readonly message: Message }
  | { readonly kind: 'event'; readonly key: string; readonly event: MemberEvent };

/**
 * Interleaves durable room messages with persisted member exit events and read-only derived
 * lease-expiry events within the currently loaded history window.
 */
export function buildRoomTimeline(
  messages: readonly Message[],
  events: readonly MemberEvent[],
  members: readonly Member[],
  hasMoreHistory: boolean,
  messageFilter?: (msg: Message) => boolean,
): TimelineItem[] {
  const sortedMsgs = [...messages].sort((a, b) => a.seq - b.seq);
  if (messageFilter) {
    return sortedMsgs
      .filter(messageFilter)
      .map((message): TimelineItem => ({ kind: 'message', key: `msg-${message.seq}`, message }));
  }
  const oldestMsg = sortedMsgs[0];
  const minSeq = oldestMsg?.seq ?? 0;
  const minMsgMs = oldestMsg ? Date.parse(oldestMsg.created_at) || 0 : 0;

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
      ...(m.harness !== undefined ? { harness: m.harness } : {}),
      kind: 'expired',
      after_seq: afterSeq,
      created_at: m.left_at,
    });
  }

  type SortEntry = {
    readonly seqKey: number;
    readonly order: number;
    readonly timeMs: number;
    readonly tieId: number;
    readonly tieHandle: string;
    readonly item: TimelineItem;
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
 * Merges a room detail response into client state while preventing stale ghost
 * "load more" buttons when the room already loaded from seq 1.
 */
export function mergeRoomDetailSnapshot(
  prev: RoomDetailResponse | null,
  resp: RoomDetailResponse,
  silent: boolean,
): RoomDetailResponse {
  if (silent && prev && prev.room.name === resp.room.name) {
    const prevLast = prev.recent_messages[prev.recent_messages.length - 1];
    const respFirst = resp.recent_messages[0];
    if (!prevLast || !respFirst) {
      return resp;
    }
    // Reset to the authoritative latest page if reconnect jumped past >1 page, preventing silent gaps.
    if (respFirst.seq > prevLast.seq + 1) {
      return resp;
    }
    // Preserve strictly older already-paginated messages while letting the latest server page authoritatively
    // replace seq >= respFirst.seq (clears rolled-back handoffs and refreshes persisted receipts).
    const prevOlder = prev.recent_messages.filter((m) => m.seq < respFirst.seq);
    const merged = [...prevOlder, ...resp.recent_messages];
    const mergedEvents = mergeMemberEvents(
      prev.events.filter((ev) => ev.after_seq < respFirst.seq),
      resp.events,
    );
    const oldestPrev = prevOlder[0];
    const hasMore = oldestPrev !== undefined
      ? prev.has_more_history && oldestPrev.seq > 1
      : resp.has_more_history;
    return {
      ...resp,
      recent_messages: merged,
      events: mergedEvents,
      has_more_history: hasMore,
    };
  }
  return resp;
}

export function mergeOlderRoomPage(
  prev: RoomDetailResponse,
  older: RoomDetailResponse,
): RoomDetailResponse {
  const merged = mergeMessagesAsc(older.recent_messages, prev.recent_messages);
  const mergedEvents = mergeMemberEvents(older.events, prev.events);
  return {
    ...prev,
    recent_messages: merged,
    events: mergedEvents,
    has_more_history: older.has_more_history && (merged[0]?.seq ?? 0) > 1,
  };
}
