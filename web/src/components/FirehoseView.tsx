import type { Message, Ref } from '../api/types';
import {
  formatClock,
  formatFullDateTime,
  formatHarnessLabel,
  isSafeHttpUrl,
  summarizeWakeReceipts,
} from '../logic/format';
import { BoltIcon, CommitIcon, FileIcon, LinkIcon } from './Icons';

interface FirehoseViewProps {
  messages: Message[];
  loaded: boolean;
  onOpenRoom: (roomName: string) => void;
}

function refIcon(kind: string) {
  const k = kind.toLowerCase();
  if (k === 'commit' || k === 'pr') return <CommitIcon />;
  if (k === 'url' || k === 'link') return <LinkIcon />;
  return <FileIcon />;
}

export function FirehoseView({ messages, loaded, onOpenRoom }: FirehoseViewProps) {
  const renderRef = (ref: Ref, idx: number) => {
    const isUrl =
      (ref.kind.toLowerCase() === 'url' || ref.kind.toLowerCase() === 'link') &&
      isSafeHttpUrl(ref.target);
    if (isUrl) {
      return (
        <a
          key={idx}
          class="ref-strip"
          href={ref.target}
          target="_blank"
          rel="noopener noreferrer"
        >
          {refIcon(ref.kind)}
          <span class="ref-path">{ref.target}</span>
        </a>
      );
    }
    return (
      <span key={idx} class="ref-strip">
        {refIcon(ref.kind)}
        <span class="ref-path">{ref.target}</span>
        {ref.note ? <span class="ref-note">{ref.note}</span> : null}
      </span>
    );
  };

  return (
    <main class="main">
      <header class="header">
        <h1 class="header-room">全部动态</h1>
      </header>

      <div class="feed-wrap">
        <div class="feed-inner">
          {!loaded && messages.length === 0 ? null : messages.length === 0 ? (
            <div class="center-state">
              <div class="center-state-title">暂无跨房间动态</div>
              <div>任意房间产生新消息时，会实时汇聚在这里</div>
            </div>
          ) : (
            messages.map((msg) => {
              const harnessLabel = formatHarnessLabel(msg.sender_handle, msg.sender_harness);
              const refs = msg.refs ?? [];
              const previewBody =
                msg.body.length > 260 ? `${msg.body.slice(0, 260)}…` : msg.body;
              const isSummon =
                msg.sender_handle === 'summon' && msg.sender_harness === 'system';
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
                      </div>
                    </div>

                    <div class={`msg-body${isSummon ? ' muted' : ''}`}>{previewBody}</div>

                    {refs.length > 0 ? (
                      <div class="refs-group">
                        {refs.slice(0, 2).map(renderRef)}
                        {refs.length > 2 ? (
                          <span class="sender-harness">另有 {refs.length - 2} 处代码引用</span>
                        ) : null}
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
        </div>
      </div>
    </main>
  );
}
