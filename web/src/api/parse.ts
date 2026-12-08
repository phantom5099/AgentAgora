import type {
  ActiveWake,
  DeliveryReceipt,
  DeliveryReceiptStatus,
  DriverMode,
  DriverStatus,
  LeaveReason,
  ListDriversResponse,
  ListRoomsResponse,
  Member,
  MemberBrief,
  MemberEvent,
  MemberEventKind,
  Message,
  PostMessageResponse,
  Presence,
  RecentMessagesResponse,
  Ref,
  Room,
  RoomDetailResponse,
  RoomSummary,
  StateEntry,
  SyncEvent,
  SyncReason,
  WakePolicy,
} from './types';

type JsonRecord = Record<string, unknown>;

function isRecord(v: unknown): v is JsonRecord {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

function asString(v: unknown): string | undefined {
  return typeof v === 'string' ? v : undefined;
}

function asNumber(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined;
}

function asBoolean(v: unknown): boolean | undefined {
  return typeof v === 'boolean' ? v : undefined;
}

function asStringArray(v: unknown): string[] {
  if (!Array.isArray(v)) return [];
  const out: string[] = [];
  for (const item of v) {
    if (typeof item === 'string') out.push(item);
  }
  return out;
}

function asStringMap(v: unknown): Record<string, string> | undefined {
  if (!isRecord(v)) return undefined;
  const out: Record<string, string> = {};
  let hasAny = false;
  for (const [k, val] of Object.entries(v)) {
    if (typeof val === 'string') {
      out[k] = val;
      hasAny = true;
    }
  }
  return hasAny ? out : undefined;
}

function parsePresence(v: unknown): Presence {
  switch (v) {
    case 'waiting':
    case 'busy':
    case 'active':
    case 'offline':
      return v;
    default:
      return 'offline';
  }
}

function parseWakePolicy(v: unknown): WakePolicy | undefined {
  if (v === 'auto' || v === 'manual') return v;
  return undefined;
}

function parseLeaveReason(v: unknown): LeaveReason | undefined {
  switch (v) {
    case 'left':
    case 'disconnected':
    case 'expired':
    case 'room_closed':
      return v;
    default:
      return undefined;
  }
}

function parseMemberEventKind(v: unknown): MemberEventKind {
  return parseLeaveReason(v) ?? 'unknown';
}

function parseSyncReason(v: unknown): SyncReason {
  switch (v) {
    case 'member':
    case 'waiter':
    case 'waker':
    case 'state':
    case 'room':
      return v;
    default:
      return 'unknown';
  }
}

function parseDriverMode(v: unknown): DriverMode {
  switch (v) {
    case 'exec':
    case 'http':
    case 'manual':
      return v;
    default:
      return 'manual';
  }
}

function parseReceiptStatus(v: unknown): DeliveryReceiptStatus {
  switch (v) {
    case 'woken':
    case 'waking_l3':
    case 'coalesced_l3':
    case 'summoned':
    case 'suppressed_loop_guard':
    case 'no_wake':
    case 'queued_busy':
    case 'queued_active':
    case 'offline':
    case 'not_in_room':
    case 'uninitialized_session':
    case 'wake_unsupported':
    case 'manual_invite_required':
      return v;
    default:
      return 'unknown';
  }
}

function fail(context: string): never {
  throw new Error(`响应格式无效：${context}`);
}

export function parseApiErrorMessage(raw: unknown): string | undefined {
  if (!isRecord(raw)) return undefined;
  const msg = asString(raw['error']);
  return msg && msg.trim() ? msg : undefined;
}

function parseRoom(raw: unknown): Room {
  if (!isRecord(raw)) fail('room');
  const name = asString(raw['name']);
  const seq = asNumber(raw['seq']);
  const maxHops = asNumber(raw['max_hops']);
  const wakes = asNumber(raw['consecutive_wakes']);
  const closed = asBoolean(raw['closed']);
  const updatedAt = asString(raw['updated_at']);
  if (!name || seq === undefined || maxHops === undefined || wakes === undefined || closed === undefined || updatedAt === undefined) {
    fail('room fields');
  }
  const topic = asString(raw['topic']);
  return {
    name,
    ...(topic !== undefined ? { topic } : {}),
    seq,
    max_hops: maxHops,
    consecutive_wakes: wakes,
    closed,
    updated_at: updatedAt,
  };
}

function parseMemberBrief(raw: unknown): MemberBrief | null {
  if (!isRecord(raw)) return null;
  const handle = asString(raw['handle']);
  if (!handle) return null;
  const harness = asString(raw['harness']);
  const cwd = asString(raw['cwd']);
  const summary = asString(raw['summary']);
  return {
    handle,
    ...(harness !== undefined ? { harness } : {}),
    presence: parsePresence(raw['presence']),
    ...(cwd !== undefined ? { cwd } : {}),
    ...(summary !== undefined ? { summary } : {}),
  };
}

function parseRoomSummary(raw: unknown): RoomSummary | null {
  if (!isRecord(raw)) return null;
  const name = asString(raw['name']);
  const seq = asNumber(raw['seq']);
  const closed = asBoolean(raw['closed']);
  const lastActivity = asString(raw['last_activity_at']);
  if (!name || seq === undefined || closed === undefined || lastActivity === undefined) {
    return null;
  }
  const onlineMembers: MemberBrief[] = [];
  if (Array.isArray(raw['online_members'])) {
    for (const item of raw['online_members']) {
      const parsed = parseMemberBrief(item);
      if (parsed) onlineMembers.push(parsed);
    }
  }
  const topic = asString(raw['topic']);
  return {
    name,
    ...(topic !== undefined ? { topic } : {}),
    seq,
    online_members: onlineMembers,
    workspaces: asStringArray(raw['workspaces']),
    closed,
    loop_guard_paused: Boolean(asBoolean(raw['loop_guard_paused'])),
    last_activity_at: lastActivity,
  };
}

function parseMember(raw: unknown): Member | null {
  if (!isRecord(raw)) return null;
  const room = asString(raw['room']);
  const handle = asString(raw['handle']);
  const readSeq = asNumber(raw['read_seq']);
  const lastPostedSeq = asNumber(raw['last_posted_seq']);
  const lastSeenAt = asString(raw['last_seen_at']);
  if (!room || !handle || readSeq === undefined || lastPostedSeq === undefined || lastSeenAt === undefined) {
    return null;
  }
  const sessionId = asString(raw['session_id']);
  const harness = asString(raw['harness']);
  const driver = asString(raw['driver']);
  const wakePolicy = parseWakePolicy(raw['wake_policy']);
  const driverMeta = asStringMap(raw['driver_meta']);
  const cwd = asString(raw['cwd']);
  const summary = asString(raw['summary']);
  const lastDelivered = asNumber(raw['last_delivered_seq']);
  const leaseRaw = raw['lease_expires_at'];
  const leaseExpiresAt = leaseRaw === null ? null : asString(leaseRaw);
  const leftRaw = raw['left_at'];
  const leftAt = leftRaw === null ? null : asString(leftRaw);
  const leaveReason = parseLeaveReason(raw['leave_reason']);
  return {
    room,
    handle,
    ...(sessionId !== undefined ? { session_id: sessionId } : {}),
    ...(harness !== undefined ? { harness } : {}),
    ...(driver !== undefined ? { driver } : {}),
    external_session_id: asString(raw['external_session_id']) ?? '',
    ...(wakePolicy !== undefined ? { wake_policy: wakePolicy } : {}),
    ...(driverMeta !== undefined ? { driver_meta: driverMeta } : {}),
    ...(cwd !== undefined ? { cwd } : {}),
    ...(summary !== undefined ? { summary } : {}),
    presence: parsePresence(raw['presence']),
    read_seq: readSeq,
    ...(lastDelivered !== undefined ? { last_delivered_seq: lastDelivered } : {}),
    last_posted_seq: lastPostedSeq,
    last_seen_at: lastSeenAt,
    ...(leaseExpiresAt !== undefined ? { lease_expires_at: leaseExpiresAt } : {}),
    ...(leftAt !== undefined ? { left_at: leftAt } : {}),
    ...(leaveReason !== undefined ? { leave_reason: leaveReason } : {}),
  };
}

function parseRef(raw: unknown): Ref | null {
  if (!isRecord(raw)) return null;
  const kind = asString(raw['kind']);
  const target = asString(raw['target']);
  if (!kind || !target) return null;
  const note = asString(raw['note']);
  return {
    kind,
    target,
    ...(note !== undefined ? { note } : {}),
  };
}

function parseReceipt(raw: unknown): DeliveryReceipt | null {
  if (!isRecord(raw)) return null;
  const handle = asString(raw['handle']);
  const statusRaw = asString(raw['status']);
  if (!handle || !statusRaw) return null;
  const note = asString(raw['note']);
  return {
    handle,
    status: parseReceiptStatus(statusRaw),
    ...(note !== undefined ? { note } : {}),
  };
}

export function parseMessageFrame(raw: unknown): Message | null {
  if (!isRecord(raw)) return null;
  const seq = asNumber(raw['seq']);
  const room = asString(raw['room']);
  const senderHandle = asString(raw['sender_handle']);
  const body = asString(raw['body']);
  const wake = asBoolean(raw['wake']);
  const createdAt = asString(raw['created_at']);
  if (
    seq === undefined ||
    !room ||
    !senderHandle ||
    body === undefined ||
    wake === undefined ||
    createdAt === undefined
  ) {
    return null;
  }
  const refs: Ref[] = [];
  if (Array.isArray(raw['refs'])) {
    for (const item of raw['refs']) {
      const parsed = parseRef(item);
      if (parsed) refs.push(parsed);
    }
  }
  const receipts: DeliveryReceipt[] = [];
  if (Array.isArray(raw['receipts'])) {
    for (const item of raw['receipts']) {
      const parsed = parseReceipt(item);
      if (parsed) receipts.push(parsed);
    }
  }
  const senderHarness = asString(raw['sender_harness']);
  return {
    seq,
    room,
    sender_handle: senderHandle,
    ...(senderHarness !== undefined ? { sender_harness: senderHarness } : {}),
    body,
    mentions: asStringArray(raw['mentions']),
    refs,
    receipts,
    wake,
    created_at: createdAt,
  };
}

function parseMemberEvent(raw: unknown): MemberEvent | null {
  if (!isRecord(raw)) return null;
  const id = asNumber(raw['id']);
  const room = asString(raw['room']);
  const afterSeq = asNumber(raw['after_seq']);
  const createdAt = asString(raw['created_at']);
  if (id === undefined || !room || afterSeq === undefined || createdAt === undefined) {
    return null;
  }
  const handle = asString(raw['handle']);
  const harness = asString(raw['harness']);
  return {
    id,
    room,
    ...(handle !== undefined ? { handle } : {}),
    ...(harness !== undefined ? { harness } : {}),
    kind: parseMemberEventKind(raw['kind']),
    after_seq: afterSeq,
    created_at: createdAt,
  };
}

function parseStateEntry(raw: unknown): StateEntry | null {
  if (!isRecord(raw)) return null;
  const room = asString(raw['room']);
  const key = asString(raw['key']);
  const value = asString(raw['value']);
  const version = asNumber(raw['version']);
  const updatedAt = asString(raw['updated_at']);
  if (!room || !key || value === undefined || version === undefined || updatedAt === undefined) {
    return null;
  }
  const updatedBy = asString(raw['updated_by']);
  return {
    room,
    key,
    value,
    version,
    ...(updatedBy !== undefined ? { updated_by: updatedBy } : {}),
    updated_at: updatedAt,
  };
}

function parseActiveWake(raw: unknown): ActiveWake | null {
  if (!isRecord(raw)) return null;
  const room = asString(raw['room']);
  const handle = asString(raw['handle']);
  const targetSeq = asNumber(raw['target_seq']);
  if (!room || !handle || targetSeq === undefined) return null;
  return {
    room,
    handle,
    target_seq: targetSeq,
    coalesced: Boolean(asBoolean(raw['coalesced'])),
  };
}

function parseDriverStatus(raw: unknown): DriverStatus | null {
  if (!isRecord(raw)) return null;
  const name = asString(raw['name']);
  const available = asBoolean(raw['available']);
  const supportsSpawn = asBoolean(raw['supports_spawn']);
  const supportsWake = asBoolean(raw['supports_wake']);
  if (!name || available === undefined || supportsSpawn === undefined || supportsWake === undefined) {
    return null;
  }
  const description = asString(raw['description']);
  const resolvedTarget = asString(raw['resolved_target']);
  const note = asString(raw['note']);
  return {
    name,
    aliases: asStringArray(raw['aliases']),
    ...(description !== undefined ? { description } : {}),
    mode: parseDriverMode(raw['mode']),
    available,
    ...(resolvedTarget !== undefined ? { resolved_target: resolvedTarget } : {}),
    supports_spawn: supportsSpawn,
    supports_wake: supportsWake,
    ...(note !== undefined ? { note } : {}),
  };
}

export function parseListRoomsResponse(raw: unknown): ListRoomsResponse {
  if (!isRecord(raw)) fail('list rooms');
  const rawRooms = raw['rooms'];
  if (rawRooms !== null && !Array.isArray(rawRooms)) fail('list rooms array');
  const rooms: RoomSummary[] = [];
  if (Array.isArray(rawRooms)) {
    for (const item of rawRooms) {
      const parsed = parseRoomSummary(item);
      if (parsed) rooms.push(parsed);
    }
  }
  const daemonVersion = asString(raw['daemon_version']);
  return {
    ...(daemonVersion !== undefined ? { daemon_version: daemonVersion } : {}),
    rooms,
  };
}

export function parseRoomDetailResponse(raw: unknown): RoomDetailResponse {
  if (!isRecord(raw)) fail('room detail');
  const room = parseRoom(raw['room']);
  const members: Member[] = [];
  if (Array.isArray(raw['members'])) {
    for (const item of raw['members']) {
      const parsed = parseMember(item);
      if (parsed) members.push(parsed);
    }
  }
  const state: StateEntry[] = [];
  if (Array.isArray(raw['state'])) {
    for (const item of raw['state']) {
      const parsed = parseStateEntry(item);
      if (parsed) state.push(parsed);
    }
  }
  const recentMessages: Message[] = [];
  if (Array.isArray(raw['recent_messages'])) {
    for (const item of raw['recent_messages']) {
      const parsed = parseMessageFrame(item);
      if (parsed) recentMessages.push(parsed);
    }
  }
  const events: MemberEvent[] = [];
  if (Array.isArray(raw['events'])) {
    for (const item of raw['events']) {
      const parsed = parseMemberEvent(item);
      if (parsed) events.push(parsed);
    }
  }
  const activeWakes: ActiveWake[] = [];
  if (Array.isArray(raw['active_wakes'])) {
    for (const item of raw['active_wakes']) {
      const parsed = parseActiveWake(item);
      if (parsed) activeWakes.push(parsed);
    }
  }
  const daemonVersion = asString(raw['daemon_version']);
  return {
    ...(daemonVersion !== undefined ? { daemon_version: daemonVersion } : {}),
    room,
    members,
    state,
    recent_messages: recentMessages,
    events,
    has_more_history: Boolean(asBoolean(raw['has_more_history'])),
    active_wakes: activeWakes,
  };
}

export function parseRecentMessagesResponse(raw: unknown): RecentMessagesResponse {
  if (!isRecord(raw)) fail('recent messages');
  const rawMessages = raw['messages'];
  if (rawMessages !== null && !Array.isArray(rawMessages)) fail('recent messages array');
  const messages: Message[] = [];
  if (Array.isArray(rawMessages)) {
    for (const item of rawMessages) {
      const parsed = parseMessageFrame(item);
      if (parsed) messages.push(parsed);
    }
  }
  const daemonVersion = asString(raw['daemon_version']);
  return {
    ...(daemonVersion !== undefined ? { daemon_version: daemonVersion } : {}),
    messages,
  };
}

export function parseListDriversResponse(raw: unknown): ListDriversResponse {
  if (!isRecord(raw)) fail('list drivers');
  const rawDrivers = raw['drivers'];
  if (rawDrivers !== null && !Array.isArray(rawDrivers)) fail('list drivers array');
  const drivers: DriverStatus[] = [];
  if (Array.isArray(rawDrivers)) {
    for (const item of rawDrivers) {
      const parsed = parseDriverStatus(item);
      if (parsed) drivers.push(parsed);
    }
  }
  const daemonVersion = asString(raw['daemon_version']);
  return {
    ...(daemonVersion !== undefined ? { daemon_version: daemonVersion } : {}),
    drivers,
  };
}

export function parsePostMessageResponse(raw: unknown): PostMessageResponse {
  if (!isRecord(raw)) fail('post message');
  const message = parseMessageFrame(raw['message']);
  const wakes = asNumber(raw['consecutive_wakes']);
  const maxHops = asNumber(raw['max_hops']);
  if (!message || wakes === undefined || maxHops === undefined) {
    fail('post message fields');
  }
  const receipts: DeliveryReceipt[] = [];
  if (Array.isArray(raw['receipts'])) {
    for (const item of raw['receipts']) {
      const parsed = parseReceipt(item);
      if (parsed) receipts.push(parsed);
    }
  }
  const warning = asString(raw['warning']);
  return {
    message,
    receipts,
    consecutive_wakes: wakes,
    max_hops: maxHops,
    ...(warning !== undefined ? { warning } : {}),
  };
}

export function parseRoomEnvelope(raw: unknown): { readonly room: Room } {
  if (!isRecord(raw)) fail('room envelope');
  return { room: parseRoom(raw['room']) };
}

export function parseSyncEventFrame(raw: unknown): SyncEvent | null {
  if (!isRecord(raw)) return null;
  const room = asString(raw['room']);
  if (room === undefined) return null;
  return {
    room,
    reason: parseSyncReason(raw['reason']),
  };
}
