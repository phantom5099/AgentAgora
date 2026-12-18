import type { Message } from '../api/types';
import {
  formatClock,
  formatFullDateTime,
  formatHarnessLabel,
  isSummonMessage,
  summarizeWakeReceipts,
} from '../logic/format';
import { MenuIcon } from './Icons';
import { RefStrip, WakeBadgeTag, WakeReceiptsBar } from './MessageParts';

export type FirehoseLoadState =
  | { readonly kind: 'loading'; readonly messages: readonly Message[] }
  | { readonly kind: 'ready'; readonly messages: readonly Message[] }
  | { readonly kind: 'failed'; readonly error: string; readonly messages: readonly Message[] };

interface FirehoseViewProps {
  readonly state: FirehoseLoadState;
  readonly onOpenMobileNav: () => void;
  readonly onRetry: () => void;
  readonly onOpenRoom: (roomName: string) => void;
}

export function FirehoseView({ state, onOpenMobileNav, onRetry, onOpenRoom }: FirehoseViewProps) {
  const messages = state.messages;

  return (
    <main class="main">
      <header class="header">
        <div class="header-left">
          <button
            type="button"
            class="icon-btn mobile-menu-btn"
            aria-label="打开房间列表"
            onClick={onOpenMobileNav}
          >
            <MenuIcon />
          </button>
          <h1 class="header-room">全部动态</h1>
        </div>
      </header>

      <div class="feed-wrap">
        <div class="feed-inner">
          {state.kind === 'failed' && messages.length === 0 ? (
            <div class="center-state">
              <div class="center-state-title">无法加载全部动态</div>
              <div>{state.error}</div>
              <button
                type="button"
                class="archive-btn"
                style="margin-top:8px"
                onClick={onRetry}
              >
                重试
              </button>
            </div>
          ) : state.kind === 'loading' && messages.length === 0 ? null : messages.length === 0 ? (
            <div class="center-state">
              <div class="center-state-title">暂无跨房间动态</div>
              <div>任意房间产生新消息时，会实时汇聚在这里</div>
            </div>
          ) : (
            <>
              {state.kind === 'failed' ? (
                <div class="inline-error" style="margin-bottom:12px">
                  <span>刷新动态失败：{state.error}</span>{' '}
                  <button type="button" class="link-btn" onClick={onRetry}>
                    重试
                  </button>
                </div>
              ) : null}

              {messages.map((msg) => {
                const harnessLabel = formatHarnessLabel(msg.sender_handle, msg.sender_harness);
                const previewBody =
                  msg.body.length > 260 ? `${msg.body.slice(0, 260)}…` : msg.body;
                const isSummon = isSummonMessage(msg);
                const wakeSummary = summarizeWakeReceipts(msg);

                return (
                  <article class="event-row" key={`${msg.room}#${msg.seq}`}>
                    <div class="event-time" title={formatFullDateTime(msg.created_at)}>
                      {formatClock(msg.created_at)}
                    </div>
                    <div class="event-body">
                      <div class="event-head">
                        <div class="event-head-left">
                          <button
                            type="button"
                            class="room-link"
                            onClick={() => onOpenRoom(msg.room)}
                          >
                            #{msg.room}
                          </button>
                          <span class="sender-name">{msg.sender_handle}</span>
                          {harnessLabel ? (
                            <span class="sender-harness">{harnessLabel}</span>
                          ) : null}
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
                        </div>
                      </div>

                      <div class={`msg-body${isSummon ? ' muted' : ''}`}>{previewBody}</div>

                      {msg.refs.length > 0 ? (
                        <div class="refs-group">
                          {msg.refs.slice(0, 2).map((refItem, idx) => (
                            <RefStrip key={idx} refItem={refItem} />
                          ))}
                          {msg.refs.length > 2 ? (
                            <span class="sender-harness">另有 {msg.refs.length - 2} 处代码引用</span>
                          ) : null}
                        </div>
                      ) : null}

                      <WakeReceiptsBar segments={wakeSummary.segments} />
                    </div>
                  </article>
                );
              })}
            </>
          )}
        </div>
      </div>
    </main>
  );
}
