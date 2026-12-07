export type Presence = 'waiting' | 'busy' | 'active' | 'offline';

export interface Room {
  name: string;
  topic?: string;
  seq: number;
  max_hops: number;
  consecutive_wakes: number;
  closed: boolean;
  updated_at: string;
}

export interface MemberBrief {
  handle: string;
  harness?: string;
  presence: Presence;
  cwd?: string;
  summary?: string;
}

export interface RoomSummary {
  name: string;
  topic?: string;
  seq: number;
  online_members: MemberBrief[];
  workspaces?: string[];
  closed: boolean;
  loop_guard_paused?: boolean;
  last_activity_at: string;
}

export interface Member {
  room: string;
  handle: string;
  session_id?: string;
  harness?: string;
  driver?: string;
  external_session_id: string;
  wake_policy?: string;
  driver_meta?: Record<string, string>;
  cwd?: string;
  summary?: string;
  presence: Presence;
  read_seq: number;
  last_delivered_seq?: number;
  last_posted_seq: number;
  last_seen_at: string;
  lease_expires_at?: string | null;
  left_at?: string | null;
  leave_reason?: string;
}

export interface DeliveryReceipt {
  handle: string;
  status: string;
  note?: string;
}

export interface MemberEvent {
  id: number;
  room: string;
  handle?: string;
  harness?: string;
  kind: 'left' | 'disconnected' | 'expired' | 'room_closed' | string;
  after_seq: number;
  created_at: string;
}

export interface Ref {
  kind: string;
  target: string;
  note?: string;
}

export interface Message {
  seq: number;
  room: string;
  sender_handle: string;
  sender_harness?: string;
  body: string;
  mentions?: string[];
  refs?: Ref[];
  receipts?: DeliveryReceipt[];
  wake: boolean;
  created_at: string;
}

export interface StateEntry {
  room: string;
  key: string;
  value: string;
  version: number;
  updated_by?: string;
  updated_at: string;
}

export interface ActiveWake {
  room: string;
  handle: string;
  target_seq: number;
  coalesced?: boolean;
}

export interface ListRoomsResponse {
  daemon_version?: string;
  rooms: RoomSummary[];
}

export interface RecentMessagesResponse {
  daemon_version?: string;
  messages: Message[];
}

export interface RoomDetailResponse {
  daemon_version?: string;
  room: Room;
  members: Member[];
  state: StateEntry[];
  recent_messages: Message[];
  events?: MemberEvent[];
  has_more_history?: boolean;
  active_wakes?: ActiveWake[];
}

export interface DriverStatus {
  name: string;
  aliases?: string[];
  description?: string;
  mode: string;
  available: boolean;
  resolved_target?: string;
  supports_spawn: boolean;
  supports_wake: boolean;
  note?: string;
}

export interface ListDriversResponse {
  daemon_version?: string;
  drivers: DriverStatus[];
}

export interface PostMessageRequest {
  room: string;
  handle: string;
  harness?: string;
  body: string;
  wake?: boolean;
  reset_loop_guard?: boolean;
}

export interface PostMessageResponse {
  message: Message;
  receipts?: DeliveryReceipt[];
  consecutive_wakes: number;
  max_hops: number;
  warning?: string;
}

export interface SyncEvent {
  room: string;
  reason: 'member' | 'waiter' | 'waker' | 'state' | 'room' | string;
}
