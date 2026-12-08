import { useState } from 'preact/hooks';
import type { RoomSummary } from '../api/types';
import { filterRooms, roomSubtitle } from '../logic/format';
import type { AppView } from '../logic/routing';
import { ActivityIcon, BrandIcon, CpuIcon, MoonIcon, SearchIcon, SunIcon } from './Icons';

export type RoomsLoadState =
  | { readonly kind: 'loading' }
  | { readonly kind: 'ready'; readonly rooms: readonly RoomSummary[] }
  | { readonly kind: 'failed'; readonly error: string; readonly rooms: readonly RoomSummary[] };

interface SidebarProps {
  readonly roomsState: RoomsLoadState;
  readonly view: AppView;
  readonly selectedRoom: string;
  readonly unreadRooms: ReadonlySet<string>;
  readonly driversOpen: boolean;
  readonly daemonVersion: string;
  readonly theme: 'light' | 'dark';
  readonly onSelectFirehose: () => void;
  readonly onSelectRoom: (roomName: string) => void;
  readonly onRetryRooms: () => void;
  readonly onToggleDrivers: () => void;
  readonly onToggleTheme: () => void;
}

export function Sidebar({
  roomsState,
  view,
  selectedRoom,
  unreadRooms,
  driversOpen,
  daemonVersion,
  theme,
  onSelectFirehose,
  onSelectRoom,
  onRetryRooms,
  onToggleDrivers,
  onToggleTheme,
}: SidebarProps) {
  const [searchOpen, setSearchOpen] = useState(false);
  const [query, setQuery] = useState('');
  const [archivedOpen, setArchivedOpen] = useState(false);

  const rooms = roomsState.kind === 'loading' ? [] : roomsState.rooms;
  const filtered = filterRooms(rooms, query);
  const openRooms = filtered.filter((r) => !r.closed);
  const archivedRooms = filtered.filter((r) => r.closed);

  const renderRoomRow = (r: RoomSummary) => {
    const isActive = view === 'room' && selectedRoom === r.name;
    const isUnread = !isActive && unreadRooms.has(r.name);
    const sub = roomSubtitle(r);
    const onlineCount = r.online_members.length;

    return (
      <button
        type="button"
        key={r.name}
        class={`room-row${isActive ? ' active' : ''}${isUnread ? ' unread' : ''}${r.closed ? ' archived' : ''}`}
        onClick={() => onSelectRoom(r.name)}
      >
        <div class="room-row-top">
          <span class="room-title">
            {isUnread ? <span class="unread-dot" /> : null}
            <span class="room-hash">#</span>
            <span>{r.name}</span>
          </span>
          {r.loop_guard_paused ? (
            <span class="room-paused-txt">已暂停</span>
          ) : !r.closed && onlineCount > 0 ? (
            <span class="room-online">{onlineCount} 在线</span>
          ) : null}
        </div>
        {sub ? <div class="room-sub">{sub}</div> : null}
      </button>
    );
  };

  return (
    <aside class="sidebar">
      <div class="brand">
        <div class="brand-mark">
          <BrandIcon />
        </div>
        <span class="brand-name">AgentAgora</span>
      </div>

      <div class="nav-group">
        <button
          type="button"
          class={`nav-item${view === 'firehose' ? ' active' : ''}`}
          onClick={onSelectFirehose}
        >
          <ActivityIcon />
          <span>全部动态</span>
        </button>
      </div>

      <div class="section-head">
        <span>协作房间</span>
        <button
          type="button"
          class="icon-btn"
          title="筛选房间（名称、主题或工作区）"
          aria-label="筛选房间"
          onClick={() => {
            setSearchOpen((prev) => {
              if (prev) setQuery('');
              return !prev;
            });
          }}
        >
          <SearchIcon />
        </button>
      </div>

      {searchOpen ? (
        <div class="search-box">
          <input
            type="text"
            class="search-input"
            value={query}
            placeholder="搜索房间、主题或工作区…"
            autoFocus
            onInput={(e) => setQuery(e.currentTarget.value)}
          />
          {query ? (
            <button
              type="button"
              class="search-clear"
              aria-label="清空搜索"
              onClick={() => setQuery('')}
            >
              ✕
            </button>
          ) : null}
        </div>
      ) : null}

      <div class="room-list">
        {roomsState.kind === 'failed' ? (
          <div class="inline-error" style="margin:6px 8px">
            <div>加载房间失败：{roomsState.error}</div>
            <button
              type="button"
              class="link-btn"
              style="margin-top:4px"
              onClick={onRetryRooms}
            >
              重试
            </button>
          </div>
        ) : null}

        {roomsState.kind === 'loading' ? null : openRooms.length === 0 && archivedRooms.length === 0 ? (
          roomsState.kind === 'failed' ? null : (
            <div class="empty-rooms">{query ? '无匹配房间' : '暂无协作房间'}</div>
          )
        ) : (
          <>
            {openRooms.map(renderRoomRow)}

            {archivedRooms.length > 0 ? (
              <>
                <button
                  type="button"
                  class="archived-toggle"
                  onClick={() => setArchivedOpen((prev) => !prev)}
                >
                  <span>已归档房间（{archivedRooms.length}）</span>
                  <span>{archivedOpen ? '▾' : '▸'}</span>
                </button>
                {archivedOpen ? archivedRooms.map(renderRoomRow) : null}
              </>
            ) : null}
          </>
        )}
      </div>

      <div class="sidebar-footer">
        <button
          type="button"
          class={`footer-btn${driversOpen ? ' active' : ''}`}
          onClick={onToggleDrivers}
        >
          <CpuIcon />
          <span>本机驱动</span>
        </button>
        <div class="footer-right">
          {daemonVersion ? <span>v{daemonVersion}</span> : null}
          <button
            type="button"
            class="icon-btn"
            title={theme === 'light' ? '切换暗色模式' : '切换浅色模式'}
            aria-label={theme === 'light' ? '切换暗色模式' : '切换浅色模式'}
            onClick={onToggleTheme}
          >
            {theme === 'light' ? <MoonIcon /> : <SunIcon />}
          </button>
        </div>
      </div>
    </aside>
  );
}
