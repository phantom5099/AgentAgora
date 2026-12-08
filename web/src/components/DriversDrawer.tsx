import { useState } from 'preact/hooks';
import type { DriverStatus } from '../api/types';
import { CloseIcon } from './Icons';

export type DriversLoadState =
  | { readonly kind: 'idle' }
  | { readonly kind: 'loading'; readonly drivers: readonly DriverStatus[] }
  | { readonly kind: 'ready'; readonly drivers: readonly DriverStatus[] }
  | { readonly kind: 'failed'; readonly error: string; readonly drivers: readonly DriverStatus[] };

interface DriversDrawerProps {
  readonly state: DriversLoadState;
  readonly onRefresh: () => void;
  readonly onClose: () => void;
}

function formatMode(drv: DriverStatus): string {
  const caps: string[] = [];
  if (drv.supports_spawn) caps.push('建会');
  if (drv.supports_wake) caps.push('自动唤醒');
  const capPart = caps.length > 0 ? `（${caps.join(' + ')}）` : '';
  return `${drv.mode.toUpperCase()}${capPart}`;
}

export function DriversDrawer({ state, onRefresh, onClose }: DriversDrawerProps) {
  const [expanded, setExpanded] = useState<Set<string>>(new Set());
  const [showUnavailable, setShowUnavailable] = useState(false);

  const drivers = state.kind === 'idle' ? [] : state.drivers;
  const loading = state.kind === 'loading';
  const error = state.kind === 'failed' ? state.error : '';

  // Exclude 'manual' fallback from driver availability counts per ui_criteria v2.
  const realDrivers = drivers.filter((d) => d.name !== 'manual');
  const available = realDrivers.filter((d) => d.available);
  const unavailable = realDrivers.filter((d) => !d.available);

  const toggle = (name: string) => {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(name)) next.delete(name);
      else next.add(name);
      return next;
    });
  };

  return (
    <aside class="drawer">
      <div class="drawer-head">
        <div>
          <span class="drawer-title">本机驱动</span>
          {state.kind === 'ready' ? (
            <span class="drawer-sub">{available.length} 项可用</span>
          ) : null}
        </div>
        <div style="display:flex;align-items:center;gap:4px">
          <button
            type="button"
            class="link-btn"
            style="padding:4px 6px"
            disabled={loading}
            onClick={onRefresh}
          >
            {loading ? '探测中…' : '刷新'}
          </button>
          <button type="button" class="icon-btn" aria-label="关闭驱动面板" onClick={onClose}>
            <CloseIcon />
          </button>
        </div>
      </div>

      <div class="drv-list">
        {error ? <div class="inline-error">{error}</div> : null}

        {loading && drivers.length === 0 ? (
          <div class="empty-rooms">正在探测本机驱动…</div>
        ) : (
          <>
            {available.length === 0 && !loading ? (
              <div class="empty-rooms">未检测到可直接召唤的本机驱动</div>
            ) : (
              available.map((drv) => {
                const isOpen = expanded.has(drv.name);
                return (
                  <div class={`drv-row${isOpen ? ' expanded' : ''}`} key={drv.name}>
                    <button
                      type="button"
                      class="drv-head"
                      onClick={() => toggle(drv.name)}
                    >
                      <div class="drv-left">
                        <span class="dot dot-online" />
                        <span class="drv-name">{drv.name}</span>
                        {drv.aliases.length > 0 ? (
                          <span class="drv-alias">{drv.aliases.join(', ')}</span>
                        ) : null}
                      </div>
                      <span class="drv-state">可用 {isOpen ? '▾' : '▸'}</span>
                    </button>

                    {isOpen ? (
                      <div class="drv-detail">
                        <div>
                          模式：<code>{formatMode(drv)}</code>
                        </div>
                        {drv.resolved_target ? (
                          <div>
                            目标：<code>{drv.resolved_target}</code>
                          </div>
                        ) : null}
                        {drv.description ? <div>说明：{drv.description}</div> : null}
                      </div>
                    ) : null}
                  </div>
                );
              })
            )}

            {unavailable.length > 0 ? (
              <>
                <button
                  type="button"
                  class="drv-divider"
                  onClick={() => setShowUnavailable((prev) => !prev)}
                >
                  <span>未安装（{unavailable.length}）</span>
                  <span>{showUnavailable ? '收起 ▾' : '展开 ▸'}</span>
                </button>
                {showUnavailable
                  ? unavailable.map((drv) => (
                      <div class="drv-row" key={drv.name}>
                        <div class="drv-head" style="cursor:default">
                          <div class="drv-left">
                            <span class="dot dot-offline" />
                            <span class="drv-name" style="color:var(--text-secondary)">
                              {drv.name}
                            </span>
                          </div>
                          <span class="drv-state" style="color:var(--text-muted)">
                            未安装
                          </span>
                        </div>
                        {drv.note ? (
                          <div class="drv-detail">
                            <div>{drv.note}</div>
                          </div>
                        ) : null}
                      </div>
                    ))
                  : null}
              </>
            ) : null}
          </>
        )}
      </div>

      <div class="drawer-footnote">
        其他任意支持 MCP 的宿主均可通过 <code>manual</code> 口令邀请入房协作。
      </div>
    </aside>
  );
}
