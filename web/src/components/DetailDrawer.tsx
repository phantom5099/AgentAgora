import { useCallback, useEffect, useRef, useState } from 'preact/hooks';
import { ApiError, isAbortError } from '../api/client';
import {
  assertNever,
  type ActiveWake,
  type Member,
  type Message,
  type Room,
  type StateEntry,
  type StateMeta,
} from '../api/types';
import {
  reconcileBlackboardCache,
  stateRevisionKey,
  type LoadedEntryState,
} from '../logic/blackboard';
import {
  formatFullDateTime,
  formatHarnessLabel,
  formatRelativeTime,
  formatStateMetrics,
  isPendingSummon,
  leaveReasonLabel,
  memberStatusView,
  memberWakePolicyView,
  shortenPath,
  summarizeMembersWake,
} from '../logic/format';
import { renderMarkdown, tryPrettyJSON } from '../logic/markdown';
import { buildTopology, type TopologyEdge, type TopologyNode } from '../logic/topology';
import { CloseIcon, PlusIcon } from './Icons';
import { useTransientCopiedKey } from './MessageParts';

export type DetailTab = 'members' | 'blackboard';

type ArchiveActionState =
  | { readonly kind: 'idle' }
  | { readonly kind: 'confirming' }
  | { readonly kind: 'submitting' }
  | { readonly kind: 'failed'; readonly error: string };

interface DetailDrawerProps {
  readonly room: Room;
  readonly members: readonly Member[];
  readonly stateEntries: readonly StateMeta[];
  readonly messages: readonly Message[];
  readonly activeWakes: readonly ActiveWake[];
  readonly activeTab: DetailTab;
  readonly allowSummon: boolean;
  readonly edgeFilter: { readonly from: string; readonly to: string } | null;
  readonly onChangeTab: (tab: DetailTab) => void;
  readonly onSelectEdge: (edge: { readonly from: string; readonly to: string } | null) => void;
  readonly onViewMemberHistory: (handle: string) => void;
  readonly onOpenSummon: () => void;
  readonly onFetchStateEntry: (roomName: string, key: string, signal: AbortSignal) => Promise<StateEntry>;
  readonly onArchiveRoom: () => Promise<void>;
  readonly onClose: () => void;
}

function nodeDotColor(status: TopologyNode['status']): string {
  switch (status) {
    case 'busy':
    case 'waking_l3':
      return 'var(--status-busy)';
    case 'waiting':
    case 'active':
      return 'var(--status-online)';
    case 'pending':
    case 'offline':
      return 'transparent';
    default:
      return assertNever(status);
  }
}

