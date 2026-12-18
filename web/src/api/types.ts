export type Presence = 'waiting' | 'busy' | 'active' | 'offline';
export type WakePolicy = 'auto' | 'manual';
export type LeaveReason = 'left' | 'disconnected' | 'expired' | 'room_closed';
export type MemberEventKind = LeaveReason | 'unknown';
export type SyncReason = 'member' | 'waiter' | 'waker' | 'state' | 'room' | 'unknown';
export type DriverMode = 'exec' | 'http' | 'manual';
export type MobileAuthMethod = 'pair_code' | 'totp' | 'unknown';
export type SummonStatus = 'spawned' | 'spawning' | 'manual_invite_required' | 'unknown';

export type DeliveryReceiptStatus =
  | 'woken'
  | 'waking_l3'
  | 'coalesced_l3'
  | 'summoned'
  | 'suppressed_loop_guard'
  | 'no_wake'
  | 'queued_busy'
  | 'queued_active'
  | 'offline'
  | 'not_in_room'
  | 'uninitialized_session'
  | 'wake_unsupported'
  | 'manual_invite_required'
  | 'unknown';

export function assertNever(value: never): never {
  throw new Error(`Unhandled discriminated union member: ${String(value)}`);
}

export interface Room {
  readonly name: string;
  readonly topic?: string;
  readonly seq: number;
  readonly max_hops: number;
  readonly consecutive_wakes: number;
  readonly closed: boolean;
  readonly updated_at: string;
}

export interface MemberBrief {
  readonly handle: string;
  readonly harness?: string;
  readonly presence: Presence;
  readonly cwd?: string;
  readonly summary?: string;
}

export interface RoomSummary {
  readonly name: string;
  readonly topic?: string;
  readonly seq: number;
  readonly online_members: readonly MemberBrief[];
  readonly workspaces: readonly string[];
  readonly closed: boolean;
  readonly loop_guard_paused: boolean;
  readonly last_activity_at: string;
}

export interface Member {
  readonly room: string;
  readonly handle: string;
  readonly session_id?: string;
  readonly harness?: string;
  readonly driver?: string;
  readonly external_session_id: string;
  readonly wake_policy?: WakePolicy;
  readonly driver_meta?: Readonly<Record<string, string>>;
  readonly cwd?: string;
  readonly summary?: string;
  readonly presence: Presence;
  readonly read_seq: number;
  readonly last_delivered_seq?: number;
  readonly last_posted_seq: number;
  readonly last_seen_at: string;
  readonly lease_expires_at?: string | null;
  readonly left_at?: string | null;
  readonly leave_reason?: LeaveReason;
}

export interface DeliveryReceipt {
  readonly handle: string;
  readonly status: DeliveryReceiptStatus;
  readonly note?: string;
}

export interface MemberEvent {
  readonly id: number;
  readonly room: string;
  readonly handle?: string;
  readonly harness?: string;
  readonly kind: MemberEventKind;
  readonly after_seq: number;
  readonly created_at: string;
}

export interface Ref {
  readonly kind: string;
  readonly target: string;
  readonly note?: string;
}

export interface Message {
  readonly seq: number;
  readonly room: string;
  readonly sender_handle: string;
  readonly sender_harness?: string;
  readonly body: string;
  readonly mentions: readonly string[];
  readonly refs: readonly Ref[];
  readonly receipts: readonly DeliveryReceipt[];
  readonly wake: boolean;
  readonly created_at: string;
}

export interface StateMeta {
  readonly room: string;
  readonly key: string;
  readonly summary?: string;
  readonly size_bytes: number;
  readonly lines: number;
  readonly version: number;
  readonly updated_by?: string;
  readonly updated_at: string;
}

export interface StateEntry extends StateMeta {
  readonly value: string;
}

export interface ActiveWake {
  readonly room: string;
  readonly handle: string;
  readonly target_seq: number;
  readonly coalesced: boolean;
}

