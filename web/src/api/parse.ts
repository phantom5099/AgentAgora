import type {
  ActiveWake,
  AuthMeResponse,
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
  MemberMessagesResponse,
  Message,
  MobileAuthMethod,
  MobilePairResponse,
  MobileSession,
  MobileSessionsResponse,
  MobileStatusResponse,
  MobileTOTPSetupResponse,
  MobileTOTPStatusResponse,
  PostMessageResponse,
  Presence,
  RecentMessagesResponse,
  Ref,
  Room,
  RoomDetailResponse,
  RoomSummary,
  StateEntry,
  StateMeta,
  SummonResponse,
  SummonStatus,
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

function parseMobileAuthMethod(v: unknown): MobileAuthMethod {
  switch (v) {
    case 'pair_code':
    case 'totp':
      return v;
    default:
      return 'unknown';
  }
}

function parseSummonStatus(v: unknown): SummonStatus {
  switch (v) {
    case 'spawned':
    case 'spawning':
    case 'manual_invite_required':
      return v;
    default:
      return 'unknown';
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
  const rawReceipts = raw['receipts'];
  if (rawReceipts !== undefined && rawReceipts !== null && !Array.isArray(rawReceipts)) {
    return null;
  }
  const receipts: DeliveryReceipt[] = [];
  if (Array.isArray(rawReceipts)) {
    for (const item of rawReceipts) {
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

function parseStateMeta(raw: unknown): StateMeta | null {
  if (!isRecord(raw)) return null;
  const room = asString(raw['room']);
  const key = asString(raw['key']);
  const sizeBytes = asNumber(raw['size_bytes']);
  const lines = asNumber(raw['lines']);
  const version = asNumber(raw['version']);
  const updatedAt = asString(raw['updated_at']);
  if (
    !room ||
    !key ||
    sizeBytes === undefined ||
    sizeBytes < 0 ||
    lines === undefined ||
    lines < 0 ||
    version === undefined ||
    updatedAt === undefined
  ) {
    return null;
  }
  const summary = asString(raw['summary']);
  const updatedBy = asString(raw['updated_by']);
  return {
    room,
    key,
    ...(summary !== undefined && summary !== '' ? { summary } : {}),
    size_bytes: sizeBytes,
    lines,
    version,
    ...(updatedBy !== undefined && updatedBy !== '' ? { updated_by: updatedBy } : {}),
    updated_at: updatedAt,
  };
}

export function parseStateEntry(raw: unknown): StateEntry {
  const meta = parseStateMeta(raw);
  if (meta === null || !isRecord(raw)) fail('state entry');
  const value = asString(raw['value']);
  if (value === undefined) fail('state entry value');
  return {
    ...meta,
    value,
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

function parseOptionalArray<T>(
  raw: unknown,
  label: string,
  parseItem: (item: unknown) => T | null,
): T[] {
  if (raw === undefined || raw === null) return [];
  if (!Array.isArray(raw)) fail(label);
  const out: T[] = [];
  for (const item of raw) {
    const parsed = parseItem(item);
    if (parsed !== null) out.push(parsed);
  }
  return out;
}

export function parseRoomDetailResponse(raw: unknown): RoomDetailResponse {
  if (!isRecord(raw)) fail('room detail');
  const room = parseRoom(raw['room']);
  const members = parseOptionalArray(raw['members'], 'room detail members', parseMember);
  const state = parseOptionalArray(raw['state'], 'room detail state', parseStateMeta);
  const recentMessages = parseOptionalArray(
    raw['recent_messages'],
    'room detail recent_messages',
    parseMessageFrame,
  );
  const events = parseOptionalArray(raw['events'], 'room detail events', parseMemberEvent);
  const activeWakes = parseOptionalArray(
    raw['active_wakes'],
    'room detail active_wakes',
    parseActiveWake,
  );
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

export function parseMemberMessagesResponse(raw: unknown): MemberMessagesResponse {
  if (!isRecord(raw) || !Array.isArray(raw['messages']) || typeof raw['has_more_history'] !== 'boolean') {
    fail('member messages');
  }
  return {
    messages: raw['messages'].map((item) => parseMessageFrame(item) ?? fail('member message')),
    has_more_history: raw['has_more_history'],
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
  const receipts = parseOptionalArray(raw['receipts'], 'post message receipts', parseReceipt);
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

export function parseAuthMeResponse(raw: unknown): AuthMeResponse {
  if (!isRecord(raw)) fail('auth me');
  const mobileMode = asBoolean(raw['mobile_mode']);
  const authenticated = asBoolean(raw['authenticated']);
  const allowSummon = asBoolean(raw['allow_summon']);
  const totpEnabled = asBoolean(raw['totp_enabled']);
  if (
    mobileMode === undefined ||
    authenticated === undefined ||
    allowSummon === undefined ||
    totpEnabled === undefined
  ) {
    fail('auth me fields');
  }
  const sessionId = asString(raw['session_id']);
  const label = asString(raw['label']);
  const authMethodRaw = asString(raw['auth_method']);
  return {
    mobile_mode: mobileMode,
    authenticated,
    allow_summon: allowSummon,
    totp_enabled: totpEnabled,
    ...(sessionId !== undefined ? { session_id: sessionId } : {}),
    ...(label !== undefined ? { label } : {}),
    ...(authMethodRaw !== undefined ? { auth_method: parseMobileAuthMethod(authMethodRaw) } : {}),
  };
}

function parseMobileSession(raw: unknown): MobileSession | null {
  if (!isRecord(raw)) return null;
  const id = asString(raw['id']);
  const label = asString(raw['label']);
  const allowSummon = asBoolean(raw['allow_summon']);
  const createdAt = asString(raw['created_at']);
  const lastSeenAt = asString(raw['last_seen_at']);
  const expiresAt = asString(raw['expires_at']);
  if (
    !id ||
    !label ||
    allowSummon === undefined ||
    createdAt === undefined ||
    lastSeenAt === undefined ||
    expiresAt === undefined
  ) {
    return null;
  }
  return {
    id,
    label,
    allow_summon: allowSummon,
    auth_method: parseMobileAuthMethod(raw['auth_method']),
    created_at: createdAt,
    last_seen_at: lastSeenAt,
    expires_at: expiresAt,
  };
}

export function parseMobileStatusResponse(raw: unknown): MobileStatusResponse {
  if (!isRecord(raw)) fail('mobile status');
  const enabled = asBoolean(raw['enabled']);
  const activeSessions = asNumber(raw['active_sessions']);
  const totpEnabled = asBoolean(raw['totp_enabled']);
  const totpAllowSummon = asBoolean(raw['totp_allow_summon']);
  if (
    enabled === undefined ||
    activeSessions === undefined ||
    totpEnabled === undefined ||
    totpAllowSummon === undefined
  ) {
    fail('mobile status fields');
  }
  const listenAddr = asString(raw['listen_addr']);
  const totpAccount = asString(raw['totp_account']);
  return {
    enabled,
    ...(listenAddr !== undefined ? { listen_addr: listenAddr } : {}),
    active_sessions: activeSessions,
    totp_enabled: totpEnabled,
    totp_allow_summon: totpAllowSummon,
    ...(totpAccount !== undefined ? { totp_account: totpAccount } : {}),
    suggested_urls: asStringArray(raw['suggested_urls']),
  };
}

export function parseMobilePairResponse(raw: unknown): MobilePairResponse {
  if (!isRecord(raw)) fail('mobile pair');
  const code = asString(raw['code']);
  const label = asString(raw['label']);
  const allowSummon = asBoolean(raw['allow_summon']);
  const expiresAt = asString(raw['expires_at']);
  if (!code || !label || allowSummon === undefined || expiresAt === undefined) {
    fail('mobile pair fields');
  }
  const pairUrl = asString(raw['pair_url']);
  return {
    code,
    label,
    allow_summon: allowSummon,
    expires_at: expiresAt,
    ...(pairUrl !== undefined ? { pair_url: pairUrl } : {}),
  };
}

export function parseMobileSessionsResponse(raw: unknown): MobileSessionsResponse {
  if (!isRecord(raw)) fail('mobile sessions');
  const sessions = parseOptionalArray(raw['sessions'], 'mobile sessions list', parseMobileSession);
  return { sessions };
}

export function parseMobileTOTPSetupResponse(raw: unknown): MobileTOTPSetupResponse {
  if (!isRecord(raw)) fail('mobile totp setup');
  const secret = asString(raw['secret']);
  const otpauthUri = asString(raw['otpauth_uri']);
  const issuer = asString(raw['issuer']);
  const account = asString(raw['account']);
  const expiresAt = asString(raw['expires_at']);
  if (!secret || !otpauthUri || !issuer || !account || expiresAt === undefined) {
    fail('mobile totp setup fields');
  }
  return {
    secret,
    otpauth_uri: otpauthUri,
    issuer,
    account,
    expires_at: expiresAt,
  };
}

export function parseMobileTOTPStatusResponse(raw: unknown): MobileTOTPStatusResponse {
  if (!isRecord(raw)) fail('mobile totp status');
  const enabled = asBoolean(raw['enabled']);
  const allowSummon = asBoolean(raw['allow_summon']);
  if (enabled === undefined || allowSummon === undefined) {
    fail('mobile totp status fields');
  }
  const account = asString(raw['account']);
  return {
    enabled,
    allow_summon: allowSummon,
    ...(account !== undefined ? { account } : {}),
  };
}

export function parseSummonResponse(raw: unknown): SummonResponse {
  if (!isRecord(raw)) fail('summon response');
  const room = asString(raw['room']);
  const handle = asString(raw['handle']);
  const driver = asString(raw['driver']);
  const messageSeq = asNumber(raw['message_seq']);
  if (!room || !handle || !driver || messageSeq === undefined) {
    fail('summon response fields');
  }
  const daemonVersion = asString(raw['daemon_version']);
  const externalSessionId = asString(raw['external_session_id']);
  const invitePrompt = asString(raw['invite_prompt']);
  const note = asString(raw['note']);
  return {
    ...(daemonVersion !== undefined ? { daemon_version: daemonVersion } : {}),
    status: parseSummonStatus(raw['status']),
    room,
    handle,
    driver,
    ...(externalSessionId !== undefined ? { external_session_id: externalSessionId } : {}),
    message_seq: messageSeq,
    ...(invitePrompt !== undefined ? { invite_prompt: invitePrompt } : {}),
    ...(note !== undefined ? { note } : {}),
  };
}

export function parseOkEnvelope(raw: unknown): void {
  if (!isRecord(raw)) fail('ok envelope');
}