export function DetailDrawer({
  room,
  members,
  stateEntries,
  messages,
  activeWakes,
  activeTab,
  allowSummon,
  edgeFilter,
  onChangeTab,
  onSelectEdge,
  onViewMemberHistory,
  onOpenSummon,
  onFetchStateEntry,
  onArchiveRoom,
  onClose,
}: DetailDrawerProps) {
  const [expandedMembers, setExpandedMembers] = useState<Set<string>>(new Set());
  const [expandedKeys, setExpandedKeys] = useState<Set<string>>(new Set());
  const [rawKeys, setRawKeys] = useState<Set<string>>(new Set());
  const [loadedEntries, setLoadedEntries] = useState<ReadonlyMap<string, LoadedEntryState>>(
    () => new Map(),
  );
  const { copiedKey, copyText } = useTransientCopiedKey();
  const [archiveState, setArchiveState] = useState<ArchiveActionState>({ kind: 'idle' });

  const fetchAbortsRef = useRef<Map<string, AbortController>>(new Map());
  const loadedEntriesRef = useRef(loadedEntries);
  loadedEntriesRef.current = loadedEntries;

  const loadEntry = useCallback(
    (meta: StateMeta) => {
      const entryKey = meta.key;
      const revision = stateRevisionKey(meta);
      fetchAbortsRef.current.get(entryKey)?.abort();
      const ac = new AbortController();
      fetchAbortsRef.current.set(entryKey, ac);
      setLoadedEntries((prev) => {
        const next = new Map(prev);
        next.set(entryKey, { kind: 'loading', revision });
        return next;
      });

      void onFetchStateEntry(room.name, entryKey, ac.signal)
        .then((entry) => {
          if (ac.signal.aborted) return;
          setLoadedEntries((prev) => {
            const next = new Map(prev);
            next.set(entryKey, { kind: 'ready', revision: stateRevisionKey(entry), entry });
            return next;
          });
        })
        .catch((err: unknown) => {
          if (ac.signal.aborted || isAbortError(err)) return;
          if (err instanceof ApiError && err.status === 404) {
            setLoadedEntries((prev) => {
              const next = new Map(prev);
              next.set(entryKey, { kind: 'missing', revision });
              return next;
            });
            return;
          }
          const message = err instanceof Error && err.message ? err.message : '加载正文失败';
          setLoadedEntries((prev) => {
            const next = new Map(prev);
            next.set(entryKey, { kind: 'failed', revision, error: message });
            return next;
          });
        })
        .finally(() => {
          if (fetchAbortsRef.current.get(entryKey) === ac) {
            fetchAbortsRef.current.delete(entryKey);
          }
        });
    },
    [room.name, onFetchStateEntry],
  );

  useEffect(() => {
    const aborts = fetchAbortsRef.current;
    return () => {
      for (const ac of aborts.values()) {
        ac.abort();
      }
      aborts.clear();
    };
  }, []);

  useEffect(() => {
    const metaByKey = new Map(stateEntries.map((m) => [m.key, m]));
    const activeKeys = new Set(fetchAbortsRef.current.keys());
    const plan = reconcileBlackboardCache(
      stateEntries,
      expandedKeys,
      loadedEntriesRef.current,
      activeKeys,
    );

    for (const k of plan.keysToAbort) {
      fetchAbortsRef.current.get(k)?.abort();
      fetchAbortsRef.current.delete(k);
    }

    setExpandedKeys((prev) => {
      let changed = false;
      for (const k of prev) {
        if (!metaByKey.has(k)) {
          changed = true;
          break;
        }
      }
      if (!changed) return prev;
      const next = new Set<string>();
      for (const k of prev) {
        if (metaByKey.has(k)) next.add(k);
      }
      return next;
    });

    setRawKeys((prev) => {
      let changed = false;
      for (const k of prev) {
        if (!metaByKey.has(k)) {
          changed = true;
          break;
        }
      }
      if (!changed) return prev;
      const next = new Set<string>();
      for (const k of prev) {
        if (metaByKey.has(k)) next.add(k);
      }
      return next;
    });

    if (plan.loadedChanged) {
      loadedEntriesRef.current = plan.nextLoaded;
      setLoadedEntries(plan.nextLoaded);
    }

    for (const meta of plan.entriesToFetch) {
      loadEntry(meta);
    }
  }, [stateEntries, expandedKeys, loadEntry]);

  const wakeByHandle = new Map(activeWakes.map((w) => [w.handle, w]));
  const wakeCounts = summarizeMembersWake(members);
  const topo = buildTopology(members, messages, activeWakes);
  const nodeMap = new Map(topo.nodes.map((n) => [n.handle, n]));

  const toggleMember = (handle: string) => {
    setExpandedMembers((prev) => {
      const next = new Set(prev);
      if (next.has(handle)) next.delete(handle);
      else next.add(handle);
      return next;
    });
  };

  const toggleStateKey = (key: string) => {
    setExpandedKeys((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  };

  const doArchive = async () => {
    if (archiveState.kind === 'submitting') return;
    setArchiveState({ kind: 'submitting' });
    try {
      await onArchiveRoom();
      setArchiveState({ kind: 'idle' });
    } catch (err) {
      setArchiveState({
        kind: 'failed',
        error: err instanceof Error ? err.message : '归档失败',
      });
    }
  };

  const renderEdgePath = (edge: TopologyEdge) => {
    const src = nodeMap.get(edge.from);
    const dst = nodeMap.get(edge.to);
    if (!src || !dst) return null;

    const dx = dst.x - src.x;
    const dy = dst.y - src.y;
    const dist = Math.hypot(dx, dy) || 1;
    // Scale endpoint inset proportionally so compact 6-node graphs never drop edges.
    const padStart = Math.min(30, dist * 0.28);
    const padEnd = Math.min(32, dist * 0.30);
    if (dist <= padStart + padEnd + 4) return null;

    const sx = src.x + (dx / dist) * padStart;
    const sy = src.y + (dy / dist) * padStart;
    const ex = dst.x - (dx / dist) * padEnd;
    const ey = dst.y - (dy / dist) * padEnd;

    // Slight perpendicular curve so bidirectional edges never overlap.
    const curveOffset = 14;
    const mx = (sx + ex) / 2 - (dy / dist) * curveOffset;
    const my = (sy + ey) / 2 + (dx / dist) * curveOffset;

    const isSelected =
      edgeFilter !== null && edgeFilter.from === edge.from && edgeFilter.to === edge.to;

    return (
      <g
        key={`${edge.from}->${edge.to}`}
        class="topo-edge-hit"
        onClick={() =>
          onSelectEdge(isSelected ? null : { from: edge.from, to: edge.to })
        }
      >
        <path
          d={`M ${sx.toFixed(1)} ${sy.toFixed(1)} Q ${mx.toFixed(1)} ${my.toFixed(1)} ${ex.toFixed(1)} ${ey.toFixed(1)}`}
          stroke={isSelected ? 'var(--accent)' : 'var(--topo-edge)'}
          stroke-width={isSelected ? '1.8' : '1.3'}
          fill="none"
          marker-end={isSelected ? 'url(#arr-acc)' : 'url(#arr)'}
        />
        <text
          x={mx.toFixed(1)}
          y={(my - 3).toFixed(1)}
          text-anchor="middle"
          font-size="10"
          fill={isSelected ? 'var(--accent)' : 'var(--text-muted)'}
          font-family="var(--font-mono)"
        >
          {edge.count}
        </text>
      </g>
    );
  };

  return (
    <aside class="drawer">
      <div class="drawer-head">
        <div class="tab-list" role="tablist">
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'members'}
            class={`tab${activeTab === 'members' ? ' active' : ''}`}
            onClick={() => onChangeTab('members')}
          >
            <span>成员</span>
            <span class="tab-num">{members.length}</span>
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'blackboard'}
            class={`tab${activeTab === 'blackboard' ? ' active' : ''}`}
            onClick={() => onChangeTab('blackboard')}
          >
            <span>黑板</span>
            <span class="tab-num">{stateEntries.length}</span>
          </button>
        </div>
        <button type="button" class="icon-btn" aria-label="关闭详情" onClick={onClose}>
          <CloseIcon />
        </button>
      </div>

      {activeTab === 'members' ? (
        <>
          <div class="drawer-body">
            {!room.closed && allowSummon ? (
              <button
                type="button"
                class="summon-trigger-btn"
                onClick={onOpenSummon}
              >
                <PlusIcon />
                <span>召入电脑端 Agent 到此房间</span>
              </button>
            ) : null}

            {topo.nodes.length >= 2 && topo.edges.length > 0 ? (
              <div class="topo-card">
                <div class="topo-head">
                  <span>近期交流流向</span>
                  <span>{edgeFilter ? '已筛选，再点取消' : '点击连线可筛选'}</span>
                </div>
                <svg
                  class="topo-svg"
                  viewBox={`0 0 288 ${topo.height}`}
                  fill="none"
                  role="img"
                  aria-label="房间成员交流流向图"
                >
                  <defs>
                    <marker
                      id="arr"
                      viewBox="0 0 8 8"
                      refX="7"
                      refY="4"
                      markerWidth="5"
                      markerHeight="5"
                      orient="auto-start-reverse"
                    >
                      <path d="M 0 1 L 7 4 L 0 7 z" fill="var(--text-muted)" />
                    </marker>
                    <marker
                      id="arr-acc"
                      viewBox="0 0 8 8"
                      refX="7"
                      refY="4"
                      markerWidth="5"
                      markerHeight="5"
                      orient="auto-start-reverse"
                    >
                      <path d="M 0 1 L 7 4 L 0 7 z" fill="var(--accent)" />
                    </marker>
                  </defs>

                  {topo.edges.map(renderEdgePath)}

                  {topo.nodes.map((node) => {
                    const label = node.handle.length > 9 ? `${node.handle.slice(0, 8)}…` : node.handle;
                    const w = Math.max(58, label.length * 7 + 26);
                    const dotColor = nodeDotColor(node.status);
                    const isPending = node.status === 'pending';
                    return (
                      <g key={node.handle}>
                        <rect
                          x={node.x - w / 2}
                          y={node.y - 13}
                          width={w}
                          height={26}
                          rx={13}
                          fill={isPending ? 'var(--bg-card)' : 'var(--topo-node-bg)'}
                          stroke="var(--topo-node-border)"
                          stroke-dasharray={isPending ? '3 2' : undefined}
                        />
                        {dotColor !== 'transparent' ? (
                          <circle cx={node.x - w / 2 + 12} cy={node.y} r="3" fill={dotColor} />
                        ) : null}
                        <text
                          x={dotColor !== 'transparent' ? node.x + 5 : node.x}
                          y={node.y + 4}
                          text-anchor="middle"
                          font-size="11.5"
                          font-weight="500"
                          fill={isPending || node.status === 'offline' ? 'var(--text-muted)' : 'var(--text-primary)'}
                        >
                          {label}
                        </text>
                      </g>
                    );
                  })}
                </svg>
              </div>
            ) : null}

            {members.length === 0 ? (
              <div class="empty-rooms">暂无成员记录</div>
            ) : (
              <div class="member-section">
                <div class="member-wake-summary">
                  <span class={wakeCounts.l3Ready > 0 ? 'ready' : ''}>
                    L3 就绪 {wakeCounts.l3Ready}
                  </span>
                  {wakeCounts.autoIncomplete > 0 ? (
                    <>
                      <span>·</span>
                      <span class="warn">待补齐 {wakeCounts.autoIncomplete}</span>
                    </>
                  ) : null}
                  <span>·</span>
                  <span>等待中 {wakeCounts.waiting}</span>
                  <span>·</span>
                  <span>
                    在线 {wakeCounts.online} / {wakeCounts.total}
                  </span>
                </div>
                <div class="card-list">
                  {members.map((m) => {
                    const st = memberStatusView(m, wakeByHandle.get(m.handle));
                    const policy = memberWakePolicyView(m);
                    const harnessLabel = formatHarnessLabel(m.handle, m.harness);
                    const isOpen = expandedMembers.has(m.handle);
                    const exitSuffix = st.kind === 'offline' && st.exitTime ? ` · ${st.exitTime}` : '';
                    const policyCodeClass =
                      policy.tone === 'warn' ? 'warn' : policy.tone === 'ready' ? 'ready' : '';
                    const showSessionRow = Boolean(
                      m.external_session_id || m.driver || m.wake_policy === 'auto',
                    );

                    return (
                      <div class="member-item" key={m.handle}>
                        <button
                          type="button"
                          class="member-row"
                          onClick={() => toggleMember(m.handle)}
                        >
                          <div class="member-row-main">
                            <div class="member-left">
                              <span class={`dot ${st.dotClass}`} />
                              <span class="member-handle" title={m.handle}>
                                {m.handle}
                              </span>
                            </div>
                            <div class="member-right">
                              {policy.showInRow ? (
                                <span
                                  class={`policy-tag policy-tag-${policy.tone}`}
                                  title={policy.title}
                                >
                                  {policy.shortLabel}
                                </span>
                              ) : null}
                              <span class="member-chevron" aria-hidden="true">
                                {isOpen ? '▾' : '▸'}
                              </span>
                            </div>
                          </div>
                          <div class="member-row-sub">
                            {harnessLabel ? (
                              <span class="member-harness" title={harnessLabel}>
                                {harnessLabel}
                              </span>
                            ) : null}
                            <span
                              class={`member-state${st.muted ? ' muted' : ''}`}
                              title={
                                m.left_at
                                  ? `${leaveReasonLabel(m.leave_reason)}：${formatFullDateTime(m.left_at)}`
                                  : undefined
                              }
                            >
                              {st.label}
                              {exitSuffix}
                            </span>
                          </div>
                        </button>

                        {isOpen ? (
                          <div class="member-detail">
                            {m.summary ? <div>说明：{m.summary}</div> : null}
                            {m.presence === 'offline' && !isPendingSummon(m) && m.left_at ? (
                              <div>
                                离开时间：<code>{formatFullDateTime(m.left_at)}</code>
                                {'（'}
                                {leaveReasonLabel(m.leave_reason)}
                                {'）'}
                              </div>
                            ) : null}
                            {m.last_seen_at ? (
                              <div>
                                最后活跃：<code>{formatFullDateTime(m.last_seen_at)}</code>
                              </div>
                            ) : null}
                            <div>
                              唤醒策略：<code class={policyCodeClass}>{policy.detailLabel}</code>
                            </div>
                            <div>
                              驱动：
                              <code class={policy.driverMissing ? 'warn' : ''}>
                                {policy.driverLabel}
                              </code>
                            </div>
                            <div>
                              阅读进度：
                              <code>
                                已读 #{m.read_seq} / {room.seq}
                                {m.last_posted_seq > 0 ? ` · 最近发言 #${m.last_posted_seq}` : ''}
                              </code>
                            </div>
                            {m.cwd ? (
                              <div title={m.cwd}>
                                工作目录：<code>{shortenPath(m.cwd)}</code>
                              </div>
                            ) : null}
                            {showSessionRow ? (
                              <div>
                                外部会话：
                                <code class={policy.sessionMissing ? 'warn' : ''}>
                                  {policy.sessionLabel}
                                </code>
                              </div>
                            ) : null}
                            <button
                              type="button"
                              class="member-history-link"
                              onClick={() => onViewMemberHistory(m.handle)}
                            >
                              查看该成员聊天记录 <span aria-hidden="true">→</span>
                            </button>
                          </div>
                        ) : null}
                      </div>
                    );
                  })}
                </div>
              </div>
            )}

            {archiveState.kind === 'failed' ? (
              <div class="inline-error">{archiveState.error}</div>
            ) : null}
          </div>

          <div class="drawer-footer">
            <span>
              连续唤醒 {room.consecutive_wakes} / {room.max_hops} 轮
            </span>
            {!room.closed ? (
              archiveState.kind === 'confirming' || archiveState.kind === 'submitting' ? (
                <div style="display:flex;gap:6px">
                  <button
                    type="button"
                    class="archive-btn"
                    disabled={archiveState.kind === 'submitting'}
                    onClick={() => setArchiveState({ kind: 'idle' })}
                  >
                    取消
                  </button>
                  <button
                    type="button"
                    class="archive-btn danger"
                    disabled={archiveState.kind === 'submitting'}
                    onClick={() => void doArchive()}
                  >
                    {archiveState.kind === 'submitting' ? '归档中…' : '确认归档'}
                  </button>
                </div>
              ) : (
                <button
                  type="button"
                  class="archive-btn"
                  onClick={() => setArchiveState({ kind: 'confirming' })}
                >
                  归档此房间
                </button>
              )
            ) : (
              <span>已归档</span>
            )}
          </div>
        </>
      ) : (
        <div class="drawer-body">
          {stateEntries.length === 0 ? (
            <div class="empty-rooms">共享黑板暂无条目</div>
          ) : (
            stateEntries.map((meta) => {
              const isOpen = expandedKeys.has(meta.key);
              const loaded = loadedEntries.get(meta.key);
              const showRaw = rawKeys.has(meta.key);
              const metricsText = formatStateMetrics(meta);
              const readyEntry = isOpen && loaded?.kind === 'ready' ? loaded.entry : null;
              const prettyJson = readyEntry ? tryPrettyJSON(readyEntry.value) : null;

              const renderExpandedBody = () => {
                if (loaded === undefined || loaded.kind === 'loading') {
                  return <div class="acc-status">正在加载正文…</div>;
                }
                switch (loaded.kind) {
                  case 'missing':
                    return <div class="acc-status">该条目已被删除</div>;
                  case 'failed':
                    return (
                      <div class="acc-status error">
                        <span>{loaded.error}</span>
                        <button
                          type="button"
                          class="link-btn"
                          onClick={() => loadEntry(meta)}
                        >
                          重试
                        </button>
                      </div>
                    );
                  case 'ready': {
                    const value = loaded.entry.value;
                    if (value === '') {
                      return <div class="acc-status">正文为空</div>;
                    }
                    if (showRaw) {
                      return <pre class="json-block">{value}</pre>;
                    }
                    if (prettyJson) {
                      return <pre class="json-block">{prettyJson}</pre>;
                    }
                    return (
                      <div class="msg-body" style="font-size:13px">
                        {renderMarkdown(value)}
                      </div>
                    );
                  }
                  default:
                    return assertNever(loaded);
                }
              };

              return (
                <div class="acc-item" key={meta.key}>
                  <button
                    type="button"
                    class="acc-trigger"
                    aria-expanded={isOpen}
                    onClick={() => toggleStateKey(meta.key)}
                  >
                    <div class="acc-head">
                      <div class="acc-head-left">
                        <span class="acc-key">{meta.key}</span>
                        <span class="acc-ver">v{meta.version}</span>
                      </div>
                      <span class="acc-meta">
                        {!isOpen && meta.updated_by ? `@${meta.updated_by} · ` : ''}
                        {isOpen ? '▾' : '▸'}
                      </span>
                    </div>

                    {!isOpen ? (
                      <div class="acc-overview">
                        <div class={`acc-summary${meta.summary ? '' : ' muted'}`}>
                          {meta.summary ?? '暂无摘要'}
                        </div>
                        <div class="acc-stats">
                          <span>{metricsText}</span>
                          {meta.updated_at ? (
                            <span> · {formatRelativeTime(meta.updated_at)}</span>
                          ) : null}
                        </div>
                      </div>
                    ) : null}
                  </button>

                  {isOpen ? (
                    <div class="acc-content">
                      {meta.summary ? (
                        <div class="acc-summary expanded">{meta.summary}</div>
                      ) : null}
                      <div class="acc-toolbar">
                        <span>
                          {meta.updated_by ? `由 @${meta.updated_by} 更新` : '已更新'}
                          {meta.updated_at ? ` · ${formatRelativeTime(meta.updated_at)}` : ''}
                          {' · '}
                          {metricsText}
                        </span>
                        {readyEntry ? (
                          <div class="acc-actions">
                            <button
                              type="button"
                              class="link-btn"
                              onClick={() =>
                                setRawKeys((prev) => {
                                  const next = new Set(prev);
                                  if (next.has(meta.key)) next.delete(meta.key);
                                  else next.add(meta.key);
                                  return next;
                                })
                              }
                            >
                              {showRaw ? (prettyJson ? 'JSON' : 'Markdown') : '原文'}
                            </button>
                            <span>·</span>
                            <button
                              type="button"
                              class="link-btn"
                              onClick={() => copyText(meta.key, readyEntry.value)}
                            >
                              {copiedKey === meta.key ? '已复制' : '复制'}
                            </button>
                          </div>
                        ) : null}
                      </div>

                      {renderExpandedBody()}
                    </div>
                  ) : null}
                </div>
              );
            })
          )}
        </div>
      )}
    </aside>
  );
}