export interface ListRoomsResponse {
  readonly daemon_version?: string;
  readonly rooms: readonly RoomSummary[];
}

export interface RecentMessagesResponse {
  readonly daemon_version?: string;
  readonly messages: readonly Message[];
}

export interface MemberMessagesResponse {
  readonly messages: readonly Message[];
  readonly has_more_history: boolean;
}

export interface RoomDetailResponse {
  readonly daemon_version?: string;
  readonly room: Room;
  readonly members: readonly Member[];
  readonly state: readonly StateMeta[];
  readonly recent_messages: readonly Message[];
  readonly events: readonly MemberEvent[];
  readonly has_more_history: boolean;
  readonly active_wakes: readonly ActiveWake[];
}

export interface DriverStatus {
  readonly name: string;
  readonly aliases: readonly string[];
  readonly description?: string;
  readonly mode: DriverMode;
  readonly available: boolean;
  readonly resolved_target?: string;
  readonly supports_spawn: boolean;
  readonly supports_wake: boolean;
  readonly note?: string;
}

export interface ListDriversResponse {
  readonly daemon_version?: string;
  readonly drivers: readonly DriverStatus[];
}

export interface PostMessageRequest {
  readonly room: string;
  readonly handle: string;
  readonly harness?: string;
  readonly body: string;
  readonly wake?: boolean;
  readonly reset_loop_guard?: boolean;
}

export interface PostMessageResponse {
  readonly message: Message;
  readonly receipts: readonly DeliveryReceipt[];
  readonly consecutive_wakes: number;
  readonly max_hops: number;
  readonly warning?: string;
}

export interface SyncEvent {
  readonly room: string;
  readonly reason: SyncReason;
}

export interface AuthMeResponse {
  readonly mobile_mode: boolean;
  readonly authenticated: boolean;
  readonly allow_summon: boolean;
  readonly totp_enabled: boolean;
  readonly session_id?: string;
  readonly label?: string;
  readonly auth_method?: MobileAuthMethod;
}

export interface MobileSession {
  readonly id: string;
  readonly label: string;
  readonly allow_summon: boolean;
  readonly auth_method: MobileAuthMethod;
  readonly created_at: string;
  readonly last_seen_at: string;
  readonly expires_at: string;
}

export interface MobileStatusResponse {
  readonly enabled: boolean;
  readonly listen_addr?: string;
  readonly active_sessions: number;
  readonly totp_enabled: boolean;
  readonly totp_allow_summon: boolean;
  readonly totp_account?: string;
  readonly suggested_urls: readonly string[];
}

export interface MobilePairRequest {
  readonly label?: string;
  readonly allow_summon?: boolean;
  readonly base_url?: string;
}

export interface MobilePairResponse {
  readonly code: string;
  readonly label: string;
  readonly allow_summon: boolean;
  readonly expires_at: string;
  readonly pair_url?: string;
}

export interface MobileSessionsResponse {
  readonly sessions: readonly MobileSession[];
}

export interface MobileTOTPSetupResponse {
  readonly secret: string;
  readonly otpauth_uri: string;
  readonly issuer: string;
  readonly account: string;
  readonly expires_at: string;
}

export interface MobileTOTPStatusResponse {
  readonly enabled: boolean;
  readonly allow_summon: boolean;
  readonly account?: string;
}

export interface SummonRequest {
  readonly room: string;
  readonly handle: string;
  readonly caller_handle?: string;
  readonly driver: string;
  readonly prompt: string;
  readonly cwd?: string;
  readonly model?: string;
  readonly base_url?: string;
  readonly wake_policy?: WakePolicy;
}

export interface SummonResponse {
  readonly daemon_version?: string;
  readonly status: SummonStatus;
  readonly room: string;
  readonly handle: string;
  readonly driver: string;
  readonly external_session_id?: string;
  readonly message_seq: number;
  readonly invite_prompt?: string;
  readonly note?: string;
}
